package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"golang.org/x/crypto/bcrypt"
)

// defaultConsolePassword is the shipped credential a fresh install falls back
// to. The forced-change gate keys off config.Service.PasswordIsDefault; this
// constant is the validation-side spelling of the same value.
const defaultConsolePassword = "aviationwx"

// maxConsolePasswordBytes is bcrypt's hard limit: GenerateFromPassword fails
// with ErrPasswordTooLong above it. x/crypto does not export the value, so it
// is spelled out here.
const maxConsolePasswordBytes = 72

// validateNewConsolePassword enforces the rules a genuinely new console
// password must satisfy: present, not whitespace-only, and different from the
// shipped default, which would re-arm the forced-change gate. Shared by the
// config PUT path and the dedicated password endpoint so both agree. The
// set-web-password CLI carries the same rule as a third copy; all three must
// stay in lockstep.
func validateNewConsolePassword(password string) error {
	if password == "" {
		return errors.New("password is required")
	}
	// Validate against the trimmed value so a variant like " aviationwx " cannot
	// slip past the default check. The stored password keeps the entered bytes:
	// the login form sends it untrimmed, so trimming here would lock the operator
	// out of a password they set with surrounding spaces.
	trimmed := strings.TrimSpace(password)
	if trimmed == "" {
		return errors.New("password cannot be only whitespace")
	}
	if trimmed == defaultConsolePassword {
		return errors.New("password must differ from the default")
	}
	// bcrypt rejects passwords longer than 72 bytes. Refuse up front with a
	// message the operator can act on instead of letting the hash call fail.
	// The entered bytes are what get stored and hashed, so surrounding spaces
	// count toward the limit.
	if len(password) > maxConsolePasswordBytes {
		return fmt.Errorf("password must be %d bytes or fewer", maxConsolePasswordBytes)
	}
	return nil
}

// passwordGateMiddleware enforces the server-side half of the forced password
// change (#237): while the shipped default password is in use, the console is
// read-only. Every authenticated non-GET/HEAD /api/* call is rejected with a
// machine-readable 403, except PUT /api/password, which is registered without
// this gate so the operator can always set a real password. Reads stay open so
// the console can render the change prompt.
//
// The gate runs after authentication: a caller with bad credentials still gets
// a 401, and a valid credential never trips the login throttle through a 403.
func (s *Server) passwordGateMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead &&
			s.configService.PasswordIsDefault() {
			// Failed logins are logged in checkAuth; a rejected state change is
			// the same kind of event and gets the same treatment, so an operator
			// debugging a 403 has something in the server log. The method and
			// path are caller-supplied, so control characters are stripped.
			s.log.Warn("state change rejected while console password is default",
				"method", sanitizeLogValue(r.Method), "path", sanitizeLogValue(r.URL.Path),
				"remote", remoteIP(r.RemoteAddr))
			writePasswordGateRejected(w)
			return
		}
		next(w, r)
	}
}

// writePasswordGateRejected answers a gated state change. The code field is
// machine-readable; the error string is what the console surfaces to the
// operator.
func writePasswordGateRejected(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	json.NewEncoder(w).Encode(map[string]string{
		"error": "console password is still the default; set a new password before making changes",
		"code":  "console_password_default",
	})
}

// handlePassword sets the console password and nothing else: the server owns
// hashing, the legacy plaintext field is cleared, and username, port, and
// enabled survive untouched. It exists so the forced first-use change has a
// server-side path that cannot rewrite configuration (#237).
func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Cap body before ReadAll - Pi Zero has little RAM for a hostile PUT.
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Failed to read body", http.StatusBadRequest)
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := validateNewConsolePassword(req.Password); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	h, err := bcrypt.GenerateFromPassword([]byte(req.Password), bcrypt.DefaultCost)
	if err != nil {
		http.Error(w, "Failed to hash password", http.StatusInternalServerError)
		return
	}
	if err := s.configService.UpdateGlobal(func(g *config.GlobalSettings) error {
		// UpdateGlobal shallow-copies the settings struct, so g.WebConsole here
		// is the live section: mutating it in place would swap the active
		// credential even when the save fails, leaving this handler answering
		// 500 over a change that only exists in memory. Build a copy, change
		// only the password fields, and swap the pointer instead, so a failed
		// save leaves the live credential and the disk untouched. Same field
		// handling as the set-web-password CLI: store the hash, drop any legacy
		// plaintext, keep the rest of the section.
		wc := config.WebConsole{}
		if g.WebConsole != nil {
			wc = *g.WebConsole
		}
		wc.PasswordHash = string(h)
		wc.Password = ""
		g.WebConsole = &wc
		return nil
	}); err != nil {
		http.Error(w, "Failed to save password: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}
