package main

import (
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
)

// The silence monitor's attempt feed is this wiring: if OnAttempt were
// dropped, the monitor would never see an attempt and every enabled camera
// would report no_attempts from first sight. Pin that initOrchestrator
// passes the callback through.
func TestOrchConfigWiresAttemptFeed(t *testing.T) {
	attempt := func(cameraID string) {}
	cfg := orchConfig("/dev/shm/aviationwx", config.GlobalSettings{}, nil, attempt, nil, logger.Default())
	if cfg.OnAttempt == nil {
		t.Fatal("OnAttempt not wired; the silence monitor would never see an attempt")
	}
}

// The upload worker's retry delay is a production tuning knob (5s default,
// conservative between two attempts on a failing endpoint) and tests can
// shorten it through OrchestratorConfig.RetryDelay. Pin that the bridge's
// wiring keeps the production value.
func TestOrchConfigPinsRetryDelay(t *testing.T) {
	cfg := orchConfig("/dev/shm/aviationwx", config.GlobalSettings{}, nil, nil, nil, logger.Default())
	if cfg.RetryDelay != 5*time.Second {
		t.Fatalf("RetryDelay = %v, want 5s", cfg.RetryDelay)
	}
}

// The silence floor and the readyz floor share one env knob, so the k8s
// readiness tuning and the upload silence window move together.
func TestSilenceThresholdFollowsEnv(t *testing.T) {
	t.Setenv("AVIATIONWX_READYZ_STALE_SECONDS", "300")
	cam := config.Camera{CaptureIntervalSeconds: 60}
	if got := cameraStaleThreshold(cameraCaptureInterval(cam)); got != 300*time.Second {
		t.Fatalf("silence threshold = %v, want 300s (AVIATIONWX_READYZ_STALE_SECONDS)", got)
	}
}

// The per-camera threshold main.go passes to each camera is the readyz
// formula: max(minStale, 3x capture interval), with the 60s interval
// fallback chain.
func TestCameraStaleThresholdFormula(t *testing.T) {
	t.Setenv("AVIATIONWX_READYZ_STALE_SECONDS", "900")

	tests := []struct {
		name     string
		interval time.Duration
		want     time.Duration
	}{
		{"short interval, floor wins", 60 * time.Second, 900 * time.Second},
		{"exactly at floor", 5 * time.Minute, 900 * time.Second},
		{"long interval, 3x wins", 10 * time.Minute, 30 * time.Minute},
		{"zero interval falls back to 60s", 0, 900 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cameraStaleThreshold(tt.interval); got != tt.want {
				t.Fatalf("cameraStaleThreshold(%v) = %v, want %v", tt.interval, got, tt.want)
			}
		})
	}

	camTests := []struct {
		name string
		cam  config.Camera
		want time.Duration
	}{
		{"capture interval seconds", config.Camera{CaptureIntervalSeconds: 120}, 120 * time.Second},
		{"legacy interval seconds", config.Camera{IntervalSeconds: 90}, 90 * time.Second},
		{"neither set, 60s default", config.Camera{}, 60 * time.Second},
	}
	for _, tt := range camTests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cameraCaptureInterval(tt.cam); got != tt.want {
				t.Fatalf("cameraCaptureInterval() = %v, want %v", got, tt.want)
			}
		})
	}
}
