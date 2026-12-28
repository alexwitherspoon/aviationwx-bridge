package main

// Target test for issue #226: a bridge that booted with zero cameras must
// still start the orchestrator. AddCamera's hot-start guard keys off
// startTime, which only Start() sets; if boot skips Start with no cameras,
// a camera added later from the console never gets its workers and stays
// dead until the container restarts.

import (
	"context"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/scheduler"
)

// zeroBootCamera returns non-image bytes on purpose: the test observes that
// the capture worker started (CapturesTotal increments before the capture
// attempt), not that the capture pipeline succeeds.
type zeroBootCamera struct{}

func (c *zeroBootCamera) Capture(ctx context.Context) ([]byte, error) {
	return []byte("not-an-image"), nil
}
func (c *zeroBootCamera) ID() string   { return "late-cam" }
func (c *zeroBootCamera) Type() string { return "http" }

type zeroBootUploader struct{}

func (u *zeroBootUploader) Upload(remotePath string, data []byte) error { return nil }
func (u *zeroBootUploader) TestConnection() error                       { return nil }

func TestZeroCameraBootStartsOrchestrator(t *testing.T) {
	logger.Init()
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if cams := svc.ListCameras(); len(cams) != 0 {
		t.Fatalf("fixture should boot with zero cameras, got %d", len(cams))
	}

	orchCfg := scheduler.DefaultOrchestratorConfig()
	orchCfg.QueueBasePath = tmpDir
	orch, err := scheduler.NewOrchestrator(orchCfg)
	if err != nil {
		t.Fatalf("NewOrchestrator: %v", err)
	}
	t.Cleanup(orch.Stop)

	b := &Bridge{
		configService: svc,
		orchestrator:  orch,
		log:           logger.Default(),
	}

	b.startOrchestrator()

	if err := orch.AddCamera(&zeroBootCamera{}, scheduler.CameraConfig{ID: "late-cam", RemotePath: "."}, 60, &zeroBootUploader{}, nil); err != nil {
		t.Fatalf("AddCamera: %v", err)
	}

	// A started capture worker runs an initial capture immediately; poll
	// briefly instead of a fixed sleep.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, cs := range orch.GetStatus().CameraStats {
			if cs.CameraID == "late-cam" && cs.CaptureStats.CapturesTotal > 0 {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("camera added to a zero-camera boot never started its capture worker (CapturesTotal stayed 0)")
}
