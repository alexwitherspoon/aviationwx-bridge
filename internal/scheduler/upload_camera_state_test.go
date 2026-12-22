package scheduler

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/queue"
)

func newTestQueue(t *testing.T, cameraID string) *queue.Queue {
	t.Helper()
	tmpDir, err := os.MkdirTemp("", "test-cam-state-*")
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
	return q
}

// Per-camera upload state is what the console shows the operator: the class
// of the last failure, its reason, and when the camera last attempted.
func TestGetCameraUploadState(t *testing.T) {
	q := newTestQueue(t, "cam1")
	w := NewUploadWorker(UploadWorkerConfig{})
	w.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1"}, &mockUploader{})

	// A fresh camera has zero state and the getter does not panic.
	if st := w.GetCameraUploadState("cam1"); st != (CameraUploadState{}) {
		t.Fatalf("fresh camera state = %+v, want zero", st)
	}

	hostKeyErr := errors.New("ssh host key mismatch for upload.aviationwx.org:2222 (got SHA256:a, want SHA256:b)")
	before := time.Now()
	failState := w.currentState(t, "cam1")
	w.recordFailure("cam1", failState, hostKeyErr)

	st := w.GetCameraUploadState("cam1")
	if st.LastFailureClass != "host_key_mismatch" {
		t.Fatalf("class = %q, want host_key_mismatch", st.LastFailureClass)
	}
	if st.LastFailure.Before(before) || st.LastFailure.After(time.Now().Add(time.Second)) {
		t.Fatalf("LastFailure = %v, want ~%v", st.LastFailure, before)
	}
	if !strings.Contains(st.LastFailureReason, "upload.aviationwx.org:2222") {
		t.Fatalf("reason %q does not carry the host-specific error", st.LastFailureReason)
	}
	if !st.LastAttempt.IsZero() {
		t.Fatalf("LastAttempt = %v, want zero (no attempt yet)", st.LastAttempt)
	}

	// An attempt through the funnel lands in the same state.
	if err := q.Enqueue(make([]byte, 100), time.Now(), "bridge_clock", "high"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	imgs, err := q.Peek(1)
	if err != nil || len(imgs) != 1 {
		t.Fatalf("Peek: %v (n=%d)", err, len(imgs))
	}
	w.uploadWithRetry("cam1", failState, &mockUploader{}, imgs[0], "test/cam1")

	if st = w.GetCameraUploadState("cam1"); st.LastAttempt.IsZero() {
		t.Fatal("LastAttempt not recorded after a funnel attempt")
	}

	// A removed camera returns zero state instead of panicking.
	w.RemoveQueue("cam1")
	if st := w.GetCameraUploadState("cam1"); st != (CameraUploadState{}) {
		t.Fatalf("removed camera state = %+v, want zero", st)
	}
}

// A probe failure is the signal for a dead endpoint with an idle queue. It
// must land in the per-camera state the console reads, not only in the
// worker-global probe fields where the last camera probed wins.
func TestProbeFailureRecordsCameraState(t *testing.T) {
	q := newTestQueue(t, "cam1")
	hostKeyErr := errors.New("ssh host key mismatch for upload.aviationwx.org:2222 (got SHA256:a, want SHA256:b)")
	worker := NewUploadWorker(UploadWorkerConfig{
		MinUploadInterval:       10 * time.Millisecond,
		ConnectionProbeInterval: 50 * time.Millisecond,
	})
	worker.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1"}, &mockUploader{err: hostKeyErr})
	worker.Start()
	defer worker.Stop()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := worker.GetCameraUploadState("cam1"); st.LastFailureClass == "host_key_mismatch" {
			if !strings.Contains(st.LastFailureReason, "upload.aviationwx.org:2222") {
				t.Fatalf("reason %q does not carry the host-specific error", st.LastFailureReason)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("probe failure did not record per-camera failure state")
}

// The orchestrator delegates to the upload worker and is nil-safe when no
// worker exists yet (no cameras added).
func TestOrchestratorGetCameraUploadState(t *testing.T) {
	orch, err := NewOrchestrator(OrchestratorConfig{
		QueueBasePath:   t.TempDir(),
		QueueMaxTotalMB: 10,
		QueueMaxHeapMB:  50,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Stop()

	if st := orch.GetCameraUploadState("cam1"); st != (CameraUploadState{}) {
		t.Fatalf("state without upload worker = %+v, want zero", st)
	}
}

// An auth failure is stored as the auth_failed class, so the console tells
// the operator to check credentials, not the host key.
func TestGetCameraUploadStateAuthFailure(t *testing.T) {
	q := newTestQueue(t, "cam1")
	w := NewUploadWorker(UploadWorkerConfig{})
	w.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1"}, &mockUploader{})

	failState := w.currentState(t, "cam1")
	w.recordFailure("cam1", failState, errors.New("ssh: unable to authenticate, no successful auth method was used"))
	w.handleAuthFailure("cam1", failState)

	if st := w.GetCameraUploadState("cam1"); st.LastFailureClass != "auth_failed" {
		t.Fatalf("class = %q, want auth_failed", st.LastFailureClass)
	}
}

// The console reason is capped at the same 200-rune cap the reporter uses
// for its messages.
func TestTruncateReason(t *testing.T) {
	if got := truncateReason("short"); got != "short" {
		t.Fatalf("short input modified: %q", got)
	}
	long := strings.Repeat("x", 500)
	if got := truncateReason(long); len([]rune(got)) != 200 {
		t.Fatalf("truncated to %d runes, want 200", len([]rune(got)))
	}
}

// Two cameras failing with different classes must each keep their own
// state. The per-camera keying is what makes the console useful: the
// worker-global probe fields only remember the last camera probed.
func TestProbeFailureStatePerCameraIsolation(t *testing.T) {
	q1 := newTestQueue(t, "cam1")
	q2 := newTestQueue(t, "cam2")

	worker := NewUploadWorker(UploadWorkerConfig{
		MinUploadInterval:       10 * time.Millisecond,
		ConnectionProbeInterval: 50 * time.Millisecond,
	})
	authErr := errors.New("ssh: unable to authenticate, no successful auth method was used")
	hostKeyErr := errors.New("ssh host key mismatch for upload.aviationwx.org:2222 (got SHA256:a, want SHA256:b)")
	worker.AddQueue("cam1", q1, CameraConfig{ID: "cam1", RemotePath: "test/cam1"}, &mockUploader{err: authErr})
	worker.AddQueue("cam2", q2, CameraConfig{ID: "cam2", RemotePath: "test/cam2"}, &mockUploader{err: hostKeyErr})
	worker.Start()
	defer worker.Stop()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s1 := worker.GetCameraUploadState("cam1")
		s2 := worker.GetCameraUploadState("cam2")
		if s1.LastFailureClass == "auth_failed" && s2.LastFailureClass == "host_key_mismatch" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	s1 := worker.GetCameraUploadState("cam1")
	s2 := worker.GetCameraUploadState("cam2")
	t.Fatalf("per-camera classes did not both land (cam1=%q cam2=%q)", s1.LastFailureClass, s2.LastFailureClass)
}

// The console shows the last failure, not a current-failure flag. A
// recovery does not clear it: an operator reopening a camera that failed
// yesterday still sees what last went wrong.
func TestSuccessDoesNotClearFailureState(t *testing.T) {
	q := newTestQueue(t, "cam1")
	w := NewUploadWorker(UploadWorkerConfig{})
	w.AddQueue("cam1", q, CameraConfig{ID: "cam1", RemotePath: "test/cam1"}, &mockUploader{})

	w.recordFailure("cam1", w.currentState(t, "cam1"), errors.New("ssh host key mismatch for upload.aviationwx.org:2222"))
	w.recordSuccess()

	st := w.GetCameraUploadState("cam1")
	if st.LastFailureClass != "host_key_mismatch" || st.LastFailure.IsZero() {
		t.Fatalf("success cleared the last-failure state: %+v", st)
	}
}
