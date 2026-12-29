package web

import (
	"encoding/json"
	"errors"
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
	return nil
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
		if g.WebConsole == nil {
			g.WebConsole = &config.WebConsole{}
		}
		// Same field handling as the set-web-password CLI: store the hash, drop
		// any legacy plaintext, leave the rest of the section alone.
		g.WebConsole.PasswordHash = string(h)
		g.WebConsole.Password = ""
		return nil
	}); err != nil {
		http.Error(w, "Failed to save password: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}
