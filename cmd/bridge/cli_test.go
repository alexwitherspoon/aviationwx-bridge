package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

func TestRunSetWebPassword(t *testing.T) {
	tmpDir := t.TempDir()
	initial := `{"version":2,"timezone":"UTC","web_console":{"enabled":true}}`
	if err := os.WriteFile(filepath.Join(tmpDir, "global.json"), []byte(initial), 0644); err != nil {
		t.Fatalf("write global.json: %v", err)
	}
	t.Setenv("AVIATIONWX_CONFIG_DIR", tmpDir)

	if code := runSetWebPassword([]string{"newpass"}); code != 0 {
		t.Fatalf("runSetWebPassword exit = %d, want 0", code)
	}

	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if !svc.VerifyWebCredentials("admin", "newpass") {
		t.Fatal("new password should verify after set-web-password")
	}
	if svc.VerifyWebCredentials("admin", "wrong") {
		t.Fatal("wrong password should not verify")
	}
	if !svc.WebPasswordSet() {
		t.Fatal("a password should be set after set-web-password")
	}

	// No plaintext password on disk; only a hash.
	data, err := os.ReadFile(filepath.Join(tmpDir, "global.json"))
	if err != nil {
		t.Fatal(err)
	}
	var gs config.GlobalSettings
	if err := json.Unmarshal(data, &gs); err != nil {
		t.Fatal(err)
	}
	if gs.WebConsole == nil || gs.WebConsole.PasswordHash == "" {
		t.Fatal("a password hash should be stored")
	}
	if gs.WebConsole.Password != "" {
		t.Fatalf("plaintext password should not be stored, got %q", gs.WebConsole.Password)
	}
}

func TestRunSetWebPasswordUsage(t *testing.T) {
	if code := runSetWebPassword(nil); code != 2 {
		t.Fatalf("empty args exit = %d, want 2", code)
	}
	if code := runSetWebPassword([]string{""}); code != 2 {
		t.Fatalf("empty password exit = %d, want 2", code)
	}
}

func TestWriteFileAtomicSuccess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "global.json")
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "new" {
		t.Fatalf("content = %q, want new", data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".global-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestWriteFileAtomicFailure(t *testing.T) {
	// A missing parent makes the temp write fail before any destination is touched.
	if err := writeFileAtomic(filepath.Join(t.TempDir(), "missing", "global.json"), []byte("x")); err == nil {
		t.Fatal("expected an error writing into a missing directory")
	}
}

func TestRunSetWebPasswordRefusesCorruptConfig(t *testing.T) {
	tmpDir := t.TempDir()
	// A corrupt global.json must not be overwritten by the recovery CLI.
	corrupt := `{"version":2,"timezone":"America/New_York","web_console":` // truncated JSON
	path := filepath.Join(tmpDir, "global.json")
	if err := os.WriteFile(path, []byte(corrupt), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AVIATIONWX_CONFIG_DIR", tmpDir)

	if code := runSetWebPassword([]string{"newpass"}); code != 1 {
		t.Fatalf("corrupt config exit = %d, want 1", code)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != corrupt {
		t.Fatal("corrupt config must not be overwritten")
	}
}
