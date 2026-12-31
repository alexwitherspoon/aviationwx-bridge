package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/scheduler"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/station"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/update"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/upload"
	"golang.org/x/crypto/bcrypt"
)

// TestTimezoneUpdate tests the PUT /api/time endpoint
func TestTimezoneUpdate(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("Failed to create config service: %v", err)
	}
	setTestPassword(t, svc)

	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})

	// Test PUT /api/time
	reqBody := map[string]string{"timezone": "America/Los_Angeles"}
	body, _ := json.Marshal(reqBody)
	req := httptest.NewRequest("PUT", "/api/time", bytes.NewBuffer(body))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")

	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected 200, got %d: %s", w.Code, w.Body.String())
	}

	// Verify timezone was updated in ConfigService
	global := svc.GetGlobal()
	if global.Timezone != "America/Los_Angeles" {
		t.Errorf("Expected timezone America/Los_Angeles, got %s", global.Timezone)
	}

	// Verify it persisted to disk
	svc2, _ := config.NewService(tmpDir)
	global2 := svc2.GetGlobal()
	if global2.Timezone != "America/Los_Angeles" {
		t.Error("Timezone did not persist to disk")
	}
}

// TestConfigPutTopLevelFields verifies PUT /api/config persists top-level global fields used by the settings UI.
func TestConfigPutTopLevelFields(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	setTestPassword(t, svc)

	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})

	base := svc.GetGlobal()
	body, err := json.Marshal(map[string]interface{}{
		"version":                 base.Version,
		"timezone":                base.Timezone,
		"update_channel":          "edge",
		"max_concurrent_uploads":  5,
		"max_concurrent_captures": 3,
		"timeout_connect_seconds": 45,
		"timeout_upload_seconds":  400,
		"web_console":             base.WebConsole,
		"global":                  base.Global,
		"queue":                   base.Queue,
		"sntp":                    base.SNTP,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req := httptest.NewRequest("PUT", "/api/config", bytes.NewBuffer(body))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	g := svc.GetGlobal()
	if g.UpdateChannel != "edge" {
		t.Errorf("update_channel: want edge, got %q", g.UpdateChannel)
	}
	if g.MaxConcurrentUploads != 5 {
		t.Errorf("max_concurrent_uploads: want 5, got %d", g.MaxConcurrentUploads)
	}
	if g.Global == nil || g.Global.MaxConcurrentUploads != 5 {
		t.Errorf("global.max_concurrent_uploads should mirror top-level, got %+v", g.Global)
	}
	if g.MaxConcurrentCaptures != 3 {
		t.Errorf("max_concurrent_captures: want 3, got %d", g.MaxConcurrentCaptures)
	}
	if g.Global == nil || g.Global.MaxConcurrentCaptures != 3 {
		t.Errorf("global.max_concurrent_captures should mirror top-level, got %+v", g.Global)
	}
	if g.TimeoutConnectSeconds != 45 {
		t.Errorf("timeout_connect_seconds: want 45, got %d", g.TimeoutConnectSeconds)
	}
	if g.TimeoutUploadSeconds != 400 {
		t.Errorf("timeout_upload_seconds: want 400, got %d", g.TimeoutUploadSeconds)
	}
}

func TestConfigPutRejectsOversizedBody(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	pass := server.configService.GetWebPassword()
	body := bytes.Repeat([]byte("a"), 1<<20+1)
	req := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewReader(body))
	req.SetBasicAuth("admin", pass)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d body=%s, want 413", w.Code, w.Body.String())
	}
}

func TestAuthRequiresConsoleUsername(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	pass := server.configService.GetWebPassword()
	user := server.configService.GetWebUsername()

	t.Run("wrong username rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.SetBasicAuth("root", pass)
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
	})

	t.Run("correct username and password accepted", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.SetBasicAuth(user, pass)
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s, want 200", w.Code, w.Body.String())
		}
	})

	t.Run("wrong password rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.SetBasicAuth(user, "wrong")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
	})
}

func TestAuthUsesConfiguredUsername(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if err := svc.UpdateGlobal(func(g *config.GlobalSettings) error {
		g.WebConsole = &config.WebConsole{Enabled: true, Username: "operator", Password: "test"}
		return nil
	}); err != nil {
		t.Fatalf("UpdateGlobal: %v", err)
	}
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus:     func() interface{} { return map[string]interface{}{"status": "ok"} },
	})

	t.Run("configured username accepted", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.SetBasicAuth("operator", "test")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s, want 200", w.Code, w.Body.String())
		}
	})

	t.Run("default admin rejected when custom username set", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.SetBasicAuth("admin", "test")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
	})
}

func TestAuthFailureThrottle(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{}) // password "test"
	user := server.configService.GetWebUsername()

	// Repeated wrong passwords from one IP exhaust its budget.
	for i := 0; i < authMaxFailures; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		req.RemoteAddr = "192.0.2.10:1234"
		req.SetBasicAuth(user, "wrong")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want 401", i+1, w.Code)
		}
	}

	// The next request from that IP is throttled, even with a correct password.
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.RemoteAddr = "192.0.2.10:1234"
	req.SetBasicAuth(user, "test")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("throttled status = %d, want 429", w.Code)
	}

	// A different IP is not throttled.
	req2 := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req2.RemoteAddr = "192.0.2.20:1234"
	req2.SetBasicAuth(user, "test")
	w2 := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("different ip status = %d, want 200", w2.Code)
	}
}

func TestAuthFailureThrottleStaticPath(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	user := server.configService.GetWebUsername()

	// Wrong-password requests to a non-exempt static path consume the same budget.
	for i := 0; i < authMaxFailures; i++ {
		req := httptest.NewRequest(http.MethodGet, "/logo.png", nil)
		req.RemoteAddr = "192.0.2.30:1234"
		req.SetBasicAuth(user, "wrong")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusSeeOther {
			t.Fatalf("attempt %d: status = %d, want 303", i+1, w.Code)
		}
	}
	// The next request from that IP is throttled, even with correct credentials.
	req := httptest.NewRequest(http.MethodGet, "/logo.png", nil)
	req.RemoteAddr = "192.0.2.30:1234"
	req.SetBasicAuth(user, "test")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("throttled static status = %d, want 429", w.Code)
	}
}

func TestAuthNoHeaderDoesNotConsumeBudget(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	user := server.configService.GetWebUsername()

	// A browser loading the login page sends no Authorization header; that must not
	// count against the failed-login budget.
	for i := 0; i < authMaxFailures+4; i++ {
		req := httptest.NewRequest(http.MethodGet, "/logo.png", nil)
		req.RemoteAddr = "192.0.2.40:1234"
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusSeeOther {
			t.Fatalf("no-auth request %d: status = %d, want 303", i+1, w.Code)
		}
	}
	// The same IP can still authenticate.
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.RemoteAddr = "192.0.2.40:1234"
	req.SetBasicAuth(user, "test")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
}

func TestConfigGetRedactsWebConsolePassword(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	pass := server.configService.GetWebPassword()
	user := server.configService.GetWebUsername()

	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.SetBasicAuth(user, pass)
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	wc, _ := body["web_console"].(map[string]interface{})
	if wc == nil {
		t.Fatal("no web_console in response")
	}
	if _, exists := wc["password"]; exists {
		t.Fatal("web_console.password must be redacted from GET /api/config")
	}
	if set, _ := wc["password_set"].(bool); !set {
		t.Fatalf("web_console.password_set = %v, want true", wc["password_set"])
	}
}

func TestConfigPutWebConsoleWithoutPasswordPreservesPassword(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	user := server.configService.GetWebUsername()
	pass := server.configService.GetWebPassword()

	// PUT web_console without a password, as a round-trip of the redacted GET snapshot would.
	body := `{"web_console":{"enabled":true}}`
	req := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewBufferString(body))
	req.SetBasicAuth(user, pass)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT status = %d body=%s", w.Code, w.Body.String())
	}

	// The stored password must be unchanged, not reset to the default.
	if got := server.configService.GetWebPassword(); got != pass {
		t.Fatalf("password after passwordless PUT = %q, want %q (must not reset to default)", got, pass)
	}
	// The username must be unchanged too.
	if got := server.configService.GetWebUsername(); got != user {
		t.Fatalf("username after usernameless PUT = %q, want %q", got, user)
	}
}

