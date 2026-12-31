package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
)

// Server-side forced password gate (#237): while the shipped default password
// is in use, the console is read-only except for the password change itself.
// The tests here encode the acceptance criteria from #237:
//
//   - With the default password in effect, a state-changing request is
//     rejected server-side with a machine-readable error.
//   - After a real password is set, the same call succeeds.
//   - Reads stay open so the console can render the change prompt.

// testServerWithDefaultPassword builds a server on a fresh config: no console
// password has ever been set, so PasswordIsDefault() is true and the gate is
// armed. Mirrors testServerWithAuth, which sets a non-default password and
// therefore runs ungated.
func testServerWithDefaultPassword(t *testing.T, cfg ServerConfig) *Server {
	t.Helper()
	tmpDir := t.TempDir()
	svc, err := config.NewService(tmpDir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	cfg.ConfigService = svc
	if cfg.GetStatus == nil {
		cfg.GetStatus = func() interface{} { return map[string]interface{}{"status": "ok"} }
	}
	return NewServer(cfg)
}

// gateRequest builds a request authenticated with the shipped default console
// credential.
func gateRequest(method, target, body string) *http.Request {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, bytes.NewBufferString(body))
	}
	r.SetBasicAuth("admin", "aviationwx")
	r.Header.Set("Content-Type", "application/json")
	return r
}

// TestPasswordGateRejectsStateChangesWhileDefault covers acceptance criterion 1:
// every state-changing call is refused server-side while the default is in use,
// with a machine-readable error the console can surface. The route list
// includes the state-changing endpoints that do not look like it: PUT /api/time
// (timezone) and POST /api/upload/ssh-host-keys (roster refresh).
func TestPasswordGateRejectsStateChangesWhileDefault(t *testing.T) {
	server := testServerWithDefaultPassword(t, ServerConfig{})
	cases := []struct {
		name   string
		method string
		target string
		body   string
	}{
		{"config put", http.MethodPut, "/api/config", `{"timezone":"America/Los_Angeles"}`},
		{"camera add", http.MethodPost, "/api/cameras", `{}`},
		{"camera delete", http.MethodDelete, "/api/cameras/some-cam", ""},
		{"timezone put", http.MethodPut, "/api/time", `{"timezone":"America/Los_Angeles"}`},
		{"station add", http.MethodPost, "/api/stations", `{}`},
		{"update trigger", http.MethodPost, "/api/update", ""},
		{"host key refresh", http.MethodPost, "/api/upload/ssh-host-keys", ""},
		{"test camera", http.MethodPost, "/api/test/camera", `{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			server.GetMux().ServeHTTP(w, gateRequest(tc.method, tc.target, tc.body))
			if w.Code != http.StatusForbidden {
				t.Fatalf("status = %d body=%s, want 403", w.Code, w.Body.String())
			}
			var out map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatalf("error body is not JSON: %v (%s)", err, w.Body.String())
			}
			if out["code"] != "console_password_default" {
				t.Errorf("code = %q, want console_password_default", out["code"])
			}
			if out["error"] == "" {
				t.Error("error message is empty; the console surfaces this string")
			}
		})
	}
}

// TestPasswordGateAllowsReadsWhileDefault covers the read side of the fix
// direction: status and config reads stay open so the console can render the
// change prompt.
func TestPasswordGateAllowsReadsWhileDefault(t *testing.T) {
	server := testServerWithDefaultPassword(t, ServerConfig{})
	for _, target := range []string{
		"/api/status", "/api/config", "/api/time", "/api/cameras", "/api/stations",
	} {
		t.Run(target, func(t *testing.T) {
			w := httptest.NewRecorder()
			server.GetMux().ServeHTTP(w, gateRequest(http.MethodGet, target, ""))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d body=%s, want 200", w.Code, w.Body.String())
			}
		})
	}
}

// TestHealthEndpointsNotGated ensures the gate leaves the unauthenticated
// health endpoints alone.
func TestHealthEndpointsNotGated(t *testing.T) {
	server := testServerWithDefaultPassword(t, ServerConfig{})
	for _, target := range []string{"/healthz", "/readyz"} {
		t.Run(target, func(t *testing.T) {
			w := httptest.NewRecorder()
			server.GetMux().ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
			if w.Code == http.StatusForbidden {
				t.Fatalf("status = %d, health endpoint must not be gated", w.Code)
			}
		})
	}
}

// TestPasswordGateFollowsLegacyPlaintextDefault ensures the gate follows the
// PasswordIsDefault predicate, not just the hashed path: an install carrying
// the legacy plaintext default is gated too.
func TestPasswordGateFollowsLegacyPlaintextDefault(t *testing.T) {
	server := testServerWithDefaultPassword(t, ServerConfig{})
	err := server.configService.UpdateGlobal(func(g *config.GlobalSettings) error {
		g.WebConsole = &config.WebConsole{Enabled: true, Password: "aviationwx"}
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateGlobal: %v", err)
	}
	if !server.configService.PasswordIsDefault() {
		t.Fatal("legacy plaintext default should report PasswordIsDefault true")
	}
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, gateRequest(http.MethodPut, "/api/time", `{"timezone":"America/Los_Angeles"}`))
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d body=%s, want 403 for legacy plaintext default", w.Code, w.Body.String())
	}
}

// TestPasswordEndpointSetsPasswordAndOpensGate covers acceptance criterion 2:
// the password change works while the default is in use, and after it the same
// state change that was gated succeeds.
func TestPasswordEndpointSetsPasswordAndOpensGate(t *testing.T) {
	server := testServerWithDefaultPassword(t, ServerConfig{})

	// Before: a state change is gated.
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, gateRequest(http.MethodPut, "/api/time", `{"timezone":"America/Los_Angeles"}`))
	if w.Code != http.StatusForbidden {
		t.Fatalf("pre-change status = %d body=%s, want 403", w.Code, w.Body.String())
	}

	// The escape hatch: set the password with the default credential.
	w = httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, gateRequest(http.MethodPut, "/api/password", `{"password":"new-secret-pass"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("password set status = %d body=%s, want 200", w.Code, w.Body.String())
	}

	// The predicate flips.
	if server.configService.PasswordIsDefault() {
		t.Fatal("PasswordIsDefault still true after setting a real password")
	}

	// The new credential authenticates; the default no longer does.
	w = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	req.SetBasicAuth("admin", "new-secret-pass")
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status with new password = %d body=%s, want 200", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, gateRequest(http.MethodGet, "/api/status", ""))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status with default password = %d, want 401", w.Code)
	}

	// The same state change that was gated now succeeds.
	w = httptest.NewRecorder()
	req = gateRequest(http.MethodPut, "/api/time", `{"timezone":"America/Los_Angeles"}`)
	req.SetBasicAuth("admin", "new-secret-pass")
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("post-change timezone put = %d body=%s, want 200", w.Code, w.Body.String())
	}

	// The hash is stored and the legacy plaintext field stays empty.
	global := server.configService.GetGlobal()
	if global.WebConsole == nil || global.WebConsole.PasswordHash == "" {
		t.Fatal("expected a stored password hash")
	}
	if global.WebConsole.Password != "" {
		t.Errorf("legacy Password field = %q, want empty", global.WebConsole.Password)
	}
}

