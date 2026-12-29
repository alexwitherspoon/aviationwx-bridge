package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/camera"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/deploy"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/paths"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/station"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/upload"
	"golang.org/x/crypto/bcrypt"
)

//go:embed static/*
var staticFiles embed.FS

// healthStatusCollectTimeout bounds getStatus() in /healthz (overridable in tests).
var healthStatusCollectTimeout = 5 * time.Second

// statusAPICollectTimeout bounds getStatus() in /api/status (overridable in tests).
var statusAPICollectTimeout = 10 * time.Second

// normalizeUploadForAPI trims upload host/username/password, lowercases host, and applies the
// default host when the trimmed value is empty so SFTP identity keys stay consistent.
func normalizeUploadForAPI(u *config.Upload) {
	if u == nil {
		return
	}
	u.Host = strings.TrimSpace(u.Host)
	u.Username = strings.TrimSpace(u.Username)
	u.Password = strings.TrimSpace(u.Password)
	if u.Host == "" {
		u.Host = "upload.aviationwx.org"
	}
	u.Host = strings.ToLower(u.Host)
}

var allowedCameraTypes = map[string]struct{}{
	"http":  {},
	"onvif": {},
	"rtsp":  {},
}

// normalizeCameraType trims, lowercases, and validates camera type for persistence (factory expects lowercase).
func normalizeCameraType(t string) (string, error) {
	t = strings.ToLower(strings.TrimSpace(t))
	if t == "" {
		return "", errors.New("camera type is required")
	}
	if _, ok := allowedCameraTypes[t]; !ok {
		return "", fmt.Errorf("unsupported camera type %q (use http, onvif, or rtsp)", t)
	}
	return t, nil
}

// redactAPIKeyInConfigMap removes api.key from a GET /api/config map and adds key_set / key_hint.
func redactAPIKeyInConfigMap(out map[string]interface{}) {
	raw, ok := out["api"]
	if !ok || raw == nil {
		return
	}
	api, ok := raw.(map[string]interface{})
	if !ok {
		return
	}
	key, _ := api["key"].(string)
	key = strings.TrimSpace(key)
	delete(api, "key")
	if key != "" {
		api["key_set"] = true
		api["key_hint"] = config.APIKeyHint(key)
	} else {
		api["key_set"] = false
		api["key_hint"] = ""
	}
	out["api"] = api
}

// redactWebConsoleInConfigMap removes the web_console password fields (password and
// password_hash) from a GET /api/config map and adds password_set, so the stored console
// password is not returned to the client.
func redactWebConsoleInConfigMap(out map[string]interface{}) {
	raw, ok := out["web_console"]
	if !ok || raw == nil {
		return
	}
	wc, ok := raw.(map[string]interface{})
	if !ok {
		return
	}
	pw, _ := wc["password"].(string)
	hash, _ := wc["password_hash"].(string)
	delete(wc, "password")
	delete(wc, "password_hash")
	wc["password_set"] = strings.TrimSpace(hash) != "" || strings.TrimSpace(pw) != ""
	// The deprecated basic_auth block also carries a password; redact it too.
	if ba, ok := wc["basic_auth"].(map[string]interface{}); ok {
		delete(ba, "password")
		wc["basic_auth"] = ba
	}
	out["web_console"] = wc
}

// validateONVIFCameraForPost ensures ONVIF cameras have a usable endpoint and credentials after normalization.
func validateONVIFCameraForPost(cam *config.Camera) error {
	if cam.ONVIF == nil {
		return errors.New("ONVIF settings are required for type onvif")
	}
	ep := strings.TrimSpace(cam.ONVIF.Endpoint)
	if ep != "" {
		ep = camera.NormalizeONVIFEndpoint(ep)
	}
	cam.ONVIF.Endpoint = ep
	if ep == "" {
		return errors.New("ONVIF endpoint is required for type onvif")
	}
	u := strings.TrimSpace(cam.ONVIF.Username)
	if u == "" {
		return errors.New("ONVIF username is required for type onvif")
	}
	if strings.TrimSpace(cam.ONVIF.Password) == "" {
		return errors.New("ONVIF password is required for type onvif")
	}
	cam.ONVIF.Username = u
	cam.ONVIF.Password = strings.TrimSpace(cam.ONVIF.Password)
	return nil
}

// Server provides the web console HTTP server
type Server struct {
	configService *config.Service
	mux           *http.ServeMux
	server        *http.Server
	log           *logger.Logger

	// Failed console auth attempts keyed by remote IP, to slow brute force that would
	// otherwise spend a bcrypt compare on every try.
	authLock     sync.Mutex
	authFailures map[string]*authFailure

	// Callbacks to bridge services
	getStatus                 func() interface{}
	getReadiness              func() (ok bool, reason string)
	testCamera                func(camConfig config.Camera) ([]byte, error)
	testUpload                func(uploadConfig config.Upload) error
	testAPIBootstrap          func(key, baseURL string) (map[string]interface{}, error)
	testAPIHealth             func() (map[string]interface{}, error)
	testStationPoll           func(st config.Station) (map[string]interface{}, error)
	testStationDiscoverStream func(ctx context.Context, stationType, subnet string, emit func(station.DiscoverEvent)) error
	getCameraImage            func(cameraID string) ([]byte, error)
	getWorkerStatus           func(cameraID string) map[string]interface{}
}

