package main

import (
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/scheduler"
)

func TestReadinessWithNilOrchestrator(t *testing.T) {
	ok, msg := readinessWithNilOrchestrator(false)
	if !ok || msg != "" {
		t.Fatalf("no enabled cameras: want ready; ok=%v msg=%q", ok, msg)
	}
	ok, msg = readinessWithNilOrchestrator(true)
	if ok || msg != "orchestrator not initialized" {
		t.Fatalf("enabled cameras, no orchestrator: want not ready; ok=%v msg=%q", ok, msg)
	}
}

func TestEvalProcessReadiness(t *testing.T) {
	t.Run("orchestrator_not_running", func(t *testing.T) {
		ok, msg := evalProcessReadiness(scheduler.OrchestratorStatus{Running: false})
		if ok || msg != "orchestrator not running" {
			t.Fatalf("want not ready / orchestrator not running; ok=%v msg=%q", ok, msg)
		}
	})

	t.Run("orchestrator_running", func(t *testing.T) {
		ok, msg := evalProcessReadiness(scheduler.OrchestratorStatus{Running: true})
		if !ok || msg != "" {
			t.Fatalf("want ready; ok=%v msg=%q", ok, msg)
		}
	})
}

// A camera that has never captured, or whose last capture is very stale, must not
// flip readiness. The workers retry on their own; a down source is per-camera status,
// not a reason to mark the whole bridge not-ready or restart the container.
func TestProcessReadinessIgnoresCameraHealth(t *testing.T) {
	now := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	orch := scheduler.OrchestratorStatus{
		Running:     true,
		CameraCount: 2,
		CameraStats: []scheduler.CameraStatus{
			{
				CameraID:     "never-captured",
				CaptureStats: scheduler.CaptureStats{Interval: time.Minute},
				LastSuccess:  time.Time{},
			},
			{
				CameraID:     "stale-24h",
				CaptureStats: scheduler.CaptureStats{Interval: time.Minute},
				LastSuccess:  now.Add(-24 * time.Hour),
			},
		},
	}
	ok, msg := evalProcessReadiness(orch)
	if !ok || msg != "" {
		t.Fatalf("camera staleness must not flip readiness; ok=%v msg=%q", ok, msg)
	}
}