func TestConfigPutWebConsoleRejectsDefaultPassword(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	user := server.configService.GetWebUsername()
	pass := server.configService.GetWebPassword()

	for _, tc := range []struct{ name, body string }{
		{"exact default", `{"web_console":{"enabled":true,"password":"aviationwx"}}`},
		{"default with whitespace", `{"web_console":{"enabled":true,"password":" aviationwx "}}`},
		{"whitespace only", `{"web_console":{"enabled":true,"password":"   "}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewBufferString(tc.body))
			req.SetBasicAuth(user, pass)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			server.GetMux().ServeHTTP(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("PUT status = %d body=%s, want 400", w.Code, w.Body.String())
			}
		})
	}
}

func TestConfigPutWebConsoleRejectsOverlongPassword(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	user := server.configService.GetWebUsername()
	pass := server.configService.GetWebPassword()

	// bcrypt caps passwords at 72 bytes. The shared validator refuses the
	// overlong value with a 400 that names the limit, same as the dedicated
	// password endpoint.
	body := fmt.Sprintf(`{"web_console":{"enabled":true,"password":%q}}`, strings.Repeat("a", 73))
	req := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewBufferString(body))
	req.SetBasicAuth(user, pass)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PUT status = %d body=%s, want 400", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "72") {
		t.Errorf("400 body should name the limit: %s", w.Body.String())
	}
}

func TestConfigPutWebConsolePreservesPasswordBytes(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	user := server.configService.GetWebUsername()
	pass := server.configService.GetWebPassword()

	// A password with surrounding whitespace must round-trip: it is stored with the
	// exact entered bytes so the operator can sign in with the same value, matching
	// the untrimmed login form.
	want := "  pass word  "
	body := `{"web_console":{"enabled":true,"password":"  pass word  "}}`
	req := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewBufferString(body))
	req.SetBasicAuth(user, pass)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT status = %d body=%s, want 200", w.Code, w.Body.String())
	}
	if !server.configService.VerifyWebCredentials(user, want) {
		t.Fatal("sign-in with the exact entered password should succeed")
	}
	if server.configService.VerifyWebCredentials(user, strings.TrimSpace(want)) {
		t.Fatal("the trimmed value must not authenticate; the raw bytes are the password")
	}
}

func TestConfigPutWebConsoleRejectsColonInUsername(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	user := server.configService.GetWebUsername()
	pass := server.configService.GetWebPassword()

	// A colon in the username breaks Basic Auth, so it must be rejected on save.
	body := `{"web_console":{"enabled":true,"username":"a:b"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewBufferString(body))
	req.SetBasicAuth(user, pass)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("PUT status = %d body=%s, want 400", w.Code, w.Body.String())
	}
}

func TestConfigGetRedactsWebConsolePasswordHash(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	user := server.configService.GetWebUsername()

	hash, err := bcrypt.GenerateFromPassword([]byte("newsecret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	server.configService.UpdateGlobal(func(g *config.GlobalSettings) error {
		g.WebConsole.PasswordHash = string(hash)
		g.WebConsole.Password = ""
		return nil
	})

	// Authenticate with the hashed password.
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.SetBasicAuth(user, "newsecret")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var body map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	wc, _ := body["web_console"].(map[string]interface{})
	if wc == nil {
		t.Fatal("no web_console in response")
	}
	if _, exists := wc["password_hash"]; exists {
		t.Fatal("web_console.password_hash must be redacted from GET /api/config")
	}
	if set, _ := wc["password_set"].(bool); !set {
		t.Fatal("web_console.password_set should be true when a hash is set")
	}
}

func TestConfigPutWebConsoleIgnoresClientHash(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	user := server.configService.GetWebUsername()
	pass := server.configService.GetWebPassword()

	// A client-supplied hash must not be written verbatim; the server owns password_hash.
	body := `{"web_console":{"enabled":true,"password_hash":"garbage"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewBufferString(body))
	req.SetBasicAuth(user, pass)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT status = %d body=%s", w.Code, w.Body.String())
	}

	g := server.configService.GetGlobal()
	if g.WebConsole == nil || g.WebConsole.PasswordHash == "garbage" {
		t.Fatalf("client-supplied password_hash must be ignored, got %+v", g.WebConsole)
	}
	// The existing password must keep verifying after the hash-only PUT.
	if !server.configService.VerifyWebCredentials("admin", "test") {
		t.Fatal("original password should still verify after a hash-only PUT")
	}
}

// TestConfigPutPartialUploadSettingsPreservesTimezoneAndWebConsole verifies the settings UI pattern:
// PUT only top-level upload/limit fields without resending nested objects or timezone.
func TestConfigPutPartialUploadSettingsPreservesTimezoneAndWebConsole(t *testing.T) {
	tmpDir := t.TempDir()
	globalPath := filepath.Join(tmpDir, "global.json")
	payload := `{"version":2,"timezone":"America/Los_Angeles","update_channel":"latest","max_concurrent_uploads":2,"web_console":{"enabled":true,"port":3333,"password":"keepme"}}`
	if err := os.WriteFile(globalPath, []byte(payload), 0644); err != nil {
		t.Fatalf("write global.json: %v", err)
	}
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	body := `{"update_channel":"edge","max_concurrent_uploads":4,"max_concurrent_captures":2,"timeout_connect_seconds":90,"timeout_upload_seconds":120}`
	req := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewBufferString(body))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
	}
	g := svc.GetGlobal()
	if g.Timezone != "America/Los_Angeles" {
		t.Errorf("timezone: want preserved America/Los_Angeles, got %q", g.Timezone)
	}
	if g.WebConsole == nil || g.WebConsole.Port != 3333 || g.WebConsole.Password != "keepme" {
		t.Errorf("web_console: want port=3333 password preserved, got %+v", g.WebConsole)
	}
	if g.UpdateChannel != "edge" {
		t.Errorf("update_channel: want edge, got %q", g.UpdateChannel)
	}
	if g.MaxConcurrentUploads != 4 {
		t.Errorf("max_concurrent_uploads: want 4, got %d", g.MaxConcurrentUploads)
	}
	if g.MaxConcurrentCaptures != 2 {
		t.Errorf("max_concurrent_captures: want 2, got %d", g.MaxConcurrentCaptures)
	}
	if g.TimeoutConnectSeconds != 90 || g.TimeoutUploadSeconds != 120 {
		t.Errorf("timeouts: want 90/120, got %d/%d", g.TimeoutConnectSeconds, g.TimeoutUploadSeconds)
	}
}

// TestTimePutThenPartialConfigPutPreservesTimezone simulates: save timezone via PUT /api/time, then
// save upload settings with a partial PUT /api/config body that omits timezone (avoids stale UTC).
func TestTimePutThenPartialConfigPutPreservesTimezone(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	setTestPassword(t, svc)
	if svc.GetGlobal().Timezone != "UTC" {
		t.Fatalf("precondition: default timezone UTC, got %q", svc.GetGlobal().Timezone)
	}
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	auth := func(req *http.Request) {
		req.SetBasicAuth("admin", svc.GetWebPassword())
		req.Header.Set("Content-Type", "application/json")
	}

	reqTime := httptest.NewRequest(http.MethodPut, "/api/time", bytes.NewBufferString(`{"timezone":"America/Los_Angeles"}`))
	auth(reqTime)
	wTime := httptest.NewRecorder()
	server.GetMux().ServeHTTP(wTime, reqTime)
	if wTime.Code != http.StatusOK {
		t.Fatalf("PUT /api/time: %d %s", wTime.Code, wTime.Body.String())
	}
	if svc.GetGlobal().Timezone != "America/Los_Angeles" {
		t.Fatalf("after PUT /api/time: want America/Los_Angeles, got %q", svc.GetGlobal().Timezone)
	}

	bodyCfg := `{"update_channel":"edge","max_concurrent_uploads":3,"max_concurrent_captures":1,"timeout_connect_seconds":60,"timeout_upload_seconds":300}`
	reqCfg := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewBufferString(bodyCfg))
	auth(reqCfg)
	wCfg := httptest.NewRecorder()
	server.GetMux().ServeHTTP(wCfg, reqCfg)
	if wCfg.Code != http.StatusOK {
		t.Fatalf("PUT /api/config: %d %s", wCfg.Code, wCfg.Body.String())
	}

	g := svc.GetGlobal()
	if g.Timezone != "America/Los_Angeles" {
		t.Errorf("timezone: want preserved America/Los_Angeles, got %q", g.Timezone)
	}
	if g.UpdateChannel != "edge" || g.MaxConcurrentUploads != 3 {
		t.Errorf("upload settings: want edge/3, got %q/%d", g.UpdateChannel, g.MaxConcurrentUploads)
	}
}

// TestConfigPutWebConsoleOnlyPreservesOtherFields matches saveWebSettings: body contains only web_console
// (merged with prior port); other top-level fields must not be cleared.
func TestConfigPutWebConsoleOnlyPreservesOtherFields(t *testing.T) {
	tmpDir := t.TempDir()
	globalPath := filepath.Join(tmpDir, "global.json")
	payload := `{"version":2,"timezone":"America/Chicago","update_channel":"latest","max_concurrent_uploads":2,"web_console":{"enabled":true,"port":3333,"password":"oldsecret"}}`
	if err := os.WriteFile(globalPath, []byte(payload), 0644); err != nil {
		t.Fatalf("write global.json: %v", err)
	}
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	// Same shape as app.js: merge existing web_console and set password
	put := `{"web_console":{"enabled":true,"port":3333,"password":"newsecret"}}`
	req := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewBufferString(put))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
	}
	g := svc.GetGlobal()
	if g.Timezone != "America/Chicago" {
		t.Errorf("timezone: want preserved America/Chicago, got %q", g.Timezone)
	}
	if g.UpdateChannel != "latest" {
		t.Errorf("update_channel: want latest, got %q", g.UpdateChannel)
	}
	if g.MaxConcurrentUploads != 2 {
		t.Errorf("max_concurrent_uploads: want 2, got %d", g.MaxConcurrentUploads)
	}
	if g.WebConsole == nil || g.WebConsole.Port != 3333 {
		t.Errorf("web_console: want port 3333, got %+v", g.WebConsole)
	}
	if g.WebConsole.PasswordHash == "" {
		t.Errorf("web_console: want a stored password hash, got %+v", g.WebConsole)
	}
	if !svc.VerifyWebCredentials("admin", "newsecret") {
		t.Errorf("web_console: new password should verify, got %+v", g.WebConsole)
	}
}

func TestConfigGetPreservesUserMaxConcurrentCaptures(t *testing.T) {
	tmpDir := t.TempDir()
	globalPath := filepath.Join(tmpDir, "global.json")
	if err := os.WriteFile(globalPath, []byte(`{"version":2,"timezone":"UTC","max_concurrent_captures":7}`), 0644); err != nil {
		t.Fatalf("write global.json: %v", err)
	}
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.SetBasicAuth("admin", svc.GetWebPassword())
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/config: want 200, got %d: %s", w.Code, w.Body.String())
	}
	var got config.GlobalSettings
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if got.MaxConcurrentCaptures != 7 {
		t.Errorf("max_concurrent_captures: want 7 (stored), got %d", got.MaxConcurrentCaptures)
	}
}

func TestConfigGetFillsProfiledWhenMaxConcurrentCapturesUnset(t *testing.T) {
	tmpDir := t.TempDir()
	globalPath := filepath.Join(tmpDir, "global.json")
	if err := os.WriteFile(globalPath, []byte(`{"version":2,"timezone":"UTC"}`), 0644); err != nil {
		t.Fatalf("write global.json: %v", err)
	}
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	pre := svc.GetGlobal()
	want := config.EffectiveMaxConcurrentCaptures(pre)
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.SetBasicAuth("admin", svc.GetWebPassword())
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/config: want 200, got %d: %s", w.Code, w.Body.String())
	}
	var got config.GlobalSettings
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if got.MaxConcurrentCaptures != want {
		t.Errorf("max_concurrent_captures: want %d (effective when unset), got %d", want, got.MaxConcurrentCaptures)
	}
}

func TestConfigGetFillsTopLevelWhenOnlyNestedMaxConcurrentCapturesSet(t *testing.T) {
	tmpDir := t.TempDir()
	globalPath := filepath.Join(tmpDir, "global.json")
	// Only nested global.global.max_concurrent_captures — UI reads top-level field from GET.
	body := `{"version":2,"timezone":"UTC","global":{"max_concurrent_captures":4}}`
	if err := os.WriteFile(globalPath, []byte(body), 0644); err != nil {
		t.Fatalf("write global.json: %v", err)
	}
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	pre := svc.GetGlobal()
	if pre.MaxConcurrentCaptures != 0 {
		t.Fatalf("pre: want top-level 0 on disk, got %d", pre.MaxConcurrentCaptures)
	}
	want := config.EffectiveMaxConcurrentCaptures(pre)
	if want != 4 {
		t.Fatalf("EffectiveMaxConcurrentCaptures: want 4 from nested, got %d", want)
	}
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.SetBasicAuth("admin", svc.GetWebPassword())
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/config: want 200, got %d: %s", w.Code, w.Body.String())
	}
	var got config.GlobalSettings
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode JSON: %v", err)
	}
	if got.MaxConcurrentCaptures != 4 {
		t.Errorf("max_concurrent_captures: want 4 (effective from nested), got %d", got.MaxConcurrentCaptures)
	}
}

func TestConfigGetIncludesMaxConcurrentCapturesAuto(t *testing.T) {
	tmpDir := t.TempDir()
	globalPath := filepath.Join(tmpDir, "global.json")
	if err := os.WriteFile(globalPath, []byte(`{"version":2,"timezone":"UTC"}`), 0644); err != nil {
		t.Fatalf("write global.json: %v", err)
	}
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.SetBasicAuth("admin", svc.GetWebPassword())
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", w.Code, w.Body.String())
	}
	var m map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if auto, ok := m["max_concurrent_captures_auto"].(bool); !ok || !auto {
		t.Fatalf("max_concurrent_captures_auto: want true, got %v", m["max_concurrent_captures_auto"])
	}
}

func TestConfigGetMaxConcurrentCapturesAutoFalseWhenExplicit(t *testing.T) {
	tmpDir := t.TempDir()
	globalPath := filepath.Join(tmpDir, "global.json")
	if err := os.WriteFile(globalPath, []byte(`{"version":2,"timezone":"UTC","max_concurrent_captures":3}`), 0644); err != nil {
		t.Fatalf("write global.json: %v", err)
	}
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.SetBasicAuth("admin", svc.GetWebPassword())
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET: %d %s", w.Code, w.Body.String())
	}
	var m map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if auto, ok := m["max_concurrent_captures_auto"].(bool); !ok || auto {
		t.Fatalf("max_concurrent_captures_auto: want false, got %v", m["max_concurrent_captures_auto"])
	}
}

func TestConfigPutMaxConcurrentCapturesZeroClearsExplicit(t *testing.T) {
	tmpDir := t.TempDir()
	globalPath := filepath.Join(tmpDir, "global.json")
	if err := os.WriteFile(globalPath, []byte(`{"version":2,"timezone":"UTC","max_concurrent_captures":5}`), 0644); err != nil {
		t.Fatalf("write global.json: %v", err)
	}
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	setTestPassword(t, svc)
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	base := svc.GetGlobal()
	body, err := json.Marshal(map[string]interface{}{
		"version":                 base.Version,
		"timezone":                base.Timezone,
		"update_channel":          base.UpdateChannel,
		"max_concurrent_uploads":  base.MaxConcurrentUploads,
		"max_concurrent_captures": 0,
		"timeout_connect_seconds": base.TimeoutConnectSeconds,
		"timeout_upload_seconds":  base.TimeoutUploadSeconds,
		"web_console":             base.WebConsole,
		"global":                  base.Global,
		"queue":                   base.Queue,
		"sntp":                    base.SNTP,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	req := httptest.NewRequest(http.MethodPut, "/api/config", bytes.NewBuffer(body))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
	}
	g := svc.GetGlobal()
	if g.MaxConcurrentCaptures != 0 {
		t.Errorf("top-level max_concurrent_captures: want 0 (unset), got %d", g.MaxConcurrentCaptures)
	}
	if g.Global != nil && g.Global.MaxConcurrentCaptures != 0 {
		t.Errorf("nested max_concurrent_captures: want 0, got %d", g.Global.MaxConcurrentCaptures)
	}
}

func TestAddCamera_NormalizesCameraType(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	setTestPassword(t, svc)
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	body := `{"name":"Type Case","type":"  HTTP  ","enabled":true,"snapshot_url":"http://example.com/s.jpg","capture_interval_seconds":60,"upload":{"host":"upload.example.com","port":2222,"username":"u1","password":"p1"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/cameras", bytes.NewBufferString(body))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	cam, err := svc.GetCamera("type-case")
	if err != nil {
		t.Fatalf("GetCamera: %v", err)
	}
	if cam.Type != "http" {
		t.Errorf("type: want http, got %q", cam.Type)
	}
}

func TestAddCamera_RejectInvalidCameraType(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	setTestPassword(t, svc)
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	body := `{"name":"Bad Type","type":"ftp","enabled":true,"snapshot_url":"http://example.com/s.jpg","capture_interval_seconds":60,"upload":{"host":"upload.example.com","port":2222,"username":"u1","password":"p1"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/cameras", bytes.NewBufferString(body))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d: %s", w.Code, w.Body.String())
	}
}

func TestUpdateCamera_NormalizesCameraType(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	setTestPassword(t, svc)
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	postJSON := `{"name":"HTTP Cam","type":"http","enabled":true,"snapshot_url":"http://x/s.jpg","capture_interval_seconds":60,"upload":{"host":"upload.example.com","port":2222,"username":"u","password":"p"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/cameras", bytes.NewBufferString(postJSON))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	putJSON := `{"name":"HTTP Cam","type":"  RTSP  ","enabled":true,"snapshot_url":"rtsp://x/stream","capture_interval_seconds":60,"upload":{"host":"upload.example.com","port":2222,"username":"u","password":"p"},"rtsp":{"url":"rtsp://x/stream"}}`
	req2 := httptest.NewRequest(http.MethodPut, "/api/cameras/http-cam", bytes.NewBufferString(putJSON))
	req2.SetBasicAuth("admin", svc.GetWebPassword())
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w2.Code, w2.Body.String())
	}
	cam, err := svc.GetCamera("http-cam")
	if err != nil {
		t.Fatalf("GetCamera: %v", err)
	}
	if cam.Type != "rtsp" {
		t.Errorf("type: want rtsp, got %q", cam.Type)
	}
}

func TestHealthz(t *testing.T) {
	t.Run("hostRecoveryExhaustedReturns503", func(t *testing.T) {
		s := NewServer(ServerConfig{
			ConfigService: testServerConfigService(t),
			GetStatus: func() interface{} {
				return map[string]interface{}{
					"host_recovery": map[string]interface{}{
						"exhausted":    true,
						"reason":       "capture readiness stuck",
						"restarts_24h": float64(6),
						"max_per_24h":  float64(6),
					},
				}
			},
			GetReadiness: func() (bool, string) {
				return true, ""
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		w := httptest.NewRecorder()
		s.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d body=%s", w.Code, w.Body.String())
		}
	})

	t.Run("orchestratorRunningHealthy", func(t *testing.T) {
		s := NewServer(ServerConfig{
			ConfigService: testServerConfigService(t),
			GetStatus: func() interface{} {
				return map[string]interface{}{
					"cameras": 1,
					"orchestrator": scheduler.OrchestratorStatus{
						Running:     true,
						CameraCount: 1,
					},
				}
			},
			GetReadiness: func() (bool, string) {
				return true, ""
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		w := httptest.NewRecorder()
		s.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
		}
		var body map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["status"] != "healthy" {
			t.Fatalf("status=%v details=%v", body["status"], body["details"])
		}
		if running, _ := body["orchestrator_running"].(bool); !running {
			t.Fatalf("orchestrator_running=%v", body["orchestrator_running"])
		}
	})

	t.Run("getStatusNilDegraded", func(t *testing.T) {
		s := NewServer(ServerConfig{
			ConfigService: testServerConfigService(t),
			GetStatus: func() interface{} {
				return nil
			},
			GetReadiness: func() (bool, string) {
				return true, ""
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		w := httptest.NewRecorder()
		s.GetMux().ServeHTTP(w, req)
		var body map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["status"] != "degraded" {
			t.Fatalf("status=%v, want degraded", body["status"])
		}
		details, _ := body["details"].(string)
		if details == "" || !strings.Contains(details, "unavailable") {
			t.Fatalf("details=%q, want status unavailable", details)
		}
	})

	t.Run("getStatusTimeoutDegraded", func(t *testing.T) {
		prev := healthStatusCollectTimeout
		healthStatusCollectTimeout = 50 * time.Millisecond
		t.Cleanup(func() { healthStatusCollectTimeout = prev })

		s := NewServer(ServerConfig{
			ConfigService: testServerConfigService(t),
			GetStatus: func() interface{} {
				time.Sleep(200 * time.Millisecond)
				return map[string]interface{}{"status": "ok"}
			},
			GetReadiness: func() (bool, string) {
				return true, ""
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		w := httptest.NewRecorder()
		s.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d body=%s", w.Code, w.Body.String())
		}
		var body map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["status"] != "degraded" {
			t.Fatalf("status=%v, want degraded", body["status"])
		}
		if details, _ := body["details"].(string); details == "" || !strings.Contains(details, "timed out") {
			t.Fatalf("details=%q, want timeout mention", details)
		}
	})

	t.Run("notReadyReturns503", func(t *testing.T) {
		s := NewServer(ServerConfig{
			ConfigService: testServerConfigService(t),
			GetStatus: func() interface{} {
				return map[string]interface{}{"status": "ok"}
			},
			GetReadiness: func() (bool, string) {
				return false, "orchestrator not running"
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
		w := httptest.NewRecorder()
		s.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d", w.Code)
		}
	})
}

func TestHandleStatusTimeoutReturns503(t *testing.T) {
	prev := statusAPICollectTimeout
	statusAPICollectTimeout = 50 * time.Millisecond
	t.Cleanup(func() { statusAPICollectTimeout = prev })

	svc := testServerConfigService(t)
	s := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			time.Sleep(200 * time.Millisecond)
			return map[string]interface{}{"status": "ok"}
		},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.SetBasicAuth("admin", svc.GetWebPassword())
	w := httptest.NewRecorder()
	s.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestHandleStatusNilReturns503(t *testing.T) {
	svc := testServerConfigService(t)
	s := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return nil
		},
	})
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.SetBasicAuth("admin", svc.GetWebPassword())
	w := httptest.NewRecorder()
	s.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestReadyz(t *testing.T) {
	t.Run("notConfiguredReturns200", func(t *testing.T) {
		s := NewServer(ServerConfig{
			ConfigService: testServerConfigService(t),
			GetStatus: func() interface{} {
				return map[string]interface{}{"status": "ok"}
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
		w := httptest.NewRecorder()
		s.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
	})

	t.Run("callbackNotReadyReturns503", func(t *testing.T) {
		s := NewServer(ServerConfig{
			ConfigService: testServerConfigService(t),
			GetStatus: func() interface{} {
				return map[string]interface{}{"status": "ok"}
			},
			GetReadiness: func() (bool, string) {
				return false, "test reason"
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
		w := httptest.NewRecorder()
		s.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d", w.Code)
		}
	})

	t.Run("callbackReadyReturns200", func(t *testing.T) {
		s := NewServer(ServerConfig{
			ConfigService: testServerConfigService(t),
			GetStatus: func() interface{} {
				return map[string]interface{}{"status": "ok"}
			},
			GetReadiness: func() (bool, string) {
				return true, ""
			},
		})
		req := httptest.NewRequest(http.MethodGet, "/readyz", nil)
		w := httptest.NewRecorder()
		s.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", w.Code)
		}
	})
}

func testServerConfigService(t *testing.T) *config.Service {
	t.Helper()
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc
}

func TestAddCamera_DuplicateUploadCredentialsHTTP409(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	setTestPassword(t, svc)
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	camJSON := func(displayName string) string {
		return fmt.Sprintf(`{
			"name": %q,
			"type": "http",
			"enabled": true,
			"snapshot_url": "http://example.com/s.jpg",
			"capture_interval_seconds": 60,
			"upload": {
				"host": "upload.example.com",
				"port": 2222,
				"username": "shared-sftp-user",
				"password": "p"
			}
		}`, displayName)
	}
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/cameras", bytes.NewBufferString(body))
		req.SetBasicAuth("admin", svc.GetWebPassword())
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		return w
	}
	if w := post(camJSON("Camera One")); w.Code != http.StatusCreated {
		t.Fatalf("first POST: %d %s", w.Code, w.Body.String())
	}
	if w := post(camJSON("Camera Two")); w.Code != http.StatusConflict {
		t.Fatalf("duplicate upload: want 409, got %d: %s", w.Code, w.Body.String())
	}
}

func TestAddCamera_POST_RequiresUploadUsernameAndPassword(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	setTestPassword(t, svc)
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	post := func(body string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/cameras", bytes.NewBufferString(body))
		req.SetBasicAuth("admin", svc.GetWebPassword())
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		return w.Code
	}
	noUser := `{"name":"Cam","type":"http","enabled":true,"snapshot_url":"http://example.com/s.jpg","capture_interval_seconds":60,"upload":{"host":"upload.example.com","port":2222,"username":"","password":"secret"}}`
	if code := post(noUser); code != http.StatusBadRequest {
		t.Fatalf("empty username: want 400, got %d", code)
	}
	noPass := `{"name":"Cam","type":"http","enabled":true,"snapshot_url":"http://example.com/s.jpg","capture_interval_seconds":60,"upload":{"host":"upload.example.com","port":2222,"username":"u1","password":""}}`
	if code := post(noPass); code != http.StatusBadRequest {
		t.Fatalf("empty password: want 400, got %d", code)
	}
}

func TestAddCamera_NormalizesUploadFields(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	setTestPassword(t, svc)
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	body := `{"name":"Trim Upload","type":"http","enabled":true,"snapshot_url":"http://example.com/s.jpg","capture_interval_seconds":60,"upload":{"host":"  Upload.EXAMPLE.com  ","port":2222,"username":"  user1  ","password":"  secret  "}}`
	req := httptest.NewRequest(http.MethodPost, "/api/cameras", bytes.NewBufferString(body))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	cam, err := svc.GetCamera("trim-upload")
	if err != nil {
		t.Fatalf("GetCamera: %v", err)
	}
	if cam.Upload.Host != "upload.example.com" {
		t.Errorf("upload.host: got %q", cam.Upload.Host)
	}
	if cam.Upload.Username != "user1" {
		t.Errorf("upload.username: got %q", cam.Upload.Username)
	}
	if cam.Upload.Password != "secret" {
		t.Errorf("upload.password: got %q", cam.Upload.Password)
	}
}

func TestAddCamera_ONVIF_RejectInvalidEndpoint(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	setTestPassword(t, svc)
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	body := `{"name":"Bad Onvif","type":"onvif","enabled":true,"capture_interval_seconds":60,"onvif":{"endpoint":"   ","username":"u","password":"p"},"upload":{"host":"upload.example.com","port":2222,"username":"u1","password":"p1"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/cameras", bytes.NewBufferString(body))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("POST onvif whitespace endpoint: want 400, got %d: %s", w.Code, w.Body.String())
	}
}

func TestUpdateCamera_PUT_Upload_RequiresUsername(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	setTestPassword(t, svc)
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	postJSON := `{"name":"HTTP Cam","type":"http","enabled":true,"snapshot_url":"http://x/s.jpg","capture_interval_seconds":60,"upload":{"host":"upload.example.com","port":2222,"username":"u","password":"p"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/cameras", bytes.NewBufferString(postJSON))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	putJSON := `{"name":"HTTP Cam","type":"http","enabled":true,"snapshot_url":"http://x/s.jpg","capture_interval_seconds":60,"upload":{"host":"upload.example.com","port":2222,"username":"   ","password":"p"}}`
	req2 := httptest.NewRequest(http.MethodPut, "/api/cameras/http-cam", bytes.NewBufferString(putJSON))
	req2.SetBasicAuth("admin", svc.GetWebPassword())
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w2, req2)
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("PUT blank upload username: want 400, got %d: %s", w2.Code, w2.Body.String())
	}
}

func TestUpdateCamera_ONVIF_RejectEmptyEndpointWhenNoExistingEndpoint(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	setTestPassword(t, svc)
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	postJSON := `{"name":"HTTP Cam","type":"http","enabled":true,"snapshot_url":"http://x/s.jpg","capture_interval_seconds":60,"upload":{"host":"upload.example.com","port":2222,"username":"u","password":"p"}}`
	req := httptest.NewRequest(http.MethodPost, "/api/cameras", bytes.NewBufferString(postJSON))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	putJSON := `{"name":"HTTP Cam","type":"http","enabled":true,"snapshot_url":"http://x/s.jpg","capture_interval_seconds":60,"upload":{"host":"upload.example.com","port":2222,"username":"u","password":"p"},"onvif":{"endpoint":"   ","username":"a","password":"b"}}`
	req2 := httptest.NewRequest(http.MethodPut, "/api/cameras/http-cam", bytes.NewBufferString(putJSON))
	req2.SetBasicAuth("admin", svc.GetWebPassword())
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w2, req2)
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("PUT empty ONVIF endpoint: want 400, got %d: %s", w2.Code, w2.Body.String())
	}
}

// TestAddCamera_ONVIF_NormalizesDuplicateEndpoint verifies POST /api/cameras persists a
// single-scheme ONVIF endpoint when the client sends duplicated http:// prefixes.
func TestAddCamera_ONVIF_NormalizesDuplicateEndpoint(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	setTestPassword(t, svc)
	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})
	camJSON := `{
		"name": "Onvif Dup Endpoint",
		"type": "onvif",
		"enabled": true,
		"capture_interval_seconds": 60,
		"onvif": {
			"endpoint": "http://http://192.168.1.50/onvif/device_service",
			"username": "admin",
			"password": "secret"
		},
		"upload": {
			"host": "upload.example.com",
			"port": 2222,
			"username": "onvif-dup-user",
			"password": "pass"
		}
	}`
	req := httptest.NewRequest(http.MethodPost, "/api/cameras", bytes.NewBufferString(camJSON))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST: %d %s", w.Code, w.Body.String())
	}
	cam, err := svc.GetCamera("onvif-dup-endpoint")
	if err != nil {
		t.Fatalf("GetCamera: %v", err)
	}
	if cam.ONVIF == nil {
		t.Fatal("expected ONVIF config")
	}
	want := "http://192.168.1.50/onvif/device_service"
	if cam.ONVIF.Endpoint != want {
		t.Errorf("onvif.endpoint = %q, want %q", cam.ONVIF.Endpoint, want)
	}

	updateJSON := `{
		"id": "onvif-dup-endpoint",
		"name": "Onvif Dup Endpoint",
		"type": "onvif",
		"enabled": true,
		"capture_interval_seconds": 60,
		"onvif": {
			"endpoint": "https://https://10.0.0.2/other/onvif",
			"username": "admin",
			"password": "secret"
		},
		"upload": {
			"host": "upload.example.com",
			"port": 2222,
			"username": "onvif-dup-user",
			"password": ""
		}
	}`
	req2 := httptest.NewRequest(http.MethodPut, "/api/cameras/onvif-dup-endpoint", bytes.NewBufferString(updateJSON))
	req2.SetBasicAuth("admin", svc.GetWebPassword())
	req2.Header.Set("Content-Type", "application/json")
	w2 := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", w2.Code, w2.Body.String())
	}
	cam2, err := svc.GetCamera("onvif-dup-endpoint")
	if err != nil {
		t.Fatalf("GetCamera after PUT: %v", err)
	}
	wantHTTPS := "https://10.0.0.2/other/onvif"
	if cam2.ONVIF.Endpoint != wantHTTPS {
		t.Errorf("after PUT onvif.endpoint = %q, want %q", cam2.ONVIF.Endpoint, wantHTTPS)
	}
}

// TestCameraAddUpdateDelete tests full camera lifecycle
func TestCameraAddUpdateDelete(t *testing.T) {
	tmpDir := t.TempDir()
	svc, _ := config.NewService(tmpDir)
	setTestPassword(t, svc)

	workerStatus := make(map[string]map[string]interface{})

	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
		GetWorkerStatus: func(cameraID string) map[string]interface{} {
			if status, ok := workerStatus[cameraID]; ok {
				return status
			}
			return map[string]interface{}{
				"worker_running": false,
				"worker_error":   "Not started",
			}
		},
	})

	makeRequest := func(method, path string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBuffer(body))
		req.SetBasicAuth("admin", svc.GetWebPassword())
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		return w
	}

	// Add camera
	t.Run("AddCamera", func(t *testing.T) {
		camJSON := `{
			"name": "Test Camera",
			"type": "http",
			"enabled": true,
			"snapshot_url": "http://example.com/snap.jpg",
			"capture_interval_seconds": 60,
			"upload": {
				"host": "upload.example.com",
				"port": 2222,
				"username": "user",
				"password": "pass"
			}
		}`

		w := makeRequest("POST", "/api/cameras", []byte(camJSON))
		if w.Code != http.StatusCreated {
			t.Fatalf("Expected 201, got %d: %s", w.Code, w.Body.String())
		}

		var created map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
			t.Fatalf("decode POST response: %v", err)
		}
		if id, _ := created["id"].(string); id != "test-camera" {
			t.Fatalf("response id: want test-camera, got %v", created["id"])
		}

		// Verify persisted (id derived from display name)
		cam, err := svc.GetCamera("test-camera")
		if err != nil {
			t.Fatalf("Camera not found: %v", err)
		}
		if cam.Name != "Test Camera" {
			t.Errorf("Expected name 'Test Camera', got %s", cam.Name)
		}
	})

	// Update camera (preserve password)
	t.Run("UpdateCamera_PreservePassword", func(t *testing.T) {
		updateJSON := `{
			"id": "test-camera",
			"name": "Updated Camera",
			"type": "http",
			"enabled": true,
			"snapshot_url": "http://example.com/snap2.jpg",
			"capture_interval_seconds": 120,
			"upload": {
				"host": "upload.example.com",
				"port": 2222,
				"username": "user",
				"password": ""
			}
		}`

		w := makeRequest("PUT", "/api/cameras/test-camera", []byte(updateJSON))
		if w.Code != http.StatusOK {
			t.Fatalf("Expected 200, got %d: %s", w.Code, w.Body.String())
		}

		// Verify password was preserved
		cam, _ := svc.GetCamera("test-camera")
		if cam.Upload.Password != "pass" {
			t.Errorf("Expected password to be preserved, got %s", cam.Upload.Password)
		}
		if cam.Name != "Updated Camera" {
			t.Errorf("Expected name 'Updated Camera', got %s", cam.Name)
		}
	})

	// List cameras
	t.Run("ListCameras", func(t *testing.T) {
		w := makeRequest("GET", "/api/cameras", nil)
		if w.Code != http.StatusOK {
			t.Fatalf("Expected 200, got %d", w.Code)
		}

		var cameras []map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &cameras); err != nil {
			t.Fatalf("Failed to parse response: %v", err)
		}

		if len(cameras) != 1 {
			t.Errorf("Expected 1 camera, got %d", len(cameras))
		}
	})

	// Delete camera
	t.Run("DeleteCamera", func(t *testing.T) {
		w := makeRequest("DELETE", "/api/cameras/test-camera", nil)
		if w.Code != http.StatusNoContent {
			t.Fatalf("Expected 204, got %d", w.Code)
		}

		// Verify deleted
		_, err := svc.GetCamera("test-camera")
		if err == nil {
			t.Error("Camera should have been deleted")
		}
	})
}

// TestConfigServicePersistence tests that all changes persist to disk
func TestConfigServicePersistence(t *testing.T) {
	tmpDir := t.TempDir()

	// Create service and make changes
	svc1, _ := config.NewService(tmpDir)
	svc1.UpdateGlobal(func(g *config.GlobalSettings) error {
		g.Timezone = "America/New_York"
		return nil
	})

	cam := config.Camera{
		ID:      "persist-test",
		Name:    "Persistence Test",
		Type:    "http",
		Enabled: true,
		Upload: &config.Upload{
			Host:     "upload.example.com",
			Port:     2121,
			Username: "testuser",
			Password: "testpass",
		},
	}
	if _, err := svc1.AddCamera(cam); err != nil {
		t.Fatalf("AddCamera: %v", err)
	}

	// Create new service instance (simulates restart)
	svc2, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("Failed to reload config: %v", err)
	}

	// Verify global config persisted
	global := svc2.GetGlobal()
	if global.Timezone != "America/New_York" {
		t.Errorf("Expected timezone America/New_York, got %s", global.Timezone)
	}

	// Verify camera persisted
	cam2, err := svc2.GetCamera("persist-test")
	if err != nil {
		t.Fatalf("Camera not found after reload: %v", err)
	}
	if cam2.Name != "Persistence Test" {
		t.Errorf("Expected name 'Persistence Test', got %s", cam2.Name)
	}
	if cam2.Upload.Password != "testpass" {
		t.Error("Password did not persist")
	}
}

// TestConfigServiceEventNotifications tests async event notifications
func TestConfigServiceEventNotifications(t *testing.T) {
	tmpDir := t.TempDir()
	svc, _ := config.NewService(tmpDir)

	events := make(chan config.ConfigEvent, 10)
	svc.Subscribe(func(event config.ConfigEvent) {
		events <- event
	})

	// Add camera - should trigger event
	cam := config.Camera{
		ID:      "event-test",
		Name:    "Event Test",
		Type:    "http",
		Enabled: true,
	}
	if _, err := svc.AddCamera(cam); err != nil {
		t.Fatalf("AddCamera: %v", err)
	}

	// Wait for event
	select {
	case event := <-events:
		if event.Type != "camera_added" {
			t.Errorf("Expected camera_added, got %s", event.Type)
		}
		if event.CameraID != "event-test" {
			t.Errorf("Expected camera ID event-test, got %s", event.CameraID)
		}
	case <-time.After(1 * time.Second):
		t.Error("Timeout waiting for event")
	}

	// Update camera - should trigger event
	svc.UpdateCamera("event-test", func(c *config.Camera) error {
		c.Name = "Updated Name"
		return nil
	})

	select {
	case event := <-events:
		if event.Type != "camera_updated" {
			t.Errorf("Expected camera_updated, got %s", event.Type)
		}
	case <-time.After(1 * time.Second):
		t.Error("Timeout waiting for update event")
	}

	// Delete camera - should trigger event
	svc.DeleteCamera("event-test")

	select {
	case event := <-events:
		if event.Type != "camera_deleted" {
			t.Errorf("Expected camera_deleted, got %s", event.Type)
		}
	case <-time.After(1 * time.Second):
		t.Error("Timeout waiting for delete event")
	}
}

// testServerWithAuth creates a Server with auth (password: "test") for endpoint tests
func testServerWithAuth(t *testing.T, cfg ServerConfig) *Server {
	t.Helper()
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if err := svc.UpdateGlobal(func(g *config.GlobalSettings) error {
		g.WebConsole = &config.WebConsole{Enabled: true, Password: "test"}
		return nil
	}); err != nil {
		t.Fatalf("UpdateGlobal: %v", err)
	}
	cfg.ConfigService = svc
	if cfg.GetStatus == nil {
		cfg.GetStatus = func() interface{} { return map[string]interface{}{"status": "ok"} }
	}
	return NewServer(cfg)
}

// setTestPassword moves the console off the shipped default so the
// default-password gate (#237) leaves the state-changing calls under test
// ungated. Tests of the gate itself build their server with
// testServerWithDefaultPassword instead.
func setTestPassword(t *testing.T, svc *config.Service) {
	t.Helper()
	if err := svc.UpdateGlobal(func(g *config.GlobalSettings) error {
		g.WebConsole = &config.WebConsole{Enabled: true, Password: "test"}
		return nil
	}); err != nil {
		t.Fatalf("UpdateGlobal: %v", err)
	}
}

// TestAPIAuthOmitsWWWAuthenticate ensures API 401 does not challenge Basic Auth.
// The SPA prompts for the password in JS; a WWW-Authenticate header causes browsers
// to show a second username/password dialog for unauthenticated resource loads.
func TestAPIAuthOmitsWWWAuthenticate(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusUnauthorized)
	}
	if got := w.Header().Get("WWW-Authenticate"); got != "" {
		t.Fatalf("WWW-Authenticate = %q, want empty (SPA handles auth)", got)
	}
}

// TestHandleTestCamera tests the POST /api/test/camera endpoint
func TestHandleTestCamera(t *testing.T) {
	fakeJPEG := []byte{0xFF, 0xD8, 0xFF, 0xD9} // Minimal valid JPEG

	t.Run("success returns image", func(t *testing.T) {
		server := testServerWithAuth(t, ServerConfig{
			TestCamera: func(cam config.Camera) ([]byte, error) {
				if cam.Type != "http" || cam.SnapshotURL != "http://example.com/snap.jpg" {
					return nil, nil
				}
				return fakeJPEG, nil
			},
		})

		camJSON := `{"id":"test","type":"http","snapshot_url":"http://example.com/snap.jpg"}`
		req := httptest.NewRequest("POST", "/api/test/camera", bytes.NewBufferString(camJSON))
		req.SetBasicAuth("admin", "test")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected 200, got %d: %s", w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); ct != "image/jpeg" {
			t.Errorf("Expected Content-Type image/jpeg, got %s", ct)
		}
		if !bytes.Equal(w.Body.Bytes(), fakeJPEG) {
			t.Error("Response body should match returned image")
		}
	})

	t.Run("failure returns 500 with error", func(t *testing.T) {
		server := testServerWithAuth(t, ServerConfig{
			TestCamera: func(config.Camera) ([]byte, error) {
				return nil, fmt.Errorf("connection refused")
			},
		})

		camJSON := `{"id":"test","type":"http","snapshot_url":"http://example.com/snap.jpg"}`
		req := httptest.NewRequest("POST", "/api/test/camera", bytes.NewBufferString(camJSON))
		req.SetBasicAuth("admin", "test")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)

		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected 500, got %d", w.Code)
		}
		if !strings.Contains(w.Body.String(), "connection refused") {
			t.Errorf("Expected error in body, got %s", w.Body.String())
		}
	})

	t.Run("invalid JSON returns 400", func(t *testing.T) {
		server := testServerWithAuth(t, ServerConfig{
			TestCamera: func(config.Camera) ([]byte, error) { return fakeJPEG, nil },
		})

		req := httptest.NewRequest("POST", "/api/test/camera", bytes.NewBufferString("not json"))
		req.SetBasicAuth("admin", "test")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)

		if w.Code != http.StatusBadRequest {
			t.Errorf("Expected 400, got %d", w.Code)
		}
	})

	t.Run("nil callback returns 503", func(t *testing.T) {
		server := testServerWithAuth(t, ServerConfig{})
		// TestCamera not set

		camJSON := `{"id":"test","type":"http","snapshot_url":"http://example.com/snap.jpg"}`
		req := httptest.NewRequest("POST", "/api/test/camera", bytes.NewBufferString(camJSON))
		req.SetBasicAuth("admin", "test")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)

		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("Expected 503, got %d", w.Code)
		}
	})
}

