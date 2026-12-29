package web

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

// Console password endpoint (#237): PUT /api/password is the forced-change
// escape hatch, the one state-changing call that must work while the shipped
// default password is in use. These tests cover its validation rules and its
// single-field write semantics.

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
