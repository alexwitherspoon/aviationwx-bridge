package main

// Target tests for issue #201 wiring: boot-time config load problems must
// reach /api/status (config_degraded) and the outbound health report (a
// "config" subsystem), so an operator or the core sees a clobber-risk boot
// instead of a silent one.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/bridgeapi"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

const degradedGlobal = `{"version":2,"timezone":"UTC","sntp":{"enabled":true}}`

// degradedService boots a config service whose camera tree contains a
// corrupt file, which records a boot problem.
func degradedService(t *testing.T) *config.Service {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "global.json"), []byte(degradedGlobal), 0600); err != nil {
		t.Fatal(err)
	}
	camDir := filepath.Join(dir, "cameras")
	if err := os.MkdirAll(camDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(camDir, "broken.json"), []byte(`{"id": "x", "name":`), 0644); err != nil {
		t.Fatal(err)
	}
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if len(svc.ConfigProblems()) == 0 {
		t.Fatal("fixture did not produce a config problem")
	}
	return svc
}

func TestBuildStatus_reportsConfigDegraded(t *testing.T) {
	b := &Bridge{configService: degradedService(t)}
	raw := b.buildStatus().(map[string]interface{})

	if raw["config_degraded"] != true {
		t.Fatalf("config_degraded = %#v on a degraded boot, want true", raw["config_degraded"])
	}
	problems, ok := raw["config_problems"].([]string)
	if !ok || len(problems) == 0 {
		t.Fatalf("config_problems missing or empty: %#v", raw["config_problems"])
	}
	if !strings.Contains(strings.Join(problems, "\n"), "broken.json") {
		t.Errorf("config_problems does not name the corrupt file: %v", problems)
	}
}

func TestBuildStatus_cleanBootNotDegraded(t *testing.T) {
	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	b := &Bridge{configService: svc}
	raw := b.buildStatus().(map[string]interface{})

	if raw["config_degraded"] != false {
		t.Fatalf("config_degraded = %#v on a clean boot, want false", raw["config_degraded"])
	}
	if _, ok := raw["config_problems"]; ok {
		t.Errorf("config_problems present on a clean boot: %#v", raw["config_problems"])
	}
}

func TestBuildAPIHealthRequest_reportsConfigSubsystem(t *testing.T) {
	req := (&Bridge{configService: degradedService(t)}).buildAPIHealthRequest()
	sub, ok := req.Subsystems["config"]
	if !ok {
		t.Fatalf("no config subsystem in health report: %v", req.Subsystems)
	}
	if sub.Status != bridgeapi.StatusDegraded {
		t.Errorf("config subsystem status = %q, want %q", sub.Status, bridgeapi.StatusDegraded)
	}
	problems, _ := sub.Detail["problems"].([]string)
	if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "broken.json") {
		t.Errorf("config subsystem detail does not carry the problems: %#v", sub.Detail)
	}
}

func TestBuildAPIHealthRequest_cleanBootHasNoConfigSubsystem(t *testing.T) {
	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	req := (&Bridge{configService: svc}).buildAPIHealthRequest()
	if _, ok := req.Subsystems["config"]; ok {
		t.Errorf("config subsystem present on a clean boot: %v", req.Subsystems)
	}
}