// TestCameraPreview tests GET /api/cameras/{id}/preview
func TestCameraPreview(t *testing.T) {
	fakeJPEG := []byte{0xFF, 0xD8, 0xFF, 0xD9}

	t.Run("success returns image", func(t *testing.T) {
		server := testServerWithAuth(t, ServerConfig{
			GetCameraImage: func(cameraID string) ([]byte, error) {
				if cameraID != "preview-cam" {
					return nil, fmt.Errorf("unknown camera")
				}
				return fakeJPEG, nil
			},
		})
		svc := server.configService
		if _, err := svc.AddCamera(config.Camera{
			ID:      "preview-cam",
			Name:    "Preview Test",
			Type:    "http",
			Enabled: true,
			Upload:  &config.Upload{Host: "upload.example.com", Port: 2222, Username: "u", Password: "p"},
		}); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest("GET", "/api/cameras/preview-cam/preview", nil)
		req.SetBasicAuth("admin", "test")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected 200, got %d: %s", w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); ct != "image/jpeg" {
			t.Errorf("Expected Content-Type image/jpeg, got %s", ct)
		}
		if !bytes.Equal(w.Body.Bytes(), fakeJPEG) {
			t.Error("Response body should match returned image")
		}
		if cc := w.Header().Get("Cache-Control"); cc != "no-cache, no-store, must-revalidate" {
			t.Errorf("Expected Cache-Control no-cache, got %s", cc)
		}
	})

	t.Run("nil callback returns 503", func(t *testing.T) {
		server := testServerWithAuth(t, ServerConfig{})
		svc := server.configService
		if _, err := svc.AddCamera(config.Camera{
			ID:      "preview-cam",
			Name:    "Preview Test",
			Type:    "http",
			Enabled: true,
			Upload:  &config.Upload{Host: "upload.example.com", Port: 2222, Username: "u", Password: "p"},
		}); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest("GET", "/api/cameras/preview-cam/preview", nil)
		req.SetBasicAuth("admin", "test")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)

		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("Expected 503, got %d", w.Code)
		}
	})

	t.Run("unknown camera returns 404", func(t *testing.T) {
		server := testServerWithAuth(t, ServerConfig{
			GetCameraImage: func(string) ([]byte, error) { return fakeJPEG, nil },
		})

		req := httptest.NewRequest("GET", "/api/cameras/nonexistent/preview", nil)
		req.SetBasicAuth("admin", "test")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)

		if w.Code != http.StatusNotFound {
			t.Errorf("Expected 404, got %d", w.Code)
		}
	})

	t.Run("no image available returns 204", func(t *testing.T) {
		server := testServerWithAuth(t, ServerConfig{
			GetCameraImage: func(cameraID string) ([]byte, error) {
				return nil, fmt.Errorf("no image available yet")
			},
		})
		svc := server.configService
		if _, err := svc.AddCamera(config.Camera{
			ID:      "preview-cam",
			Name:    "Preview Test",
			Type:    "http",
			Enabled: true,
			Upload:  &config.Upload{Host: "upload.example.com", Port: 2222, Username: "u", Password: "p"},
		}); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest("GET", "/api/cameras/preview-cam/preview", nil)
		req.SetBasicAuth("admin", "test")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)

		if w.Code != http.StatusNoContent {
			t.Errorf("Expected 204, got %d", w.Code)
		}
	})

	t.Run("empty image returns 204", func(t *testing.T) {
		server := testServerWithAuth(t, ServerConfig{
			GetCameraImage: func(cameraID string) ([]byte, error) {
				return []byte{}, nil
			},
		})
		svc := server.configService
		if _, err := svc.AddCamera(config.Camera{
			ID:      "preview-cam",
			Name:    "Preview Test",
			Type:    "http",
			Enabled: true,
			Upload:  &config.Upload{Host: "upload.example.com", Port: 2222, Username: "u", Password: "p"},
		}); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest("GET", "/api/cameras/preview-cam/preview", nil)
		req.SetBasicAuth("admin", "test")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)

		if w.Code != http.StatusNoContent {
			t.Errorf("Expected 204, got %d", w.Code)
		}
	})
}

