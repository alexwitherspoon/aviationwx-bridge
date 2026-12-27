package scheduler

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/queue"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/upload"
)

// noteCapture records NoteError invocations. Synchronized: the probe test
// appends from the worker goroutine while the test goroutine reads.
type noteCapture struct {
	mu           sync.Mutex
	fingerprints []string
	messages     []string
}

func (n *noteCapture) note(fingerprint, message string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.fingerprints = append(n.fingerprints, fingerprint)
	n.messages = append(n.messages, message)
}

func (n *noteCapture) find(fingerprint string) (int, string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for i, fp := range n.fingerprints {
		if fp == fingerprint {
			return i, n.messages[i]
		}
	}
	return -1, ""
}

// count returns how many times a fingerprint was reported.
func (n *noteCapture) count(fingerprint string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	c := 0
	for _, fp := range n.fingerprints {
		if fp == fingerprint {
			c++
		}
	}
	return c
}

func TestRecordFailureReportsFingerprint(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"host key mismatch", fmt.Errorf("ssh dial: %w", errors.New("ssh host key mismatch for upload.aviationwx.org:2222 (got SHA256:a, want SHA256:b)")), "upload.host_key_mismatch"},
		{"auth failure", errors.New("ssh: unable to authenticate, no successful auth method was used"), "upload.auth_failed"},
		{"upload deadline", fmt.Errorf("upload timeout after 5m0s: %w", upload.ErrUploadDeadline), "upload.timeout"},
		{"generic", errors.New("connection reset by peer"), "upload.other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cap := &noteCapture{}
			w := NewUploadWorker(UploadWorkerConfig{NoteError: cap.note})
			// AddQueue seeds cameraFailures in the live path; pass the
			// seeded state, as a scheduled task would.
			w.cameraFailures["cam1"] = &uploadFailureState{}
			w.recordFailure("cam1", w.cameraFailures["cam1"], tt.err)

			i, msg := cap.find(tt.want)
			if i < 0 {
				t.Fatalf("expected fingerprint %q, got %v", tt.want, cap.fingerprints)
			}
			if !strings.Contains(msg, "cam1") {
				t.Fatalf("message %q does not name the camera", msg)
			}
		})
	}
}

func TestRecordFailureWithoutCallbackIsSafe(t *testing.T) {
	w := NewUploadWorker(UploadWorkerConfig{})
	w.cameraFailures["cam1"] = &uploadFailureState{}
	w.recordFailure("cam1", w.cameraFailures["cam1"], errors.New("boom"))
}

// The callback must run after w.mu is released: stats consumers take the
// worker's read lock, and invoking the callback under the write lock
// deadlocks. Run recordFailure in a goroutine so a regression times out
// instead of hanging the suite.
func TestRecordFailureCallbackRunsOutsideLock(t *testing.T) {
	w := NewUploadWorker(UploadWorkerConfig{})
	w.cameraFailures["cam1"] = &uploadFailureState{}
	w.noteError = func(fingerprint, message string) {
		// Read a stat under the worker's read lock, as stats consumers do.
		// This only completes if recordFailure released w.mu first.
		w.mu.RLock()
		_ = w.uploadsFailed
		w.mu.RUnlock()
	}
	done := make(chan struct{})
	go func() {
		w.recordFailure("cam1", nil, errors.New("boom"))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("recordFailure did not return: callback invoked while holding w.mu?")
	}
}

// A camera removed mid-upload has no failure state reachable by ID. The
// captured-state design passes a nil in that case; the failure must still
// be counted and reported instead of panicking and dropping the report.
func TestRecordFailureCameraRemovedMidUpload(t *testing.T) {
	cap := &noteCapture{}
	w := NewUploadWorker(UploadWorkerConfig{NoteError: cap.note})
	w.recordFailure("gone", nil, errors.New("ssh host key mismatch for upload.aviationwx.org:2222"))
	w.handleAuthFailure("gone", nil)

	if i, _ := cap.find("upload.host_key_mismatch"); i < 0 {
		t.Fatalf("expected report for removed camera, got %v", cap.fingerprints)
	}
}

// The probe is the signal for a dead endpoint with an idle queue; its
// failure must report the same class as an upload attempt would.
func TestProbeFailureReportsFingerprint(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "test-probe-report-*")
	if err != nil {
		t.Fatalf("Failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	cap := &noteCapture{}
	worker := NewUploadWorker(UploadWorkerConfig{
		MinUploadInterval:       10 * time.Millisecond,
		ConnectionProbeInterval: 50 * time.Millisecond,
		NoteError:               cap.note,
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

	hostKeyErr := errors.New("ssh host key mismatch for upload.aviationwx.org:2222 (got SHA256:a, want SHA256:b)")
	worker.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1"}, &mockUploader{err: hostKeyErr})
	worker.Start()
	defer worker.Stop()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if i, msg := cap.find("upload.host_key_mismatch"); i >= 0 && strings.Contains(msg, "probe") {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("probe failure not reported; got %v", cap.fingerprints)
}

func TestIsAuthErrorUnchangedSemantics(t *testing.T) {
	w := NewUploadWorker(UploadWorkerConfig{})
	if !w.isAuthError(errors.New("ssh: unable to authenticate, no successful auth method was used")) {
		t.Fatal("auth method error should classify as auth")
	}
	if w.isAuthError(errors.New("ssh host key mismatch for upload.aviationwx.org:2222 (got SHA256:a, want SHA256:b)")) {
		t.Fatal("host key mismatch must not classify as auth")
	}
	if w.isAuthError(nil) {
		t.Fatal("nil must not classify as auth")
	}
}
