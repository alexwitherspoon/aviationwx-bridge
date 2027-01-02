package main

// Issue #257: the stale-worker restart in retryFailedCameras tears the worker
// down with RemoveCamera, which deletes the queue directory and everything in
// it. Same shape as the silent-revival path: the queue was not the problem,
// but the backlog goes with it. The fix makes the wipe loud on both paths.

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/scheduler"
)

// testFailingCamera implements camera.Camera and never succeeds, so the
// worker's LastSuccess stays zero: the state the stale check reads for a
// camera that has never captured successfully.
type testFailingCamera struct{ id string }

func (c *testFailingCamera) Capture(ctx context.Context) ([]byte, error) {
	return nil, errors.New("capture always fails")
}
func (c *testFailingCamera) ID() string   { return c.id }
func (c *testFailingCamera) Type() string { return "http" }

// The stale branch of retryFailedCameras restarts a camera whose worker has
// not succeeded in a long time. The restart wipes the queue, so it must log
// what was discarded, with the count, before RemoveCamera runs.
func TestRetryFailedCameras_LogsDiscardedQueue(t *testing.T) {
	// The defaults never fire inside a test run: 600s grace and a 900s stale
	// floor. Zero grace and a 3-second stale window put the threshold at
	// max(3s, 3 x 1s capture interval) = 3s, reachable in a few seconds.
	t.Setenv("AVIATIONWX_READYZ_GRACE_SECONDS", "0")
	t.Setenv("AVIATIONWX_READYZ_STALE_SECONDS", "3")

	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := svc.AddCamera(config.Camera{
		ID:                     "cam1",
		Name:                   "cam1",
		Type:                   "http",
		Enabled:                true,
		SnapshotURL:            "http://127.0.0.1:1/snap",
		CaptureIntervalSeconds: 1,
		Upload: &config.Upload{
			Host:     "upload.example.test",
			Port:     2222,
			Username: "u",
			Password: "p",
		},
	}); err != nil {
		t.Fatalf("AddCamera: %v", err)
	}

	queueBase := t.TempDir()
	seedQueueImages(t, queueBase, "cam1", 2)

	var logBuf bytes.Buffer
	orch, err := scheduler.NewOrchestrator(scheduler.OrchestratorConfig{
		QueueBasePath:   queueBase,
		QueueMaxTotalMB: 10,
		QueueMaxHeapMB:  50,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { orch.Stop() })

	// A camera that never succeeds and an uploader that always fails:
	// LastSuccess stays zero, and the seeded images stay in the queue,
	// because a successful upload would delete them before the stale
	// check reads the count.
	if err := orch.AddCamera(
		&testFailingCamera{id: "cam1"},
		scheduler.CameraConfig{ID: "cam1", RemotePath: "test/cam1"},
		1,
		&testStatusUploader{err: errors.New("upload down")},
		nil,
	); err != nil {
		t.Fatalf("orch.AddCamera: %v", err)
	}
	// Start sets the uptime the stale check measures against, and starts
	// the capture and upload workers.
	if err := orch.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	bridge := &Bridge{
		configService:  svc,
		orchestrator:   orch,
		silenceMonitor: newUploadSilenceMonitor(),
		log:            logger.New(logger.Config{Level: "info", Format: "text", Output: &logBuf}),
		cameraWorkerStatus: map[string]*CameraWorkerStatus{
			"cam1": {CameraID: "cam1", Running: true},
		},
	}

	// The stale branch fires once uptime passes the 3s threshold. Poll
	// instead of sleeping a fixed duration, and stop as soon as the line
	// appears.
	deadline := time.Now().Add(20 * time.Second)
	var found bool
	for time.Now().Before(deadline) {
		bridge.retryFailedCameras()
		if strings.Contains(logBuf.String(), "queue discarded") {
			found = true
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !found {
		t.Fatalf("stale restart never logged a discarded queue; log:\n%s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "images=2") {
		t.Errorf("discard line does not carry the backlog count 2; log:\n%s", logBuf.String())
	}
}
