package scheduler

import (
	"bytes"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/queue"
)

// freshStateAfterSave simulates the config save for cameraID: the
// camera_updated event removes the worker (RemoveQueue) and re-adds it
// (AddQueue), which replaces the state object under the same ID. The
// camera must already be added; the returned object is the replacement.
func (w *UploadWorker) freshStateAfterSave(t *testing.T, cameraID string) *uploadFailureState {
	t.Helper()
	w.RemoveQueue(cameraID)

	tmpDir, err := os.MkdirTemp("", "test-instance-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(tmpDir) })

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
	q, err := queueMgr.CreateQueue(cameraID, queue.DefaultQueueConfig())
	if err != nil {
		t.Fatalf("Failed to create queue: %v", err)
	}
	w.AddQueue(cameraID, q, CameraConfig{ID: cameraID, RemotePath: "test/" + cameraID}, &mockUploader{})

	w.mu.RLock()
	fresh := w.cameraFailures[cameraID]
	w.mu.RUnlock()
	if fresh == nil {
		t.Fatal("AddQueue did not create a replacement state")
	}
	return fresh
}

// A config save is how an operator clears a resolved incident. A failure
// completion from an operation that started before the save must record on
// its own instance, not repopulate the cleared replacement state.
func TestStaleFailureDoesNotTouchReplacementState(t *testing.T) {
	cap := &noteCapture{}
	worker := NewUploadWorker(UploadWorkerConfig{NoteError: cap.note})
	q := newTestQueue(t, "cam1")
	worker.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1"}, &mockUploader{})
	old := worker.currentState(t, "cam1")
	fresh := worker.freshStateAfterSave(t, "cam1")

	worker.recordFailure("cam1", old, errors.New("sftp: ssh: host key mismatch"))

	worker.mu.RLock()
	if fresh.lastFailureClass != "" || fresh.lastFailureReason != "" || fresh.consecutiveFailures != 0 || !fresh.lastFailure.IsZero() {
		t.Fatalf("stale completion repopulated the replacement state: %+v", fresh)
	}
	if old.lastFailureClass == "" || old.consecutiveFailures != 1 || old.lastFailureReason == "" {
		t.Fatalf("stale completion did not record on its own instance: %+v", old)
	}
	worker.mu.RUnlock()

	// Worker-global accounting and the report are independent of the check:
	// the failure happened, and the health feed still hears about it.
	worker.mu.RLock()
	failed := worker.uploadsFailed
	worker.mu.RUnlock()
	if failed != 1 {
		t.Fatalf("uploadsFailed = %d, want 1", failed)
	}
	if i, _ := cap.find("upload.host_key_mismatch"); i < 0 {
		t.Fatalf("error report did not fire for a stale completion: %v", cap.fingerprints)
	}
}

// Same shape for the auth path: the backoff belongs to the instance that
// failed, so the replacement does not inherit a fail2ban backoff from a
// save it postdates.
func TestStaleAuthFailureDoesNotTouchReplacementState(t *testing.T) {
	worker := NewUploadWorker(UploadWorkerConfig{})
	q := newTestQueue(t, "cam1")
	worker.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1"}, &mockUploader{})
	old := worker.currentState(t, "cam1")
	fresh := worker.freshStateAfterSave(t, "cam1")

	worker.handleAuthFailure("cam1", old)

	worker.mu.RLock()
	if !fresh.backoffUntil.IsZero() || fresh.consecutiveFailures != 0 {
		t.Fatalf("stale auth failure wrote into the replacement state: %+v", fresh)
	}
	if old.backoffUntil.IsZero() || old.consecutiveFailures != 1 {
		t.Fatalf("stale auth failure did not record on its own instance: %+v", old)
	}
	worker.mu.RUnlock()
}

// The success reset clears the consecutive count of the instance that
// succeeded. A success from a replaced instance must not clear the
// replacement's count.
func TestStaleSuccessDoesNotTouchReplacementState(t *testing.T) {
	worker := NewUploadWorker(UploadWorkerConfig{})
	q := newTestQueue(t, "cam1")
	worker.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1"}, &mockUploader{})
	old := worker.currentState(t, "cam1")
	fresh := worker.freshStateAfterSave(t, "cam1")

	// The replacement has its own failures; the stale success must leave
	// them in place.
	worker.recordFailure("cam1", fresh, errors.New("boom"))
	worker.recordFailure("cam1", fresh, errors.New("boom again"))
	worker.mu.RLock()
	if fresh.consecutiveFailures != 2 {
		t.Fatalf("setup: fresh.consecutiveFailures = %d, want 2", fresh.consecutiveFailures)
	}
	worker.mu.RUnlock()

	worker.resetSuccess(old)

	worker.mu.RLock()
	if fresh.consecutiveFailures != 2 {
		t.Fatalf("stale success cleared the replacement's count: %d, want 2", fresh.consecutiveFailures)
	}
	if old.consecutiveFailures != 0 {
		t.Fatalf("stale success did not clear its own instance: %d, want 0", old.consecutiveFailures)
	}
	worker.mu.RUnlock()
}

// An attempt through the real funnel with a captured (now replaced) state
// records on that instance. The replacement's lastAttempt stays zero: the
// console's "Last Upload Attempt" and the silence baseline describe the
// saved configuration, not a save it postdates.
func TestStaleAttemptDoesNotTouchReplacementState(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "test-stale-attempt-*")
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
	if err := q.Enqueue(bytes.Repeat([]byte("0"), 100), time.Now(), "bridge_clock", "high"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	imgs, err := q.Peek(1)
	if err != nil || len(imgs) != 1 {
		t.Fatalf("Peek: %v (n=%d)", err, len(imgs))
	}

	worker.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1"}, &mockUploader{})
	old := worker.currentState(t, "cam1")

	// Config save, then a task from the old instance runs to completion.
	fresh := worker.freshStateAfterSave(t, "cam1")
	worker.uploadWithRetry("cam1", old, &mockUploader{}, imgs[0], "test/cam1")

	worker.mu.RLock()
	if fresh.lastAttempt.IsZero() == false {
		t.Fatalf("stale attempt wrote into the replacement state: %v", fresh.lastAttempt)
	}
	if old.lastAttempt.IsZero() {
		t.Fatal("stale attempt did not record on its own instance")
	}
	worker.mu.RUnlock()
}
