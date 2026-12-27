package main

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

// silenceBreached is the silence rule with controlled timestamps: no upload
// attempt within threshold of the last attempt, or, for a camera that never
// attempted, within threshold of when it was first seen. Same shape as the
// readyz staleness rule.
func TestSilenceBreachedDecision(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		addedAt     time.Time
		lastAttempt time.Time
		threshold   time.Duration
		want        bool
	}{
		{"recent attempt", now.Add(-5 * time.Minute), now.Add(-5 * time.Minute), 10 * time.Minute, false},
		{"attempt beyond threshold", now.Add(-2 * time.Hour), now.Add(-2 * time.Hour), 10 * time.Minute, true},
		{"never attempted, within window", now.Add(-time.Minute), time.Time{}, 10 * time.Minute, false},
		{"never attempted, beyond window", now.Add(-30 * time.Minute), time.Time{}, 10 * time.Minute, true},
		{"attempt newer than first sight wins", now.Add(-2 * time.Hour), now.Add(-1 * time.Minute), 10 * time.Minute, false},
		{"first sight and attempt both zero never fires", time.Time{}, time.Time{}, 10 * time.Minute, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := silenceBreached(tt.addedAt, tt.lastAttempt, now, tt.threshold); got != tt.want {
				t.Fatalf("silenceBreached() = %v, want %v", got, tt.want)
			}
		})
	}
}

// The restart loop is the F1 regression: a stale capture worker gets
// removed and re-added every 15 minutes. In the worker-owned design each
// re-add reset the silence baseline, so a 31-minute window never completed
// and the fingerprint stopped recurring (or never fired). The monitor owns
// the baseline now; a restart cannot touch it, and the report recurs while
// silence continues.
func TestSilenceBaselineSurvivesRestart(t *testing.T) {
	m := newUploadSilenceMonitor()
	cam := config.Camera{ID: "cam1", Enabled: true, CaptureIntervalSeconds: 0}
	now0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	// First sight sets the baseline.
	if s := m.check([]config.Camera{cam}, now0); len(s) != 0 {
		t.Fatalf("fresh camera reported silent: %v", s)
	}
	// t+50m: the capture worker was restarted (the old design reset the
	// clock here, so a 15m window could never complete). The monitor
	// keeps the baseline, so the camera is reportable: 50m since first
	// sight, threshold max(900s floor, 3x60s) = 15m.
	if s := m.check([]config.Camera{cam}, now0.Add(50*time.Minute)); len(s) != 1 || s[0].ID != "cam1" {
		t.Fatalf("silent camera not reported after a worker restart: %v", s)
	}
	// Silence continues: the report recurs on the next check.
	if s := m.check([]config.Camera{cam}, now0.Add(55*time.Minute)); len(s) != 1 {
		t.Fatalf("no_attempts did not recur while silence continued: %v", s)
	}
	// A fresh attempt re-arms the detector.
	m.noteAttempt("cam1", now0.Add(55*time.Minute))
	if s := m.check([]config.Camera{cam}, now0.Add(65*time.Minute)); len(s) != 0 {
		t.Fatalf("camera with a recent attempt reported silent: %v", s)
	}
	// And silence past the threshold since the attempt reports again.
	if s := m.check([]config.Camera{cam}, now0.Add(80*time.Minute)); len(s) != 1 {
		t.Fatalf("no_attempts did not re-arm after the threshold elapsed: %v", s)
	}
}

// A config save is the operator's lever for clearing a resolved incident:
// it resets the silence baseline, and the clock restarts from the save.
func TestSilenceResetRestartsClock(t *testing.T) {
	m := newUploadSilenceMonitor()
	cam := config.Camera{ID: "cam1", Enabled: true, CaptureIntervalSeconds: 0}
	now0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	m.check([]config.Camera{cam}, now0)
	if s := m.check([]config.Camera{cam}, now0.Add(2*time.Hour)); len(s) != 1 {
		t.Fatalf("expected silence report before reset: %v", s)
	}

	m.reset("cam1")
	now1 := now0.Add(2 * time.Hour)
	if s := m.check([]config.Camera{cam}, now1); len(s) != 0 {
		t.Fatalf("camera reported silent in the same tick as its baseline reset: %v", s)
	}
	if s := m.check([]config.Camera{cam}, now1.Add(2*time.Hour)); len(s) != 1 {
		t.Fatalf("clock did not restart from the reset: %v", s)
	}
}

