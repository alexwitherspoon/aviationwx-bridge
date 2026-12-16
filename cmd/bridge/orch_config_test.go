package main

import (
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
)

// The no-attempt detector's production enablement is this config: a zero
// NoAttemptCheckInterval silently disables the detector, so the values
// initOrchestrator passes are pinned here.
func TestOrchConfigEnablesNoAttemptDetector(t *testing.T) {
	cfg := orchConfig("/dev/shm/aviationwx", config.GlobalSettings{}, nil, nil, logger.Default())
	if cfg.NoAttemptCheckInterval <= 0 {
		t.Fatalf("NoAttemptCheckInterval = %v, want > 0 (0 silently disables the detector)", cfg.NoAttemptCheckInterval)
	}
	if cfg.NoAttemptThreshold != readyzMinStale() {
		t.Fatalf("NoAttemptThreshold = %v, want readyzMinStale() = %v", cfg.NoAttemptThreshold, readyzMinStale())
	}
}

// The worker default floor and the readyz floor share one env knob.
func TestOrchConfigThresholdFollowsEnv(t *testing.T) {
	t.Setenv("AVIATIONWX_READYZ_STALE_SECONDS", "300")
	cfg := orchConfig("/dev/shm/aviationwx", config.GlobalSettings{}, nil, nil, logger.Default())
	if cfg.NoAttemptThreshold != 300*time.Second {
		t.Fatalf("NoAttemptThreshold = %v, want 300s (AVIATIONWX_READYZ_STALE_SECONDS)", cfg.NoAttemptThreshold)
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
