package main

// Issue #203 fix-scope item 3 (auto-revival): a camera whose upload pipeline
// has gone silent (no upload attempt within cameraStaleThreshold) must be
// restarted by the periodic check, with no human action. The silence monitor
// already detects and reports this; the gap was that nothing acted on it. The
// fix revives a silent camera by rebuilding its worker (the same remove-then-
// re-add a console save and the 15-minute retry loop use) and resetting the
// silence baseline so the rebuild is bounded to one per stale threshold rather
// than every minute.

import (
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/scheduler"
)

func testQuietLogger() *logger.Logger {
	return logger.New(logger.Config{Level: "info", Format: "text", Output: io.Discard})
}

// newRevivalTestBridge wires a Bridge over a real orchestrator (never started,
// so no capture timers or network) and a config service holding one enabled
// HTTP camera with upload credentials. The orchestrator is pre-populated with
// the camera's worker so a revive has something to tear down and rebuild.
func newRevivalTestBridge(t *testing.T, oldAttempt time.Time) (*Bridge, config.Camera, *scheduler.Orchestrator) {
	t.Helper()

	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	cam, err := svc.AddCamera(config.Camera{
		ID:                     "cam1",
		Name:                   "cam1",
		Type:                   "http",
		Enabled:                true,
		SnapshotURL:            "http://127.0.0.1:1/snap",
		CaptureIntervalSeconds: 60,
		Upload: &config.Upload{
			Host:     "upload.example.test",
			Port:     2222,
			Username: "u",
			Password: "p",
		},
	})
	if err != nil {
		t.Fatalf("AddCamera: %v", err)
	}

	orch, err := scheduler.NewOrchestrator(scheduler.OrchestratorConfig{
		QueueBasePath:   t.TempDir(),
		QueueMaxTotalMB: 10,
		QueueMaxHeapMB:  50,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(func() { orch.Stop() })

	// Register the "before" worker. The orchestrator is not started, so
	// AddCamera registers it without launching capture timers.
	if err := orch.AddCamera(
		&testStatusCamera{id: "cam1", data: bytes.Repeat([]byte("0"), 100)},
		scheduler.CameraConfig{ID: "cam1", RemotePath: "test/cam1"},
		60,
		&testStatusUploader{},
		nil,
	); err != nil {
		t.Fatalf("orch.AddCamera: %v", err)
	}

	bridge := &Bridge{
		configService:  svc,
		orchestrator:   orch,
		silenceMonitor: newUploadSilenceMonitor(),
		log:            testQuietLogger(),
		cameraWorkerStatus: map[string]*CameraWorkerStatus{
			"cam1": {CameraID: "cam1", Running: true, LastAttempt: oldAttempt},
		},
	}
	return bridge, cam, orch
}

// TestSilentCameraReviveRestartsWorkerAndResetsClock is the acceptance test:
// a silent camera is revived by the periodic check. The worker is rebuilt and
// the silence clock is reset, so the camera is not re-reported on the next
// tick. Before the fix the check only reported, leaving the baseline stale and
// the dead worker in place.
func TestSilentCameraReviveRestartsWorkerAndResetsClock(t *testing.T) {
	oldAttempt := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	bridge, cam, _ := newRevivalTestBridge(t, oldAttempt)

	now0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	// First sight sets the baseline; a fresh camera is not silent.
	if s := bridge.silenceMonitor.check([]config.Camera{cam}, now0); len(s) != 0 {
		t.Fatalf("fresh camera reported silent: %v", s)
	}

	// Twenty minutes on, past the 15-minute threshold: the periodic check
	// must detect the silence, rebuild the worker, and reset the clock.
	bridge.checkAndReviveSilence(now0.Add(20 * time.Minute))

	// Guard: the revive reset the silence clock, so the camera is not
	// re-reported one minute later. Without the reset the baseline is still
	// 21 minutes old and the camera stays reportable, which would rebuild it
	// every minute.
	if s := bridge.silenceMonitor.check([]config.Camera{cam}, now0.Add(21*time.Minute)); len(s) != 0 {
		t.Fatalf("silent camera re-reported one minute after revival; the baseline was not reset: %v", s)
	}

	// Action: the worker was rebuilt. addCamera recreates the status entry
	// with a fresh LastAttempt; a report-only check leaves the old one.
	bridge.workerStatusMu.RLock()
	st := bridge.cameraWorkerStatus["cam1"]
	bridge.workerStatusMu.RUnlock()
	if st == nil {
		t.Fatal("camera worker status vanished after revival; the worker was not rebuilt")
	}
	if !st.Running {
		t.Fatal("camera worker is not running after revival")
	}
	if !st.LastAttempt.After(oldAttempt) {
		t.Fatalf("LastAttempt = %v, want newer than %v: addCamera did not re-run on revival", st.LastAttempt, oldAttempt)
	}
}

// TestSilentCameraReviveWithoutOrchestratorKeepsReporting pins the degenerate
// guard: with no orchestrator there is nothing to revive, so the check must
// not panic and must keep reporting the camera every tick (no baseline reset).
func TestSilentCameraReviveWithoutOrchestratorKeepsReporting(t *testing.T) {
	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	cam, err := svc.AddCamera(config.Camera{
		ID:                     "cam1",
		Name:                   "cam1",
		Type:                   "http",
		Enabled:                true,
		SnapshotURL:            "http://127.0.0.1:1/snap",
		CaptureIntervalSeconds: 60,
		Upload: &config.Upload{
			Host:     "upload.example.test",
			Port:     2222,
			Username: "u",
			Password: "p",
		},
	})
	if err != nil {
		t.Fatalf("AddCamera: %v", err)
	}

	bridge := &Bridge{
		configService:  svc,
		orchestrator:   nil,
		silenceMonitor: newUploadSilenceMonitor(),
		log:            testQuietLogger(),
	}

	now0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	bridge.silenceMonitor.check([]config.Camera{cam}, now0)

	// Must not panic with a nil orchestrator.
	bridge.checkAndReviveSilence(now0.Add(20 * time.Minute))

	// The baseline was not reset, so the camera is still reportable: the
	// detector keeps firing while there is no orchestrator to fix it.
	if s := bridge.silenceMonitor.check([]config.Camera{cam}, now0.Add(21*time.Minute)); len(s) != 1 {
		t.Fatalf("nil-orchestrator check must keep reporting the silent camera: %v", s)
	}
}