// TestHandleTestUpload tests the POST /api/test/upload endpoint
func TestHandleTestUpload(t *testing.T) {
	t.Run("success returns ok", func(t *testing.T) {
		server := testServerWithAuth(t, ServerConfig{
			TestUpload: func(config.Upload) error { return nil },
		})

		uploadJSON := `{"host":"upload.example.com","port":2222,"username":"u","password":"p"}`
		req := httptest.NewRequest("POST", "/api/test/upload", bytes.NewBufferString(uploadJSON))
		req.SetBasicAuth("admin", "test")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected 200, got %d: %s", w.Code, w.Body.String())
		}
		var result map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatalf("Invalid JSON: %v", err)
		}
		if result["status"] != "ok" {
			t.Errorf("Expected status ok, got %s", result["status"])
		}
	})

	t.Run("failure returns 500", func(t *testing.T) {
		server := testServerWithAuth(t, ServerConfig{
			TestUpload: func(config.Upload) error {
				return fmt.Errorf("connection refused")
			},
		})

		uploadJSON := `{"host":"upload.example.com","port":2222,"username":"u","password":"p"}`
		req := httptest.NewRequest("POST", "/api/test/upload", bytes.NewBufferString(uploadJSON))
		req.SetBasicAuth("admin", "test")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)

		if w.Code != http.StatusInternalServerError {
			t.Errorf("Expected 500, got %d", w.Code)
		}
	})
}

