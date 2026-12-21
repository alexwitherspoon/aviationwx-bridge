package main

import (
	"testing"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

func TestBuildStatus_includesSelfUpdateEnabled(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	t.Run("disabled by default", func(t *testing.T) {
		t.Setenv("AVIATIONWX_SELF_UPDATE", "")
		b := &Bridge{configService: svc}
		raw, ok := b.buildStatus().(map[string]interface{})
		if !ok {
			t.Fatal("buildStatus() did not return map")
		}
		enabled, ok := raw["self_update_enabled"].(bool)
		if !ok {
			t.Fatalf("self_update_enabled missing or wrong type: %#v", raw["self_update_enabled"])
		}
		if enabled {
			t.Fatal("self_update_enabled should be false when env unset")
		}
	})

	t.Run("enabled when env set", func(t *testing.T) {
		t.Setenv("AVIATIONWX_SELF_UPDATE", "true")
		b := &Bridge{configService: svc}
		raw := b.buildStatus().(map[string]interface{})
		if raw["self_update_enabled"] != true {
			t.Fatalf("self_update_enabled = %#v, want true", raw["self_update_enabled"])
		}
	})
}

func TestBuildStatus_reportsConsolePasswordDefault(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	b := &Bridge{configService: svc}

	// A fresh install seeds the hashed default, so the gate is armed.
	raw := b.buildStatus().(map[string]interface{})
	if raw["console_password_default"] != true {
		t.Fatalf("console_password_default = %#v on a fresh install, want true", raw["console_password_default"])
	}

	// After a real password change the gate clears.
	if err := svc.UpdateGlobal(func(g *config.GlobalSettings) error {
		// Replace the seeded default hash with a real password's hash, mirroring
		// the web PUT path (clear the hash, store the new value).
		g.WebConsole.PasswordHash = ""
		g.WebConsole.Password = "newsecret"
		return nil
	}); err != nil {
		t.Fatalf("UpdateGlobal: %v", err)
	}
	raw = b.buildStatus().(map[string]interface{})
	if raw["console_password_default"] != false {
		t.Fatalf("console_password_default = %#v after a password change, want false", raw["console_password_default"])
	}
}