// ServerConfig configures the web server
type ServerConfig struct {
	ConfigService *config.Service
	GetStatus     func() interface{}
	// GetReadiness, if non-nil, backs GET /readyz and /healthz with process-level readiness (no auth).
	GetReadiness func() (ok bool, reason string)
	TestCamera   func(camConfig config.Camera) ([]byte, error)
	TestUpload   func(uploadConfig config.Upload) error
	// TestAPIBootstrap probes GET /v1/bridge/bootstrap with optional unsaved key/base_url.
	TestAPIBootstrap func(key, baseURL string) (map[string]interface{}, error)
	// TestAPIHealth posts one health heartbeat using the configured reporter.
	TestAPIHealth func() (map[string]interface{}, error)
	// TestStationPoll probes a LAN station (Davis current_conditions) and returns transmitters.
	TestStationPoll func(st config.Station) (map[string]interface{}, error)
	// TestStationDiscoverStream runs user-initiated discovery; emit is called as progress arrives (SSE).
	// subnet is an operator-supplied IPv4 CIDR for the HTTP probe (/24-/30).
	TestStationDiscoverStream func(ctx context.Context, stationType, subnet string, emit func(station.DiscoverEvent)) error
	GetCameraImage            func(cameraID string) ([]byte, error)
	GetWorkerStatus           func(cameraID string) map[string]interface{}
}

// NewServer creates a new web server
func NewServer(cfg ServerConfig) *Server {
	s := &Server{
		configService:             cfg.ConfigService,
		mux:                       http.NewServeMux(),
		log:                       logger.Default(),
		authFailures:              make(map[string]*authFailure),
		getStatus:                 cfg.GetStatus,
		getReadiness:              cfg.GetReadiness,
		testCamera:                cfg.TestCamera,
		testUpload:                cfg.TestUpload,
		testAPIBootstrap:          cfg.TestAPIBootstrap,
		testAPIHealth:             cfg.TestAPIHealth,
		testStationPoll:           cfg.TestStationPoll,
		testStationDiscoverStream: cfg.TestStationDiscoverStream,
		getCameraImage:            cfg.GetCameraImage,
		getWorkerStatus:           cfg.GetWorkerStatus,
	}

	s.setupRoutes()
	return s
}

func (s *Server) setupRoutes() {
	// API routes (require auth, and state changes require a real password:
	// see gatedAPI and #237)
	s.mux.HandleFunc("/api/status", s.gatedAPI(s.handleStatus))
	s.mux.HandleFunc("/api/config", s.gatedAPI(s.handleConfig))
	// The password endpoint is the gate's escape hatch: registered with auth
	// only, so the forced first-use change works while the default is in use.
	s.mux.HandleFunc("/api/password", s.authMiddleware(s.handlePassword))
	s.mux.HandleFunc("/api/cameras", s.gatedAPI(s.handleCameras))
	s.mux.HandleFunc("/api/cameras/", s.gatedAPI(s.handleCamera))
	s.mux.HandleFunc("/api/stations", s.gatedAPI(s.handleStations))
	s.mux.HandleFunc("/api/stations/", s.gatedAPI(s.handleStation))
	s.mux.HandleFunc("/api/time", s.gatedAPI(s.handleTime))
	s.mux.HandleFunc("/api/test/camera", s.gatedAPI(s.handleTestCamera))
	s.mux.HandleFunc("/api/test/upload", s.gatedAPI(s.handleTestUpload))
	s.mux.HandleFunc("/api/test/api-bootstrap", s.gatedAPI(s.handleTestAPIBootstrap))
	s.mux.HandleFunc("/api/test/api-health", s.gatedAPI(s.handleTestAPIHealth))
	s.mux.HandleFunc("/api/test/station-poll", s.gatedAPI(s.handleTestStationPoll))
	s.mux.HandleFunc("/api/test/station-discover", s.gatedAPI(s.handleTestStationDiscover))
	s.mux.HandleFunc("/api/upload/ssh-host-keys", s.gatedAPI(s.handleUploadSSHHostKeys))
	s.mux.HandleFunc("/api/update", s.gatedAPI(s.handleUpdate))

	// Health check (no auth)
	s.mux.HandleFunc("/healthz", s.handleHealthz)
	s.mux.HandleFunc("/readyz", s.handleReadyz)
	s.mux.HandleFunc("/api/logs", s.gatedAPI(s.handleLogs))

	// Static files (require auth except for login assets)
	staticFS, _ := fs.Sub(staticFiles, "static")
	fileServer := http.FileServer(http.FS(staticFS))
	s.mux.HandleFunc("/", s.staticMiddleware(fileServer))
}

