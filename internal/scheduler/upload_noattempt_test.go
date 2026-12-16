package scheduler

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/queue"
)

func TestCameraNoAttemptsDecision(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name        string
		addedAt     time.Time
		lastAttempt time.Time
		want        bool
	}{
		{"recent attempt", now.Add(-5 * time.Minute), now.Add(-5 * time.Minute), false},
		{"attempt beyond threshold", now.Add(-2 * time.Hour), now.Add(-2 * time.Hour), true},
		{"never attempted, within grace", now.Add(-1 * time.Minute), time.Time{}, false},
		{"never attempted, beyond grace", now.Add(-30 * time.Minute), time.Time{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &uploadFailureState{addedAt: tt.addedAt, lastAttempt: tt.lastAttempt}
			if got := cameraNoAttempts(st, now, 10*time.Minute); got != tt.want {
				t.Fatalf("cameraNoAttempts() = %v, want %v", got, tt.want)
			}
		})
	}
}

// A dead pipeline is the state no other signal covers: the camera is enabled,
// nothing is queued or uploaded, and nothing anywhere says so. The worker's
// periodic check must report it; a fresh attempt stops the report within the
// window, and the detector re-arms when silence crosses the threshold again.
func TestNoAttemptCheckReportsAndClears(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "test-no-attempt-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	cap := &noteCapture{}
	worker := NewUploadWorker(UploadWorkerConfig{
		NoAttemptCheckInterval: 50 * time.Millisecond,
		NoAttemptThreshold:     100 * time.Millisecond,
		NoteError:              cap.note,
	})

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
	worker.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1", Enabled: true}, &mockUploader{})

	worker.Start()
	defer worker.Stop()

	// Silence beyond the grace window must be reported.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if i, msg := cap.find("upload.no_attempts:cam1"); i >= 0 && strings.Contains(msg, "cam1") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if i, _ := cap.find("upload.no_attempts:cam1"); i < 0 {
		t.Fatalf("no-attempt silence not reported; got %v", cap.fingerprints)
	}

	// A fresh attempt resets the silence clock. Settle one tick so any
	// check cycle that started before the set has finished reporting.
	worker.mu.Lock()
	worker.cameraFailures["cam1"].lastAttempt = time.Now()
	worker.mu.Unlock()
	time.Sleep(50 * time.Millisecond)

	// While within the threshold window (100ms) the camera is not silent,
	// so no re-fire.
	countBefore := cap.count("upload.no_attempts:cam1")
	time.Sleep(40 * time.Millisecond)
	if got := cap.count("upload.no_attempts:cam1"); got != countBefore {
		t.Fatalf("no_attempts re-fired within the threshold window after a fresh attempt: %d before, %d after", countBefore, got)
	}

	// Silence past the threshold re-arms the report: the pipeline is still
	// dead, and the operator needs the signal to keep coming.
	deadline2 := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline2) {
		if cap.count("upload.no_attempts:cam1") > countBefore {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no_attempts did not re-arm after the threshold elapsed")
}

// A disabled camera is not expected to upload and must never be reported.
func TestNoAttemptCheckSkipsDisabledCamera(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "test-no-attempt-disabled-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	cap := &noteCapture{}
	worker := NewUploadWorker(UploadWorkerConfig{
		NoAttemptCheckInterval: 50 * time.Millisecond,
		NoAttemptThreshold:     100 * time.Millisecond,
		NoteError:              cap.note,
	})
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
	worker.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1", Enabled: false}, &mockUploader{})
	worker.Start()
	defer worker.Stop()

	time.Sleep(500 * time.Millisecond)
	if i, _ := cap.find("upload.no_attempts:cam1"); i >= 0 {
		t.Fatalf("disabled camera reported: %v", cap.messages[i])
	}
}

// The detector's core assumption: an attempt through the real funnel
// (uploadWithRetry) records lastAttempt. If that line were removed, every
// test above still passes and healthy cameras would false-positive in
// production, so it is pinned here directly.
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

	worker := NewUploadWorker(UploadWorkerConfig{})
	worker.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1", Enabled: true}, &mockUploader{})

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
	worker.uploadWithRetry("cam1", &mockUploader{}, imgs[0], "test/cam1")

	worker.mu.RLock()
	attempt := worker.cameraFailures["cam1"].lastAttempt
	worker.mu.RUnlock()
	if attempt.IsZero() || attempt.Before(before) {
		t.Fatalf("uploadWithRetry did not record lastAttempt (got %v, want >= %v)", attempt, before)
	}
}

// A per-camera threshold (the readyz formula, set by main.go) wins over the
// worker default: the camera fires at 100ms even though the default is 1h.
func TestNoAttemptCheckPerCameraThreshold(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "test-per-camera-threshold-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	cap := &noteCapture{}
	worker := NewUploadWorker(UploadWorkerConfig{
		NoAttemptCheckInterval: 50 * time.Millisecond,
		NoAttemptThreshold:     time.Hour,
		NoteError:              cap.note,
	})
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
	worker.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1", Enabled: true, NoAttemptThreshold: 100 * time.Millisecond}, &mockUploader{})
	worker.Start()
	defer worker.Stop()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if i, _ := cap.find("upload.no_attempts:cam1"); i >= 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("per-camera threshold did not win over the worker default")
}

// Worker default threshold resolution: unset = 15m, explicit values kept.
func TestNoAttemptThresholdDefaultResolution(t *testing.T) {
	w := NewUploadWorker(UploadWorkerConfig{})
	if w.noAttemptThreshold != 15*time.Minute {
		t.Fatalf("default threshold = %v, want 15m", w.noAttemptThreshold)
	}
	w2 := NewUploadWorker(UploadWorkerConfig{NoAttemptThreshold: 7 * time.Minute})
	if w2.noAttemptThreshold != 7*time.Minute {
		t.Fatalf("explicit threshold = %v, want 7m", w2.noAttemptThreshold)
	}
}