// A camera that leaves the enabled set (disabled or deleted) loses its
// baseline. Re-enabling later starts a fresh window instead of inheriting
// the old one.
func TestSilencePrunesAbsentCameras(t *testing.T) {
	m := newUploadSilenceMonitor()
	cam1 := config.Camera{ID: "cam1", Enabled: true, CaptureIntervalSeconds: 0}
	cam2 := config.Camera{ID: "cam2", Enabled: true, CaptureIntervalSeconds: 0}
	now0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	m.check([]config.Camera{cam1, cam2}, now0)

	cam2.Enabled = false
	if s := m.check([]config.Camera{cam1, cam2}, now0.Add(2*time.Hour)); len(s) != 1 || s[0].ID != "cam1" {
		t.Fatalf("disabled camera must not be reported, enabled one must: %v", s)
	}

	// cam2 comes back an hour later. If its baseline had survived, it would
	// already be 3h old and reportable; a fresh baseline makes it quiet.
	cam2.Enabled = true
	if s := m.check([]config.Camera{cam1, cam2}, now0.Add(3*time.Hour)); len(s) != 1 || s[0].ID != "cam1" {
		t.Fatalf("re-enabled camera inherited a stale baseline: %v", s)
	}
}

// An attempt can land before the monitor's first tick (the worker starts
// with cameras at boot). It must not be lost: the first sight then dates
// from the attempt, not from the tick.
func TestSilenceAttemptBeforeFirstSight(t *testing.T) {
	m := newUploadSilenceMonitor()
	cam := config.Camera{ID: "cam1", Enabled: true, CaptureIntervalSeconds: 0}
	t0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	m.noteAttempt("cam1", t0)
	if s := m.check([]config.Camera{cam}, t0.Add(10*time.Minute)); len(s) != 0 {
		t.Fatalf("camera with an attempt at first sight reported silent: %v", s)
	}
	if s := m.check([]config.Camera{cam}, t0.Add(2*time.Hour)); len(s) != 1 {
		t.Fatalf("silence since the first-sight attempt not reported: %v", s)
	}
}

// The per-camera window is the readyz formula: max(stale floor, 3x capture
// interval). A 620s camera gets a 31-minute window, not the 15m floor.
func TestSilenceThresholdFromCameraFormula(t *testing.T) {
	m := newUploadSilenceMonitor()
	cam := config.Camera{ID: "cam1", Enabled: true, CaptureIntervalSeconds: 620}
	now0 := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)

	m.check([]config.Camera{cam}, now0)
	want := 3 * 620 * time.Second // 1860s > 900s floor

	if s := m.check([]config.Camera{cam}, now0.Add(30*time.Minute)); len(s) != 0 {
		t.Fatalf("camera inside its 31m window reported silent: %v", s)
	}
	s := m.check([]config.Camera{cam}, now0.Add(31*time.Minute+1*time.Second))
	if len(s) != 1 || s[0].Threshold != want {
		t.Fatalf("expected silence at 31m+1s with threshold %v, got %v", want, s)
	}
}

// A zero check interval silently disables the detector, which is the exact
// failure class this exists to prevent. Pin the production value.
func TestSilenceCheckIntervalConfigured(t *testing.T) {
	if uploadSilenceCheckInterval <= 0 {
		t.Fatalf("uploadSilenceCheckInterval = %v, want > 0 (0 silently disables the detector)", uploadSilenceCheckInterval)
	}
}

// Ticker execution coverage, kept separate from the decision assertions:
// the loop must call the check at least once and must stop when told.
func TestSilenceMonitorLoopRunsAndStops(t *testing.T) {
	var calls atomic.Int32
	stop := make(chan struct{})
	go tickLoop(stop, 10*time.Millisecond, func() { calls.Add(1) })

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && calls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if calls.Load() == 0 {
		t.Fatal("tickLoop never called the check")
	}

	close(stop)
	time.Sleep(20 * time.Millisecond)
	after := calls.Load()
	time.Sleep(50 * time.Millisecond)
	if got := calls.Load(); got != after {
		t.Fatalf("tickLoop kept running after stop: %d -> %d", after, got)
	}
}