// Start starts the web server
func (s *Server) Start() error {
	port := s.configService.GetWebPort()
	s.server = &http.Server{
		Addr:         fmt.Sprintf(":%d", port),
		Handler:      s.mux,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
	return s.server.ListenAndServe()
}

// Stop stops the web server gracefully
func (s *Server) Stop(ctx context.Context) error {
	if s.server != nil {
		return s.server.Shutdown(ctx)
	}
	return nil
}

// GetMux returns the HTTP mux for testing
func (s *Server) GetMux() *http.ServeMux {
	return s.mux
}

// credentialsValid reports whether the request carries the console username and password.
// The Service verifies the username and password from one config snapshot, checking the
// password against its stored hash.
func (s *Server) credentialsValid(r *http.Request) bool {
	username, password, ok := r.BasicAuth()
	if !ok {
		return false
	}
	return s.configService.VerifyWebCredentials(username, password)
}

// sanitizeLogValue removes control characters from a caller-supplied value so it
// cannot inject fake records into the log stream.
func sanitizeLogValue(v string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, v)
}

// authFailure tracks failed console logins for one remote IP inside a window.
type authFailure struct {
	count       int
	windowStart time.Time
}

const (
	authMaxFailures = 8
	authWindow      = time.Minute
)

// authThrottled reports whether the remote IP has exhausted its failed-login budget.
func (s *Server) authThrottled(ip string) bool {
	s.authLock.Lock()
	defer s.authLock.Unlock()
	f, ok := s.authFailures[ip]
	if !ok {
		return false
	}
	if time.Since(f.windowStart) > authWindow {
		delete(s.authFailures, ip)
		return false
	}
	return f.count >= authMaxFailures
}

func (s *Server) recordAuthFailure(ip string) {
	s.authLock.Lock()
	defer s.authLock.Unlock()
	if f, ok := s.authFailures[ip]; ok && time.Since(f.windowStart) <= authWindow {
		f.count++
		return
	}
	if len(s.authFailures) >= 1024 {
		s.sweepAuthFailuresLocked()
	}
	s.authFailures[ip] = &authFailure{count: 1, windowStart: time.Now()}
}

// sweepAuthFailuresLocked removes expired throttle entries (caller holds authLock).
func (s *Server) sweepAuthFailuresLocked() {
	for k, f := range s.authFailures {
		if time.Since(f.windowStart) > authWindow {
			delete(s.authFailures, k)
		}
	}
}

func (s *Server) clearAuthFailures(ip string) {
	s.authLock.Lock()
	defer s.authLock.Unlock()
	delete(s.authFailures, ip)
}

