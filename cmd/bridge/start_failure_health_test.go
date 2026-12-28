package main

// Issue #207: a camera that fails before the orchestrator takes it (the
// addCamera createCamera/createUploader/config path) is never held by the
// upload worker. The health report's cameras subsystem reads CameraStats
// from the orchestrator, finds nothing for that camera, and reports
// operational while the inventory in the same report lists it as enabled.
// The subsystem must degrade and name the camera and the add-camera error,
// so a failed-to-start camera is visible where operators and dashboards
// look, not only as a delayed upload.no_attempts fingerprint or a console
// worker_error a field operator may never open.

import (
	"strings"
	"testing"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/bridgeapi"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/scheduler"
)

// newHealthTestBridge builds a Bridge with a real config service and an
// empty orchestrator, the state buildAPIHealthRequest reads.
func newHealthTestBridge(t *testing.T) (*Bridge, *config.Service) {
	t.Helper()
	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	orch, err := scheduler.NewOrchestrator(scheduler.OrchestratorConfig{
		QueueBasePath:   t.TempDir(),
		QueueMaxTotalMB: 10,
		QueueMaxHeapMB:  50,
	})
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(orch.Stop)
	return &Bridge{
		configService:      svc,
		orchestrator:       orch,
		log:                logger.Default(),
		cameraWorkerStatus: make(map[string]*CameraWorkerStatus),
	}, svc
}

// A camera whose addCamera fails must degrade the cameras subsystem and
// carry the camera id and the add-camera error in the subsystem detail.
func TestHealthCamerasSubsystemDegradesOnStartFailure(t *testing.T) {
	bridge, svc := newHealthTestBridge(t)

	// An enabled camera with no upload config: addCamera fails at the
	// "Upload configuration missing" check, before the orchestrator takes
	// the camera. The type is valid so createCamera succeeds and the
	// failure lands on the upload-config path.
	cam := config.Camera{
		ID:          "cam1",
		Name:        "Cam One",
		Type:        "http",
		SnapshotURL: "http://127.0.0.1:1/snapshot.jpg",
		Enabled:     true,
	}
	if _, err := svc.AddCamera(cam); err != nil {
		t.Fatalf("AddCamera config: %v", err)
	}

	if err := bridge.addCamera(cam); err == nil {
		t.Fatal("addCamera expected to fail for a camera with no upload config")
	}

	// The orchestrator holds nothing: the camera failed before AddCamera.
	req := bridge.buildAPIHealthRequest()

	// The inventory still lists the camera as enabled; the subsystem must
	// not contradict it by staying operational.
	camSub, ok := req.Subsystems["cameras"]
	if !ok {
		t.Fatalf("cameras subsystem missing from health report: %v", req.Subsystems)
	}
	if camSub.Status != bridgeapi.StatusDegraded {
		t.Fatalf("cameras subsystem status = %q, want %q (camera failed to start but the report says healthy)",
			camSub.Status, bridgeapi.StatusDegraded)
	}

	// The detail must name the failed camera and the add-camera error, so
	// the operator sees which camera and why, not just that something is
	// wrong.
	failures, ok := camSub.Detail["start_failures"].([]map[string]interface{})
	if !ok || len(failures) != 1 {
		t.Fatalf("start_failures detail = %v, want one entry", camSub.Detail["start_failures"])
	}
	if got := failures[0]["id"]; got != "cam1" {
		t.Fatalf("start_failures[0].id = %v, want cam1", got)
	}
	if got, _ := failures[0]["error"].(string); !strings.Contains(got, "Upload configuration missing") {
		t.Fatalf("start_failures[0].error = %q, want it to name the add-camera failure", got)
	}
}

// The degradation must be precise: a camera that is being added (status
// present, not running, no error yet) or a disabled camera must not trip
// it. This pins the confirmed-failure signal against a naive
// "enabled but not held" mismatch that would flap on the in-progress
// window.
func TestHealthCamerasSubsystemNoFalsePositive(t *testing.T) {
	t.Run("in-progress add does not degrade", func(t *testing.T) {
		bridge, svc := newHealthTestBridge(t)
		cam := config.Camera{ID: "cam1", Name: "Cam One", Type: "http", Enabled: true}
		if _, err := svc.AddCamera(cam); err != nil {
			t.Fatalf("AddCamera config: %v", err)
		}
		// addCamera creates the status entry up front and leaves LastError
		// empty until it either fails or succeeds; model the in-progress
		// state directly.
		bridge.cameraWorkerStatus["cam1"] = &CameraWorkerStatus{CameraID: "cam1", Running: false}

		req := bridge.buildAPIHealthRequest()
		if got := req.Subsystems["cameras"].Status; got != bridgeapi.StatusOperational {
			t.Fatalf("cameras subsystem status = %q, want %q (in-progress add is not a start failure)",
				got, bridgeapi.StatusOperational)
		}
	})

	t.Run("disabled camera does not degrade", func(t *testing.T) {
		bridge, svc := newHealthTestBridge(t)
		cam := config.Camera{ID: "cam1", Name: "Cam One", Type: "http", Enabled: false}
		if _, err := svc.AddCamera(cam); err != nil {
			t.Fatalf("AddCamera config: %v", err)
		}

		req := bridge.buildAPIHealthRequest()
		if got := req.Subsystems["cameras"].Status; got != bridgeapi.StatusOperational {
			t.Fatalf("cameras subsystem status = %q, want %q (a disabled camera is not a start failure)",
				got, bridgeapi.StatusOperational)
		}
	})
}