// TestPasswordEndpointValidation covers the rejection paths: the endpoint must
// refuse the default, whitespace-only, and empty passwords with a 400, and
// unauthenticated callers with a 401.
func TestPasswordEndpointValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{"default password", `{"password":"aviationwx"}`, http.StatusBadRequest},
		{"whitespace only", `{"password":"   "}`, http.StatusBadRequest},
		{"empty", `{"password":""}`, http.StatusBadRequest},
		{"missing field", `{}`, http.StatusBadRequest},
		{"invalid json", `{`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := testServerWithDefaultPassword(t, ServerConfig{})
			w := httptest.NewRecorder()
			server.GetMux().ServeHTTP(w, gateRequest(http.MethodPut, "/api/password", tc.body))
			if w.Code != tc.want {
				t.Fatalf("status = %d body=%s, want %d", w.Code, w.Body.String(), tc.want)
			}
		})
	}

	t.Run("no auth", func(t *testing.T) {
		server := testServerWithDefaultPassword(t, ServerConfig{})
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/api/password",
			bytes.NewBufferString(`{"password":"new-secret-pass"}`)))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
	})

	t.Run("wrong password", func(t *testing.T) {
		server := testServerWithDefaultPassword(t, ServerConfig{})
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/password",
			bytes.NewBufferString(`{"password":"new-secret-pass"}`))
		req.SetBasicAuth("admin", "not-the-password")
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", w.Code)
		}
	})

	t.Run("wrong method", func(t *testing.T) {
		server := testServerWithDefaultPassword(t, ServerConfig{})
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, gateRequest(http.MethodGet, "/api/password", ""))
		if w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("status = %d, want 405", w.Code)
		}
	})
}