func remoteIP(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

// checkAuth verifies the console auth for a request and enforces the failed-login
// throttle. It returns authed (valid credentials) and throttled (the IP is locked
// out). Only requests that sent an Authorization header count toward the budget, so
// a browser loading the login page does not consume it.
func (s *Server) checkAuth(r *http.Request) (authed, throttled bool) {
	ip := remoteIP(r.RemoteAddr)
	if s.authThrottled(ip) {
		return false, true
	}
	if r.Header.Get("Authorization") == "" {
		return false, false
	}
	if s.credentialsValid(r) {
		s.clearAuthFailures(ip)
		return true, false
	}
	username, _, _ := r.BasicAuth()
	s.log.Warn("web console auth failed", "username", sanitizeLogValue(username), "remote", ip)
	s.recordAuthFailure(ip)
	return false, false
}

// writeAuthThrottled responds 429 with a Retry-After, so clients wait out the window
// instead of looping.
func writeAuthThrottled(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	http.Error(w, "Too many failed login attempts", http.StatusTooManyRequests)
}

func (s *Server) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authed, throttled := s.checkAuth(r)
		if throttled {
			writeAuthThrottled(w)
			return
		}
		if !authed {
			// Do not set WWW-Authenticate. The console SPA sends Authorization
			// via fetch and prompts for the password in JS. A Basic challenge
			// makes browsers show a second username/password dialog when
			// unauthenticated requests (e.g. <img src="/api/.../preview">) hit
			// the API.
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// gatedAPI wires an authenticated API handler with the default-password gate
// (#237): credentials are checked first (401), then the gate rejects state
// changes while the shipped default password is in use (403). Ordering lives
// here so every API route composes the same way. PUT /api/password is the
// exception: it is registered with authMiddleware only, because it is the
// gate's escape hatch.
func (s *Server) gatedAPI(h http.HandlerFunc) http.HandlerFunc {
	return s.authMiddleware(s.passwordGateMiddleware(h))
}

func (s *Server) staticMiddleware(fileServer http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Allow access to root and static assets without auth for login page
		if r.URL.Path == "/" || strings.HasPrefix(r.URL.Path, "/css/") ||
			strings.HasPrefix(r.URL.Path, "/js/") {
			fileServer.ServeHTTP(w, r)
			return
		}

		// All other static files require auth, under the same throttle.
		authed, throttled := s.checkAuth(r)
		if throttled {
			writeAuthThrottled(w)
			return
		}
		if !authed {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}

		fileServer.ServeHTTP(w, r)
	}
}

// API Handlers

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.getStatus == nil {
		http.Error(w, "Status not available", http.StatusServiceUnavailable)
		return
	}

	status, ok := runWithTimeout(statusAPICollectTimeout, s.getStatus)
	if !ok || status == nil {
		http.Error(w, "Status temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(status)
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		global := s.configService.GetGlobal()
		autoMCC := global.MaxConcurrentCaptures <= 0 &&
			(global.Global == nil || global.Global.MaxConcurrentCaptures <= 0)
		effectiveMCC := global.MaxConcurrentCaptures
		if effectiveMCC <= 0 {
			effectiveMCC = config.EffectiveMaxConcurrentCaptures(global)
		}
		raw, err := json.Marshal(global)
		if err != nil {
			http.Error(w, "Failed to encode config", http.StatusInternalServerError)
			return
		}
		var out map[string]interface{}
		if err := json.Unmarshal(raw, &out); err != nil {
			http.Error(w, "Failed to encode config", http.StatusInternalServerError)
			return
		}
		out["max_concurrent_captures"] = effectiveMCC
		out["max_concurrent_captures_auto"] = autoMCC
		redactAPIKeyInConfigMap(out)
		redactWebConsoleInConfigMap(out)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)

	case http.MethodPut:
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
		var keyPresence map[string]json.RawMessage
		if err := json.Unmarshal(bodyBytes, &keyPresence); err != nil {
			http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		var updates config.GlobalSettings
		if err := json.Unmarshal(bodyBytes, &updates); err != nil {
			http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}

		if raw, ok := keyPresence["max_concurrent_captures"]; ok {
			var ptr *int
			if err := json.Unmarshal(raw, &ptr); err != nil {
				http.Error(w, "max_concurrent_captures: invalid value", http.StatusBadRequest)
				return
			}
			if ptr != nil && *ptr != 0 && (*ptr < 1 || *ptr > 10) {
				http.Error(w, fmt.Sprintf("max_concurrent_captures must be 0 (auto), null, or 1–10, got %d", *ptr), http.StatusBadRequest)
				return
			}
		}

		if updates.WebConsole != nil {
			// Normalize and constrain the username: Basic Auth splits on the first
			// colon, so a colon breaks login, and leading/trailing spaces would
			// mismatch the login form's trim.
			updates.WebConsole.Username = strings.TrimSpace(updates.WebConsole.Username)
			if strings.Contains(updates.WebConsole.Username, ":") {
				http.Error(w, "web_console.username cannot contain ':'", http.StatusBadRequest)
				return
			}
			// A PUT that carries a password is setting a genuinely new one; the
			// dedicated endpoint enforces the same rules, so both live or fail
			// together. An empty password means "keep the current value".
			if updates.WebConsole.Password != "" {
				if err := validateNewConsolePassword(updates.WebConsole.Password); err != nil {
					http.Error(w, "web_console."+err.Error(), http.StatusBadRequest)
					return
				}
			}
		}

		err = s.configService.UpdateGlobal(func(g *config.GlobalSettings) error {
			// Nested sections first (full replacements from JSON)
			if updates.Timezone != "" {
				g.Timezone = updates.Timezone
			}
			if updates.WebConsole != nil {
				newPassword := updates.WebConsole.Password
				// The server owns password_hash; ignore anything the client sends and
				// only preserve the current hash or hash a genuinely new password below.
				updates.WebConsole.PasswordHash = ""
				// The GET snapshot redacts the password, so a PUT that omits it
				// must keep the current value rather than reset to the default.
				if g.WebConsole != nil {
					if newPassword == "" {
						updates.WebConsole.PasswordHash = g.WebConsole.PasswordHash
						updates.WebConsole.Password = g.WebConsole.Password
					}
					if updates.WebConsole.Username == "" {
						updates.WebConsole.Username = g.WebConsole.Username
					}
				}
				if newPassword != "" {
					// A genuinely new plaintext password: hash it and drop the legacy value.
					h, err := bcrypt.GenerateFromPassword([]byte(newPassword), bcrypt.DefaultCost)
					if err != nil {
						return err
					}
					updates.WebConsole.PasswordHash = string(h)
					updates.WebConsole.Password = ""
				}
				g.WebConsole = updates.WebConsole
			}
			if updates.Global != nil {
				g.Global = updates.Global
			}
			if updates.Queue != nil {
				g.Queue = updates.Queue
			}
			if updates.SNTP != nil {
				g.SNTP = updates.SNTP
			}
			// Top-level persisted fields (settings UI); apply after nested so PUT body scalars win
			if updates.UpdateChannel != "" {
				g.UpdateChannel = updates.UpdateChannel
			}
			if updates.MaxConcurrentUploads != 0 {
				g.MaxConcurrentUploads = updates.MaxConcurrentUploads
				if g.Global == nil {
					g.Global = &config.Global{}
				}
				g.Global.MaxConcurrentUploads = updates.MaxConcurrentUploads
			}
			if raw, ok := keyPresence["max_concurrent_captures"]; ok {
				var ptr *int
				if err := json.Unmarshal(raw, &ptr); err != nil {
					return err
				}
				if ptr == nil || *ptr == 0 {
					g.MaxConcurrentCaptures = 0
					if g.Global != nil {
						g.Global.MaxConcurrentCaptures = 0
					}
				} else {
					g.MaxConcurrentCaptures = *ptr
					if g.Global == nil {
						g.Global = &config.Global{}
					}
					g.Global.MaxConcurrentCaptures = *ptr
				}
			}
			if updates.TimeoutConnectSeconds != 0 {
				g.TimeoutConnectSeconds = updates.TimeoutConnectSeconds
			}
			if updates.TimeoutUploadSeconds != 0 {
				g.TimeoutUploadSeconds = updates.TimeoutUploadSeconds
			}
			if updates.API != nil {
				merged := *updates.API
				merged.Key = strings.TrimSpace(merged.Key)
				merged.BaseURL = strings.TrimSpace(merged.BaseURL)
				if merged.Key == "" && g.API != nil {
					merged.Key = g.API.Key
				}
				if !merged.Enabled {
					// Keep key on disk when disabling so re-enable does not require re-paste.
					if merged.Key == "" && g.API != nil {
						merged.Key = g.API.Key
					}
				}
				g.API = &merged
			}
			return nil
		})

		if err != nil {
			http.Error(w, "Failed to update config: "+err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleCameras(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.listCameras(w, r)
	case http.MethodPost:
		s.addCamera(w, r)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) listCameras(w http.ResponseWriter, r *http.Request) {
	cameras := s.configService.ListCameras()
	global := s.configService.GetGlobal()

	// Convert to map format for frontend
	result := make([]map[string]interface{}, 0, len(cameras))
	for _, cam := range cameras {
		camMap := s.cameraToMap(cam, global.Timezone)
		result = append(result, camMap)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

func (s *Server) addCamera(w http.ResponseWriter, r *http.Request) {
	var cam config.Camera
	if err := json.NewDecoder(r.Body).Decode(&cam); err != nil {
		http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}

	// Display name is required; camera id is derived from it (client-supplied id is ignored)
	if strings.TrimSpace(cam.Name) == "" {
		http.Error(w, "Display name is required", http.StatusBadRequest)
		return
	}
	camType, err := normalizeCameraType(cam.Type)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cam.Type = camType
	cam.ID = ""
	if cam.Upload == nil {
		http.Error(w, "Upload credentials are required", http.StatusBadRequest)
		return
	}
	normalizeUploadForAPI(cam.Upload)

	// Set defaults
	if cam.CaptureIntervalSeconds == 0 {
		cam.CaptureIntervalSeconds = 60
	}
	if cam.Upload.Port == 0 {
		cam.Upload.Port = 2222
	}
	if strings.TrimSpace(cam.Upload.Username) == "" {
		http.Error(w, "Upload username is required", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(cam.Upload.Password) == "" {
		http.Error(w, "Upload password is required", http.StatusBadRequest)
		return
	}

	if cam.Type == "onvif" {
		if err := validateONVIFCameraForPost(&cam); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	} else if cam.ONVIF != nil && strings.TrimSpace(cam.ONVIF.Endpoint) != "" {
		cam.ONVIF.Endpoint = camera.NormalizeONVIFEndpoint(cam.ONVIF.Endpoint)
	}

	// Add camera via ConfigService (returns persisted camera with generated id)
	added, err := s.configService.AddCamera(cam)
	if err != nil {
		if errors.Is(err, config.ErrDuplicateUploadCredentials) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		s.log.Error("Failed to add camera via API",
			"camera_name", cam.Name,
			"error", err,
			"camera_type", cam.Type)
		http.Error(w, fmt.Sprintf("Failed to add camera %q: %v", cam.Name, err), http.StatusInternalServerError)
		return
	}

	s.log.Info("Camera added via API", "camera", added.ID, "type", added.Type)

	global := s.configService.GetGlobal()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(s.cameraToMap(added, global.Timezone))
}

func (s *Server) handleCamera(w http.ResponseWriter, r *http.Request) {
	// Extract camera ID from path
	path := strings.TrimPrefix(r.URL.Path, "/api/cameras/")
	parts := strings.Split(path, "/")
	if len(parts) == 0 || parts[0] == "" {
		http.Error(w, "Camera ID required", http.StatusBadRequest)
		return
	}

	cameraID := parts[0]
	if err := config.ValidateCameraID(cameraID); err != nil {
		http.Error(w, "Invalid camera ID", http.StatusBadRequest)
		return
	}
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	switch {
	case action == "preview" && r.Method == http.MethodGet:
		s.getCameraPreview(w, r, cameraID)
	case action == "" && r.Method == http.MethodGet:
		s.getCamera(w, r, cameraID)
	case action == "" && r.Method == http.MethodPut:
		s.updateCamera(w, r, cameraID)
	case action == "" && r.Method == http.MethodDelete:
		s.deleteCamera(w, r, cameraID)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) getCamera(w http.ResponseWriter, r *http.Request, cameraID string) {
	cam, err := s.configService.GetCamera(cameraID)
	if err != nil {
		http.Error(w, "Camera not found", http.StatusNotFound)
		return
	}

	global := s.configService.GetGlobal()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.cameraToMap(*cam, global.Timezone))
}

func (s *Server) updateCamera(w http.ResponseWriter, r *http.Request, cameraID string) {
	var updates config.Camera
	if err := json.NewDecoder(r.Body).Decode(&updates); err != nil {
		http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}

	existing, err := s.configService.GetCamera(cameraID)
	if err != nil {
		http.Error(w, "Camera not found", http.StatusNotFound)
		return
	}

	if tt := strings.TrimSpace(updates.Type); tt != "" {
		nt, errNorm := normalizeCameraType(tt)
		if errNorm != nil {
			http.Error(w, errNorm.Error(), http.StatusBadRequest)
			return
		}
		updates.Type = nt
	} else {
		updates.Type = existing.Type
	}

	if updates.Upload != nil {
		normalizeUploadForAPI(updates.Upload)
	}

	if updates.ONVIF != nil {
		ep := strings.TrimSpace(updates.ONVIF.Endpoint)
		if ep != "" {
			ep = camera.NormalizeONVIFEndpoint(ep)
		} else if existing.ONVIF != nil && strings.TrimSpace(existing.ONVIF.Endpoint) != "" {
			ep = strings.TrimSpace(existing.ONVIF.Endpoint)
		}
		updates.ONVIF.Endpoint = ep
		if strings.TrimSpace(updates.ONVIF.Endpoint) == "" {
			http.Error(w, "ONVIF endpoint is required when ONVIF settings are present", http.StatusBadRequest)
			return
		}
	}

	if updates.Upload != nil {
		if strings.TrimSpace(updates.Upload.Username) == "" {
			http.Error(w, "Upload username is required", http.StatusBadRequest)
			return
		}
		if updates.Upload.Password == "" {
			if existing.Upload == nil || strings.TrimSpace(existing.Upload.Password) == "" {
				http.Error(w, "Upload password is required", http.StatusBadRequest)
				return
			}
		}
	}

	err = s.configService.UpdateCamera(cameraID, func(cam *config.Camera) error {
		// Preserve passwords if empty
		if updates.Upload != nil && updates.Upload.Password == "" && cam.Upload != nil {
			updates.Upload.Password = cam.Upload.Password
		}
		if updates.Auth != nil && updates.Auth.Password == "" && cam.Auth != nil {
			updates.Auth.Password = cam.Auth.Password
		}
		if updates.RTSP != nil && updates.RTSP.Password == "" && cam.RTSP != nil {
			updates.RTSP.Password = cam.RTSP.Password
		}
		if updates.ONVIF != nil && updates.ONVIF.Password == "" && cam.ONVIF != nil {
			updates.ONVIF.Password = cam.ONVIF.Password
		}

		// Update fields
		cam.Name = updates.Name
		cam.Type = updates.Type
		cam.Enabled = updates.Enabled
		cam.SnapshotURL = updates.SnapshotURL
		cam.CaptureIntervalSeconds = updates.CaptureIntervalSeconds
		cam.Auth = updates.Auth
		cam.ONVIF = updates.ONVIF
		cam.RTSP = updates.RTSP
		cam.Image = updates.Image
		cam.Upload = updates.Upload
		cam.Queue = updates.Queue

		return nil
	})

	if err != nil {
		if errors.Is(err, config.ErrDuplicateUploadCredentials) {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		http.Error(w, "Failed to update camera: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Get updated camera
	cam, _ := s.configService.GetCamera(cameraID)
	global := s.configService.GetGlobal()

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.cameraToMap(*cam, global.Timezone))
}

func (s *Server) deleteCamera(w http.ResponseWriter, r *http.Request, cameraID string) {
	if err := s.configService.DeleteCamera(cameraID); err != nil {
		http.Error(w, "Failed to delete camera: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) getCameraPreview(w http.ResponseWriter, r *http.Request, cameraID string) {
	// Check if camera exists
	if _, err := s.configService.GetCamera(cameraID); err != nil {
		http.Error(w, "Camera not found", http.StatusNotFound)
		return
	}

	// Get image from callback
	if s.getCameraImage == nil {
		http.Error(w, "Preview not available", http.StatusServiceUnavailable)
		return
	}

	imageData, err := s.getCameraImage(cameraID)
	if err != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if len(imageData) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Write(imageData)
}

func (s *Server) handleTime(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		global := s.configService.GetGlobal()

		response := map[string]interface{}{
			"system_time":         time.Now().UTC().Format(time.RFC3339),
			"configured_timezone": global.Timezone,
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)

	case http.MethodPut:
		var update struct {
			Timezone string `json:"timezone"`
		}
		if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
			http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}

		// Update timezone via ConfigService
		err := s.configService.UpdateGlobal(func(g *config.GlobalSettings) error {
			g.Timezone = update.Timezone
			return nil
		})

		if err != nil {
			http.Error(w, "Failed to update timezone: "+err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleTestCamera(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var cam config.Camera
	if err := json.NewDecoder(r.Body).Decode(&cam); err != nil {
		http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}

	if s.testCamera == nil {
		http.Error(w, "Test not available", http.StatusServiceUnavailable)
		return
	}

	if cam.ONVIF != nil && cam.ONVIF.Endpoint != "" {
		cam.ONVIF.Endpoint = camera.NormalizeONVIFEndpoint(cam.ONVIF.Endpoint)
	}

	imageData, err := s.testCamera(cam)
	if err != nil {
		http.Error(w, "Test failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "image/jpeg")
	w.Write(imageData)
}

func (s *Server) handleTestUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var upload config.Upload
	if err := json.NewDecoder(r.Body).Decode(&upload); err != nil {
		http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}

	if s.testUpload == nil {
		http.Error(w, "Test not available", http.StatusServiceUnavailable)
		return
	}

	if err := s.testUpload(upload); err != nil {
		http.Error(w, "Upload test failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) handleTestAPIBootstrap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.testAPIBootstrap == nil {
		http.Error(w, "Test not available", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Key     string `json:"key"`
		BaseURL string `json:"base_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
		http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	result, err := s.testAPIBootstrap(body.Key, body.BaseURL)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "error", "error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "bootstrap": result})
}

func (s *Server) handleTestAPIHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.testAPIHealth == nil {
		http.Error(w, "Test not available", http.StatusServiceUnavailable)
		return
	}
	result, err := s.testAPIHealth()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "error", "error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "result": result})
}

func (s *Server) handleTestStationPoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.testStationPoll == nil {
		http.Error(w, "Test not available", http.StatusServiceUnavailable)
		return
	}
	var st config.Station
	if err := json.NewDecoder(r.Body).Decode(&st); err != nil {
		http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	result, err := s.testStationPoll(st)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "error", "error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "result": result})
}

func (s *Server) handleTestStationDiscover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.testStationDiscoverStream == nil {
		http.Error(w, "Discover not available", http.StatusServiceUnavailable)
		return
	}
	var body struct {
		Type   string `json:"type"`
		Subnet string `json:"subnet"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
		http.Error(w, "Invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	writeEvent := func(ev station.DiscoverEvent) {
		b, err := json.Marshal(ev)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}

	err := s.testStationDiscoverStream(ctx, body.Type, body.Subnet, writeEvent)
	if err != nil {
		writeEvent(station.DiscoverEvent{Type: "error", Message: err.Error()})
	}
}

func (s *Server) handleUploadSSHHostKeys(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	glob := s.configService.GetGlobal()
	probeTimeout := upload.SSHHostKeysProbeTimeout(glob.TimeoutConnectSeconds)
	configDir := s.configService.ConfigDir()
	knownHostsPath := s.configService.SSHKnownHostsPath()
	cameras := s.configService.ListCameras()

	var status []upload.SSHHostKeysEndpointStatus
	if r.Method == http.MethodGet {
		status = upload.CollectSSHHostKeysStatus(configDir, knownHostsPath, cameras, probeTimeout)
	} else {
		status = upload.RefreshSSHHostKeysStatus(configDir, knownHostsPath, cameras, probeTimeout)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"endpoints": status,
	})
}

// handleHealthz reports process and subsystem health. Returns 503 when unhealthy.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	status := s.buildHealthStatus()

	// Set HTTP status code based on health
	statusCode := http.StatusOK
	if status["status"] == "unhealthy" {
		statusCode = http.StatusServiceUnavailable
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	json.NewEncoder(w).Encode(status)
}

// handleReadyz reports process-level readiness. Returns 503 when the scheduler is not running.
// No authentication. For host watchdog and Docker health checks.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if s.getReadiness == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status": "unknown",
			"detail": "readiness not configured",
		})
		return
	}

	// Finish before Docker health timeout (5s) even under load.
	ok, reason, completed := runReadinessWithTimeout(4*time.Second, s.getReadiness)
	body := map[string]interface{}{
		"status":    "ready",
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	}
	if !completed || !ok {
		body["status"] = "not_ready"
		if reason != "" {
			body["reason"] = reason
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(body)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) buildHealthStatus() map[string]interface{} {
	// Start with basic health
	health := map[string]interface{}{
		"status":    "healthy",
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	}

	if s.getStatus != nil {
		var hi healthIndicators
		details := []string{}
		if status, ok := runWithTimeout(healthStatusCollectTimeout, s.getStatus); ok && status != nil {
			hi = extractHealthIndicators(status)
		} else if !ok {
			health["status"] = "degraded"
			details = append(details, "status collection timed out")
		} else {
			health["status"] = "degraded"
			details = append(details, "status unavailable")
		}

		if hi.orchestratorPresent && !hi.orchestratorRunning {
			health["status"] = "degraded"
			details = append(details, "orchestrator not running")
		}

		if hi.camerasTotal > 0 && hi.camerasActive == 0 {
			health["status"] = "degraded"
			details = append(details, "no enabled cameras")
		}

		if hi.queueHealth == "critical" {
			health["status"] = "degraded"
			details = append(details, "queue critical")
		}

		health["orchestrator_running"] = hi.orchestratorRunning
		health["cameras_active"] = hi.camerasActive
		health["cameras_total"] = hi.camerasTotal
		health["uploads_recent"] = hi.uploadsRecent
		health["queue_health"] = hi.queueHealth
		health["ntp_healthy"] = hi.ntpHealthy

		for _, d := range details {
			appendHealthDetail(health, d)
		}

		if hi.hostRecovery != nil {
			health["host_recovery"] = hi.hostRecovery
		}
	}

	if s.getReadiness != nil {
		ok, reason := s.getReadiness()
		if !ok {
			health["status"] = "unhealthy"
			appendHealthDetail(health, "not ready: "+reason)
		}
	}

	if hostRecovery, ok := health["host_recovery"].(map[string]interface{}); ok {
		if exhausted, _ := hostRecovery["exhausted"].(bool); exhausted {
			health["status"] = "unhealthy"
			if reason, _ := hostRecovery["reason"].(string); reason != "" {
				appendHealthDetail(health, "host auto-recovery exhausted: "+reason)
			} else {
				appendHealthDetail(health, "host auto-recovery exhausted (manual intervention required)")
			}
		}
	}

	return health
}

// appendHealthDetail adds a semicolon-separated detail string to the health response.
func appendHealthDetail(health map[string]interface{}, detail string) {
	if detail == "" {
		return
	}
	if prev, ok := health["details"].(string); ok && prev != "" {
		health["details"] = prev + "; " + detail
		return
	}
	health["details"] = detail
}

func (s *Server) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if !deploy.SelfUpdateEnabled() {
		s.log.Info("Update via web UI rejected: self-update disabled for this deployment")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]string{
			"status": "error",
			"error":  "Self-update is disabled. Pull and recreate the container with your orchestration tooling.",
		})
		return
	}

	s.log.Info("Update triggered via web UI")

	// Trigger update by creating a force-update trigger file at the mounted data volume
	// root (/data in the container; host /data/aviationwx on a supervised install). The supervisor checks
	// ${DATA_DIR}/trigger-update on the host.
	dataDir := paths.HostDataDir()
	updateTriggerFile := filepath.Join(dataDir, "trigger-update")

	// Write "force" to indicate we want to skip age checks
	if err := os.MkdirAll(dataDir, 0755); err != nil {
		s.log.Error("Failed to create update trigger directory", "error", err, "dir", dataDir)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{
			"status": "error",
			"error":  fmt.Sprintf("Failed to trigger update: %v", err),
		})
		return
	}
	if err := os.WriteFile(updateTriggerFile, []byte("force"), 0644); err != nil {
		s.log.Error("Failed to create update trigger file", "error", err, "path", updateTriggerFile)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{
			"status": "error",
			"error":  fmt.Sprintf("Failed to trigger update: %v", err),
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"status":  "ok",
		"message": "Update triggered successfully. The supervisor script will apply the update shortly.",
	})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	// Get tail parameter (default 100 lines)
	tail := 100
	if tailStr := r.URL.Query().Get("tail"); tailStr != "" {
		if n, err := fmt.Sscanf(tailStr, "%d", &tail); err == nil && n == 1 {
			if tail > 1000 {
				tail = 1000 // Cap at 1000 lines
			}
		}
	}

	// Get recent logs from the global buffer
	entries := logger.GetRecentLogs(tail)

	w.Header().Set("Content-Type", "text/plain")

	if len(entries) == 0 {
		fmt.Fprintf(w, "# No logs available yet\n")
		return
	}

	// Format and return logs
	for _, entry := range entries {
		fmt.Fprintln(w, logger.FormatEntry(entry))
	}
}

// Helper functions

func (s *Server) cameraToMap(cam config.Camera, timezone string) map[string]interface{} {
	result := map[string]interface{}{
		"id":                       cam.ID,
		"name":                     cam.Name,
		"type":                     cam.Type,
		"enabled":                  cam.Enabled,
		"snapshot_url":             cam.SnapshotURL,
		"capture_interval_seconds": cam.CaptureIntervalSeconds,
		"timezone":                 timezone,
	}

	if cam.Auth != nil {
		result["auth"] = cam.Auth
	}
	if cam.ONVIF != nil {
		result["onvif"] = cam.ONVIF
	}
	if cam.RTSP != nil {
		result["rtsp"] = cam.RTSP
	}
	if cam.Image != nil {
		result["image"] = cam.Image
	}
	if cam.Upload != nil {
		result["upload"] = cam.Upload
	}
	if cam.Queue != nil {
		result["queue"] = cam.Queue
	}

	// Add worker status if available
	if s.getWorkerStatus != nil {
		status := s.getWorkerStatus(cam.ID)
		for k, v := range status {
			result[k] = v
		}
	}

	return result
}
