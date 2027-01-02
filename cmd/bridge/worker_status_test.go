package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/scheduler"
)

// testStatusCamera implements camera.Camera with a fixed payload. The
// payload only needs to satisfy the queue's 100-byte minimum; the EXIF
// stamp falls back to the original data when it fails.
type testStatusCamera struct {
	id   string
	data []byte
}

func (c *testStatusCamera) Capture(ctx context.Context) ([]byte, error) { return c.data, nil }
func (c *testStatusCamera) ID() string                                  { return c.id }
func (c *testStatusCamera) Type() string                                { return "http" }

// testStatusUploader implements upload.Client that always fails.
type testStatusUploader struct{ err error }

func (u *testStatusUploader) Upload(remotePath string, data []byte) error { return u.err }
func (u *testStatusUploader) TestConnection() error                       { return u.err }

// The console reads getWorkerStatus per camera and merges it into
// /api/cameras. After a failed upload, the operator-visible state must name
// the failure class and the attempt state, not just "upload failed".
func TestGetWorkerStatusUploadFields(t *testing.T) {
	orch, err := scheduler.NewOrchestrator(scheduler.OrchestratorConfig{
		QueueBasePath:   t.TempDir(),
		QueueMaxTotalMB: 10,
		QueueMaxHeapMB:  50,
		// A failing uploader needs two attempts before the failure state
		// is recorded; the production 5s retry delay would make this test
		// wait that long per run.
		RetryDelay: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	defer orch.Stop()

	upErr := errors.New("connection reset by peer")
	if err := orch.AddCamera(
		&testStatusCamera{id: "cam1", data: bytes.Repeat([]byte("0"), 100)},
		scheduler.CameraConfig{ID: "cam1", RemotePath: "test/cam1"},
		1,
		&testStatusUploader{err: upErr},
		nil,
	); err != nil {
		t.Fatalf("AddCamera: %v", err)
	}
	if err := orch.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	bridge := &Bridge{
		cameraWorkerStatus: map[string]*CameraWorkerStatus{
			"cam1": {CameraID: "cam1", Running: true, LastAttempt: time.Now()},
		},
		orchestrator: orch,
	}

	var status map[string]interface{}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		status = bridge.getWorkerStatus("cam1")
		if _, ok := status["worker_last_upload_failure_class"]; ok {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if _, ok := status["worker_last_upload_failure_class"]; !ok {
		t.Fatalf("worker status never reported an upload failure class: %v", status)
	}

	if class := status["worker_last_upload_failure_class"]; class != "other" {
		t.Fatalf("class = %v, want other", class)
	}
	if reason, _ := status["worker_last_upload_failure_reason"].(string); !strings.Contains(reason, "connection reset by peer") {
		t.Fatalf("reason = %q, want the raw upload error", reason)
	}
	if _, ok := status["worker_last_upload_failure"].(string); !ok {
		t.Fatalf("worker_last_upload_failure missing or not a time: %v", status["worker_last_upload_failure"])
	}
	if _, ok := status["worker_last_upload_attempt"].(string); !ok {
		t.Fatalf("worker_last_upload_attempt missing: %v", status)
	}
	if running := status["worker_running"]; running != true {
		t.Fatalf("worker_running = %v, want true", running)
	}
}

// A bridge without an orchestrator (cameras disabled) must not panic and
// keeps reporting the capture-side fields.
func TestGetWorkerStatusWithoutOrchestrator(t *testing.T) {
	bridge := &Bridge{
		cameraWorkerStatus: map[string]*CameraWorkerStatus{
			"cam1": {CameraID: "cam1", Running: false, LastError: "Not started"},
		},
	}
	status := bridge.getWorkerStatus("cam1")
	if status["worker_running"] != false {
		t.Fatalf("worker_running = %v, want false", status["worker_running"])
	}
	if _, ok := status["worker_last_upload_failure_class"]; ok {
		t.Fatalf("upload fields must be absent without an orchestrator: %v", status)
	}
}