// TestPasswordEndpointPreservesOtherFields ensures the escape hatch can only
// touch the password: username, port, and enabled survive the change.
func TestPasswordEndpointPreservesOtherFields(t *testing.T) {
	server := testServerWithDefaultPassword(t, ServerConfig{})
	err := server.configService.UpdateGlobal(func(g *config.GlobalSettings) error {
		g.WebConsole = &config.WebConsole{Enabled: true, Port: 1300, Username: "admin"}
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateGlobal: %v", err)
	}

	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, gateRequest(http.MethodPut, "/api/password", `{"password":"new-secret-pass"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("password set status = %d body=%s, want 200", w.Code, w.Body.String())
	}

	global := server.configService.GetGlobal()
	wc := global.WebConsole
	if wc == nil {
		t.Fatal("web console section missing after password change")
	}
	if wc.Port != 1300 {
		t.Errorf("port = %d, want 1300 preserved", wc.Port)
	}
	if !wc.Enabled {
		t.Error("enabled = false, want true preserved")
	}
	if wc.Username != "admin" {
		t.Errorf("username = %q, want admin preserved", wc.Username)
	}
	if wc.PasswordHash == "" {
		t.Error("password hash missing")
	}
}

// TestPasswordEndpointFailedSaveKeepsCredential pins the escape hatch's failure
// path: when the save fails, the live credential must not change. Removing the
// config directory makes the atomic write fail, since its temp file is created
// in the target directory; that works whether or not the test runs as root,
// where a read-only directory would not block the write.
func TestPasswordEndpointFailedSaveKeepsCredential(t *testing.T) {
	t.Run("default stays armed", func(t *testing.T) {
		tmpDir := t.TempDir()
		svc, err := config.NewService(tmpDir)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		server := NewServer(ServerConfig{
			ConfigService: svc,
			GetStatus:     func() interface{} { return map[string]interface{}{"status": "ok"} },
		})
		if err := os.RemoveAll(tmpDir); err != nil {
			t.Fatalf("RemoveAll: %v", err)
		}

		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, gateRequest(http.MethodPut, "/api/password", `{"password":"new-secret-pass"}`))
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("failed-save status = %d body=%s, want 500", w.Code, w.Body.String())
		}
		if !svc.PasswordIsDefault() {
			t.Fatal("failed save flipped PasswordIsDefault: the gate would disarm on a change that never landed")
		}
		if !svc.VerifyWebCredentials("admin", "aviationwx") {
			t.Fatal("failed save changed the live credential: the default no longer authenticates")
		}
	})

	t.Run("old credential keeps authenticating", func(t *testing.T) {
		tmpDir := t.TempDir()
		svc, err := config.NewService(tmpDir)
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		// Move off the default while the directory is still intact.
		if err := svc.UpdateGlobal(func(g *config.GlobalSettings) error {
			g.WebConsole = &config.WebConsole{Enabled: true, Password: "old-secret"}
			return nil
		}); err != nil {
			t.Fatalf("UpdateGlobal: %v", err)
		}
		server := NewServer(ServerConfig{
			ConfigService: svc,
			GetStatus:     func() interface{} { return map[string]interface{}{"status": "ok"} },
		})
		if err := os.RemoveAll(tmpDir); err != nil {
			t.Fatalf("RemoveAll: %v", err)
		}

		w := httptest.NewRecorder()
		req := gateRequest(http.MethodPut, "/api/password", `{"password":"new-secret-pass"}`)
		req.SetBasicAuth("admin", "old-secret")
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError {
			t.Fatalf("failed-save status = %d body=%s, want 500", w.Code, w.Body.String())
		}
		if !svc.VerifyWebCredentials("admin", "old-secret") {
			t.Fatal("failed save changed the live credential: the old password no longer authenticates")
		}
		if svc.VerifyWebCredentials("admin", "new-secret-pass") {
			t.Fatal("a rejected password must not authenticate after a failed save")
		}
		wc := svc.GetGlobal().WebConsole
		if wc == nil || wc.Password != "old-secret" || wc.PasswordHash != "" {
			t.Errorf("live web_console changed after a failed save: %+v", wc)
		}
	})
}

// TestPasswordEndpointLengthLimit pins bcrypt's 72-byte boundary at the API:
// exactly 72 bytes set the password, 73 bytes are refused with a 400 that names
// the limit. The entered bytes are what get hashed, so the check measures the
// raw value.
func TestPasswordEndpointLengthLimit(t *testing.T) {
	server := testServerWithDefaultPassword(t, ServerConfig{})

	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, gateRequest(http.MethodPut, "/api/password",
		fmt.Sprintf(`{"password":%q}`, strings.Repeat("a", 73))))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("73-byte status = %d body=%s, want 400", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "72") {
		t.Errorf("400 body should name the limit: %s", w.Body.String())
	}

	w = httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, gateRequest(http.MethodPut, "/api/password",
		fmt.Sprintf(`{"password":%q}`, strings.Repeat("a", 72))))
	if w.Code != http.StatusOK {
		t.Fatalf("72-byte status = %d body=%s, want 200", w.Code, w.Body.String())
	}
	if server.configService.PasswordIsDefault() {
		t.Fatal("PasswordIsDefault still true after setting a 72-byte password")
	}
}

// TestPasswordGateLogsRejections ensures the gate's rejections are visible in
// the server log, matching how failed logins are logged. The logger keeps a
// ring buffer the web UI reads; the rejection should be among the recent
// entries with the request's method and path.
func TestPasswordGateLogsRejections(t *testing.T) {
	server := testServerWithDefaultPassword(t, ServerConfig{})
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, gateRequest(http.MethodPut, "/api/time", `{"timezone":"America/Los_Angeles"}`))
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
	for _, entry := range logger.GetRecentLogs(10) {
		if entry.Message == "state change rejected while console password is default" {
			if entry.Attrs["path"] != "/api/time" {
				t.Errorf("logged path = %v, want /api/time", entry.Attrs["path"])
			}
			return
		}
	}
	t.Fatal("gate rejection was not logged")
}