func TestUploadSSHHostKeys_endpoint(t *testing.T) {
	var capturedTimeout time.Duration
	upload.SetProbeSSHHostKeyFingerprintForTest(func(host string, port int, timeout time.Duration) (string, error) {
		capturedTimeout = timeout
		return "SHA256:probe-test-key", nil
	})
	t.Cleanup(func() { upload.SetProbeSSHHostKeyFingerprintForTest(nil) })

	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	setTestPassword(t, svc)
	if err := svc.UpdateGlobal(func(g *config.GlobalSettings) error {
		g.TimeoutConnectSeconds = 300
		return nil
	}); err != nil {
		t.Fatalf("UpdateGlobal: %v", err)
	}

	server := NewServer(ServerConfig{
		ConfigService: svc,
		GetStatus: func() interface{} {
			return map[string]interface{}{"status": "ok"}
		},
	})

	t.Run("requires auth", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/upload/ssh-host-keys", nil)
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusUnauthorized)
		}
	})

	t.Run("method not allowed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPut, "/api/upload/ssh-host-keys", nil)
		req.SetBasicAuth("admin", svc.GetWebPassword())
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusMethodNotAllowed)
		}
	})

	t.Run("returns endpoint status", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/upload/ssh-host-keys", nil)
		req.SetBasicAuth("admin", svc.GetWebPassword())
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Fatalf("content-type = %q", ct)
		}

		var resp struct {
			Endpoints []struct {
				Host            string `json:"host"`
				Port            int    `json:"port"`
				ServerKeySHA256 string `json:"server_key_sha256"`
				Status          string `json:"status"`
			} `json:"endpoints"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Endpoints) != 1 {
			t.Fatalf("endpoints = %d, want 1", len(resp.Endpoints))
		}
		ep := resp.Endpoints[0]
		if ep.Host != "upload.aviationwx.org" || ep.Port != 2222 {
			t.Fatalf("endpoint = %+v", ep)
		}
		if ep.ServerKeySHA256 != "SHA256:probe-test-key" {
			t.Fatalf("server key = %q", ep.ServerKeySHA256)
		}
		if ep.Status != "roster_not_synced" {
			t.Fatalf("status = %q, want roster_not_synced without cached roster", ep.Status)
		}
		if capturedTimeout != upload.SSHHostKeysProbeMaxTimeout {
			t.Fatalf("probe timeout = %v, want %v", capturedTimeout, upload.SSHHostKeysProbeMaxTimeout)
		}
	})

	t.Run("post refresh syncs roster then probes", func(t *testing.T) {
		upload.SetRosterSyncHTTPSForTest(func(configDir, host string, port int) error {
			if host != "upload.aviationwx.org" || port != 2222 {
				t.Fatalf("sync host = %s:%d", host, port)
			}
			return update.WriteTrustedHostKeysForEndpointForTest(configDir, host, port, []string{"SHA256:probe-test-key"}, "https-roster")
		})
		t.Cleanup(func() { upload.SetRosterSyncHTTPSForTest(nil) })

		req := httptest.NewRequest(http.MethodPost, "/api/upload/ssh-host-keys", nil)
		req.SetBasicAuth("admin", svc.GetWebPassword())
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}

		var resp struct {
			Endpoints []struct {
				Status          string `json:"status"`
				RosterSyncError string `json:"roster_sync_error"`
			} `json:"endpoints"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Endpoints) != 1 {
			t.Fatalf("endpoints = %d, want 1", len(resp.Endpoints))
		}
		ep := resp.Endpoints[0]
		if ep.RosterSyncError != "" {
			t.Fatalf("roster_sync_error = %q, want empty", ep.RosterSyncError)
		}
		if ep.Status != "ok" {
			t.Fatalf("status = %q, want ok after roster refresh", ep.Status)
		}
	})

	t.Run("post refresh surfaces roster sync error", func(t *testing.T) {
		_ = os.Remove(filepath.Join(tmpDir, "upload_ssh_trusted_keys.json"))

		upload.SetRosterSyncHTTPSForTest(func(string, string, int) error {
			return fmt.Errorf("fetch upload ssh host keys: connection refused")
		})
		t.Cleanup(func() { upload.SetRosterSyncHTTPSForTest(nil) })

		req := httptest.NewRequest(http.MethodPost, "/api/upload/ssh-host-keys", nil)
		req.SetBasicAuth("admin", svc.GetWebPassword())
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}

		var resp struct {
			Endpoints []struct {
				RosterSyncError string `json:"roster_sync_error"`
				Status          string `json:"status"`
			} `json:"endpoints"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if len(resp.Endpoints) != 1 {
			t.Fatalf("endpoints = %d, want 1", len(resp.Endpoints))
		}
		ep := resp.Endpoints[0]
		if ep.RosterSyncError == "" {
			t.Fatal("expected roster_sync_error")
		}
		if ep.Status != "roster_sync_failed" {
			t.Fatalf("status = %q, want roster_sync_failed", ep.Status)
		}
	})
}

func TestHandleTestStationDiscoverSSE(t *testing.T) {
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("config service: %v", err)
	}
	setTestPassword(t, svc)

	server := NewServer(ServerConfig{
		ConfigService: svc,
		TestStationDiscoverStream: func(ctx context.Context, stationType, subnet string, emit func(station.DiscoverEvent)) error {
			if stationType != "davis_weatherlink_live" {
				t.Fatalf("type = %q", stationType)
			}
			if subnet != "192.168.1.0/24" {
				t.Fatalf("subnet = %q", subnet)
			}
			emit(station.DiscoverEvent{Type: "phase", Phase: "mdns", Message: "Browsing"})
			emit(station.DiscoverEvent{
				Type:      "candidate",
				Candidate: &station.DiscoverCandidate{Host: "wll.local", Method: "mdns"},
			})
			emit(station.DiscoverEvent{Type: "done", Message: "1 candidate(s)"})
			return nil
		},
	})

	req := httptest.NewRequest(http.MethodPost, "/api/test/station-discover",
		bytes.NewBufferString(`{"type":"davis_weatherlink_live","subnet":"192.168.1.0/24"}`))
	req.SetBasicAuth("admin", svc.GetWebPassword())
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	ct := w.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q", ct)
	}
	body := w.Body.String()
	if !strings.Contains(body, `"type":"phase"`) || !strings.Contains(body, `"type":"candidate"`) || !strings.Contains(body, `"type":"done"`) {
		t.Fatalf("body missing events: %s", body)
	}
	if !strings.Contains(body, "wll.local") {
		t.Fatalf("body missing candidate host: %s", body)
	}
}
