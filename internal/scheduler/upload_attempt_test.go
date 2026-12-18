package scheduler

import (
	"bytes"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/queue"
)

// The silence monitor's core assumption: an attempt through the real funnel
// (uploadWithRetry) is recorded. If the lastAttempt line or the OnAttempt
// callback were removed, every silence test in cmd/bridge still passes and
// healthy cameras would false-positive in production, so both are pinned
// here directly.
func TestUploadWithRetryRecordsAttempt(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "test-funnel-attempt-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	queueMgr, err := queue.NewManager(queue.GlobalQueueConfig{
		BasePath:           tmpDir,
		MaxTotalSizeMB:     10,
		MaxHeapMB:          50,
		MemoryCheckSeconds: 60,
		EmergencyThinRatio: 0.5,
	}, nil)
	if err != nil {
		t.Fatalf("Failed to create queue manager: %v", err)
	}
	q, err := queueMgr.CreateQueue("cam1", queue.DefaultQueueConfig())
	if err != nil {
		t.Fatalf("Failed to create queue: %v", err)
	}

	var (
		mu       sync.Mutex
		attempts []string
	)
	worker := NewUploadWorker(UploadWorkerConfig{
		OnAttempt: func(cameraID string) {
			mu.Lock()
			attempts = append(attempts, cameraID)
			mu.Unlock()
		},
	})
	worker.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1"}, &mockUploader{})

	// Enqueue rejects payloads under 100 bytes; pad to satisfy it.
	payload := bytes.Repeat([]byte("0"), 100)
	if err := q.Enqueue(payload, time.Now(), "bridge_clock", "high"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	imgs, err := q.Peek(1)
	if err != nil || len(imgs) != 1 {
		t.Fatalf("Peek: %v (n=%d)", err, len(imgs))
	}

	before := time.Now()
	worker.uploadWithRetry("cam1", worker.currentState(t, "cam1"), &mockUploader{}, imgs[0], "test/cam1")

	worker.mu.RLock()
	attempt := worker.cameraFailures["cam1"].lastAttempt
	worker.mu.RUnlock()
	if attempt.IsZero() || attempt.Before(before) {
		t.Fatalf("uploadWithRetry did not record lastAttempt (got %v, want >= %v)", attempt, before)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(attempts) != 1 || attempts[0] != "cam1" {
		t.Fatalf("OnAttempt fired %v times with %v, want exactly [cam1]", len(attempts), attempts)
	}
}
