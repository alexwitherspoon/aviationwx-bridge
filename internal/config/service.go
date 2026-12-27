package config

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/hardware"
	"golang.org/x/crypto/bcrypt"
)

// Service provides centralized config management with file-per-camera storage
// This eliminates shared mutable state and pointer synchronization issues
//
// Storage layout:
//
//	baseDir/
//	  global.json       - Bridge-wide settings (timezone, web console, api, etc.)
//	  cameras/
//	    cam1.json       - Individual camera configs
//	  stations/
//	    station1.json   - Individual weather station configs
//
// Design principles:
//   - Single source of truth (Service owns all config)
//   - No shared pointers (returns copies)
//   - Atomic operations (all updates transactional)
//   - Event-driven (non-blocking notifications)
type Service struct {
	baseDir string
	mu      sync.RWMutex

	// In-memory cache (immutable snapshots)
	global   *GlobalSettings
	cameras  map[string]*Camera  // Key: camera ID
	stations map[string]*Station // Key: station ID

	// loadProblems records what the boot-time load found on disk: corrupt,
	// quarantined, unreadable, or unwritable files. Fixed at boot; see
	// ConfigProblems.
	loadProblems []string

	// Event listeners (called asynchronously)
	listeners []func(event ConfigEvent)
}

// GlobalSettings holds bridge-wide configuration
type GlobalSettings struct {
	Version               int          `json:"version"`                           // Config version, current: 2
	Timezone              string       `json:"timezone,omitempty"`                // IANA timezone
	UpdateChannel         string       `json:"update_channel,omitempty"`          // Update channel: "latest" or "edge"
	MaxConcurrentUploads  int          `json:"max_concurrent_uploads,omitempty"`  // Max concurrent uploads (default: 2)
	MaxConcurrentCaptures int          `json:"max_concurrent_captures,omitempty"` // If unset: profiled default (see EffectiveMaxConcurrentCaptures)
	TimeoutConnectSeconds int          `json:"timeout_connect_seconds,omitempty"` // SFTP connect timeout (default: 60)
	TimeoutUploadSeconds  int          `json:"timeout_upload_seconds,omitempty"`  // SFTP upload timeout (default: 300)
	Global                *Global      `json:"global,omitempty"`                  // Global operational settings
	Queue                 *QueueGlobal `json:"queue,omitempty"`                   // Queue settings
	SNTP                  *SNTP        `json:"sntp,omitempty"`                    // Time sync settings
	WebConsole            *WebConsole  `json:"web_console,omitempty"`             // Web console settings
	API                   *APISettings `json:"api,omitempty"`                     // Optional HTTPS link to api.aviationwx.org
}

// ConfigEvent represents a configuration change
type ConfigEvent struct {
	Type      string // "camera_*", "station_*", "global_updated"
	CameraID  string // Set for camera events
	StationID string // Set for station events
}

// NewService creates a config service
func NewService(baseDir string) (*Service, error) {
	s := &Service{
		baseDir:   baseDir,
		cameras:   make(map[string]*Camera),
		stations:  make(map[string]*Station),
		listeners: []func(ConfigEvent){},
	}

	// Ensure directories exist
	if err := os.MkdirAll(filepath.Join(baseDir, "cameras"), 0755); err != nil {
		return nil, fmt.Errorf("create config directories: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(baseDir, "stations"), 0755); err != nil {
		return nil, fmt.Errorf("create stations directory: %w", err)
	}

	// Load existing config. A load failure must never write anything over
	// the config on disk: the bridge runs on in-memory defaults and reports
	// the fault (issue #201).
	var problems []string
	fresh := s.loadGlobal(&problems)
	if s.global == nil {
		// Corrupt, empty, or unreadable global.json: factory defaults,
		// in memory only.
		s.global = factoryGlobalSettings()
	}
	s.loadCameras(&problems)
	s.loadStations(&problems)
	s.loadProblems = problems

	if fresh {
		// First boot: create global.json with defaults. There is no user
		// data to protect here, and a config directory this broken cannot
		// serve, so a failure is fatal like the directory creation above.
		if err := s.saveGlobal(); err != nil {
			return nil, fmt.Errorf("create default global config: %w", err)
		}
	}

	// Report every config file the bridge user cannot write now, rather
	// than letting the first console save discover it (issue #201).
	writeProblems, globalWritable := checkConfigWritable(s.baseDir)
	s.loadProblems = append(s.loadProblems, writeProblems...)

	if s.global.SNTP == nil {
		// If SNTP wasn't configured, add defaults and persist them. The
		// persist is best-effort: an unwritable config is already reported
		// by the write check above, and a bridge that can still serve beats
		// one that exits in a boot loop.
		defaultSNTP := DefaultSNTP()
		s.global.SNTP = &defaultSNTP
		if globalWritable {
			if err := s.saveGlobal(); err != nil {
				s.loadProblems = append(s.loadProblems,
					fmt.Sprintf("could not persist SNTP defaults: %v", err))
			}
		}
	}

	return s, nil
}

// factoryGlobalSettings returns the built-in defaults: UTC, the latest
// channel, the default console credential, and default SNTP. Used for a
// fresh install (written to disk) and for a load failure (memory only).
func factoryGlobalSettings() *GlobalSettings {
	defaultSNTP := DefaultSNTP()
	return &GlobalSettings{
		Version:               2,
		Timezone:              "UTC",
		UpdateChannel:         "latest",
		MaxConcurrentUploads:  2,
		MaxConcurrentCaptures: 0, // omitted on disk (omitempty); profile each boot via EffectiveMaxConcurrentCaptures
		TimeoutConnectSeconds: 60,
		TimeoutUploadSeconds:  300,
		SNTP:                  &defaultSNTP,
		WebConsole: &WebConsole{
			Enabled:      true,
			Port:         1229,
			PasswordHash: defaultWebPasswordHash,
		},
	}
}

// EffectiveMaxConcurrentUploads returns the configured maximum concurrent uploads, or 2 if unset.
// Top-level MaxConcurrentUploads takes precedence over global.global.max_concurrent_uploads.
func EffectiveMaxConcurrentUploads(g GlobalSettings) int {
	n := g.MaxConcurrentUploads
	if n <= 0 && g.Global != nil {
		n = g.Global.MaxConcurrentUploads
	}
	if n > 0 {
		return n
	}
	return 2
}

// EffectiveMaxConcurrentCaptures returns the configured maximum concurrent capture jobs,
// or a profiled default when unset (RAM-based slots ~500 MB each, max 10; if max CPU
// frequency is below 2 GHz, also capped to about one concurrent capture per two logical CPUs).
//
// Hardware profiling is used only when both top-level and global.global max_concurrent_captures
// are unset (<= 0). Any positive configured value is returned unchanged.
// Top-level max_concurrent_captures takes precedence over global.global.
func EffectiveMaxConcurrentCaptures(g GlobalSettings) int {
	n := g.MaxConcurrentCaptures
	if n <= 0 && g.Global != nil {
		n = g.Global.MaxConcurrentCaptures
	}
	if n > 0 {
		return n
	}
	return hardware.DefaultMaxConcurrentCaptures()
}

// GetGlobal returns a copy of global config (thread-safe)
func (s *Service) GetGlobal() GlobalSettings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return *s.global
}

// UpdateGlobal updates global config atomically
func (s *Service) UpdateGlobal(fn func(*GlobalSettings) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Make a copy
	updated := *s.global

	// Let caller modify the copy
	if err := fn(&updated); err != nil {
		return err
	}
	if err := ValidateAPISettings(updated.API); err != nil {
		return err
	}

	// Save to disk atomically with a best-effort backup.
	path := filepath.Join(s.baseDir, "global.json")
	if _, err := os.Stat(path); err == nil {
		if err := copyFile(path, path+".bak"); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not backup global config: %v\n", err)
		}
	}
	data, err := json.MarshalIndent(updated, "", "  ")
	if err != nil {
		return err
	}
	if err := WriteFileAtomic(path, data); err != nil {
		return fmt.Errorf("write global config: %w", err)
	}

	// Update in-memory
	s.global = &updated

	// Notify listeners (async)
	s.notifyListeners(ConfigEvent{Type: "global_updated"})

	return nil
}

// GetCamera returns a copy of camera config (thread-safe)
func (s *Service) GetCamera(id string) (*Camera, error) {
	if err := ValidateCameraID(id); err != nil {
		return nil, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	cam, exists := s.cameras[id]
	if !exists {
		return nil, fmt.Errorf("camera not found: %s", id)
	}

	// Return a deep copy
	copy := *cam
	return &copy, nil
}

// ListCameras returns copies of all cameras (thread-safe)
func (s *Service) ListCameras() []Camera {
	s.mu.RLock()
	defer s.mu.RUnlock()

	cameras := make([]Camera, 0, len(s.cameras))
	for _, cam := range s.cameras {
		cameras = append(cameras, *cam)
	}

	// Sort cameras by ID for consistent ordering
	sort.Slice(cameras, func(i, j int) bool {
		return cameras[i].ID < cameras[j].ID
	})

	return cameras
}

// AddCamera adds a new camera atomically and returns the persisted camera (including the assigned ID).
func (s *Service) AddCamera(cam Camera) (Camera, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if strings.TrimSpace(cam.Name) == "" {
		return Camera{}, fmt.Errorf("camera name is required")
	}
	if cam.ID == "" {
		cam.ID = s.allocateUniqueCameraIDLocked(cam.Name)
	}
	if err := ValidateCameraID(cam.ID); err != nil {
		return Camera{}, err
	}
	if _, exists := s.cameras[cam.ID]; exists {
		return Camera{}, fmt.Errorf("camera already exists: %s", cam.ID)
	}

	if cam.Upload != nil {
		if err := s.checkDuplicateUpload("", cam.Upload); err != nil {
			return Camera{}, err
		}
	}

	// Save to disk first (fail-safe)
	if err := s.saveCameraFile(cam); err != nil {
		return Camera{}, err
	}

	// Update in-memory
	copy := cam
	s.cameras[cam.ID] = &copy

	// Notify listeners (async)
	s.notifyListeners(ConfigEvent{Type: "camera_added", CameraID: cam.ID})

	return cam, nil
}

// UpdateCamera updates an existing camera atomically
func (s *Service) UpdateCamera(id string, fn func(*Camera) error) error {
	if err := ValidateCameraID(id); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cam, exists := s.cameras[id]
	if !exists {
		return fmt.Errorf("camera not found: %s", id)
	}

	// Make a copy
	updated := *cam

	// Let caller modify the copy
	if err := fn(&updated); err != nil {
		return err
	}

	// Ensure ID doesn't change
	updated.ID = id

	if updated.Upload != nil {
		if err := s.checkDuplicateUpload(id, updated.Upload); err != nil {
			return err
		}
	}

	// Save to disk first (fail-safe)
	if err := s.saveCameraFile(updated); err != nil {
		return err
	}

	// Update in-memory
	s.cameras[id] = &updated

	// Notify listeners (async)
	s.notifyListeners(ConfigEvent{Type: "camera_updated", CameraID: id})

	return nil
}

// DeleteCamera removes a camera atomically
func (s *Service) DeleteCamera(id string) error {
	if err := ValidateCameraID(id); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.cameras[id]; !exists {
		return fmt.Errorf("camera not found: %s", id)
	}

	path, err := CameraConfigPath(s.baseDir, id)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete camera file: %w", err)
	}

	// Update in-memory
	delete(s.cameras, id)

	// Notify listeners (async)
	s.notifyListeners(ConfigEvent{Type: "camera_deleted", CameraID: id})

	return nil
}

// Subscribe registers a listener for config changes
// Listeners are called asynchronously (non-blocking)
func (s *Service) Subscribe(fn func(ConfigEvent)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listeners = append(s.listeners, fn)
}

// ConfigDir returns the bridge configuration directory.
func (s *Service) ConfigDir() string {
	return s.baseDir
}

// SSHKnownHostsPath returns the path to the SSH known_hosts file for upload connections.
func (s *Service) SSHKnownHostsPath() string {
	return filepath.Join(s.baseDir, "ssh_known_hosts")
}

// webConsoleUsername returns the web console username with the default fallback.
func webConsoleUsername(wc *WebConsole) string {
	if wc == nil || wc.Username == "" {
		return "admin"
	}
	return wc.Username
}

// webConsolePassword returns the web console password with the default fallback (used by
// the legacy plaintext verification path and GetWebPassword; a hashed password is
// verified via webPasswordMatches, not here).
func webConsolePassword(wc *WebConsole) string {
	if wc == nil || wc.Password == "" {
		return "aviationwx"
	}
	return wc.Password
}

// GetWebUsername returns the web console username
func (s *Service) GetWebUsername() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return webConsoleUsername(s.global.WebConsole)
}

// GetWebPassword returns the web console password
func (s *Service) GetWebPassword() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return webConsolePassword(s.global.WebConsole)
}

// defaultWebPasswordHash is the bcrypt hash of the default console password, computed once
// so a fresh install never stores the plaintext default on disk.
var defaultWebPasswordHash = func() string {
	h, err := bcrypt.GenerateFromPassword([]byte("aviationwx"), bcrypt.DefaultCost)
	if err != nil {
		return "" // auth falls back to the default value
	}
	return string(h)
}()

// webPasswordSet reports whether a web console password is configured (hashed or legacy).
func webPasswordSet(wc *WebConsole) bool {
	return wc != nil && (wc.PasswordHash != "" || wc.Password != "")
}

// webPasswordMatches verifies a submitted password against the stored hash, falling
// back to the legacy plaintext value so existing configs keep working during migration.
func webPasswordMatches(wc *WebConsole, password string) bool {
	if wc != nil && wc.PasswordHash != "" {
		return bcrypt.CompareHashAndPassword([]byte(wc.PasswordHash), []byte(password)) == nil
	}
	return subtle.ConstantTimeCompare([]byte(password), []byte(webConsolePassword(wc))) == 1
}

// WebPasswordSet reports whether a web console password is configured.
func (s *Service) WebPasswordSet() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return webPasswordSet(s.global.WebConsole)
}

// VerifyWebCredentials reports whether the submitted username and password match the
// current web console credentials, from one snapshot and verifying the password
// against its stored hash.
func (s *Service) VerifyWebCredentials(username, password string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if subtle.ConstantTimeCompare([]byte(username), []byte(webConsoleUsername(s.global.WebConsole))) != 1 {
		return false
	}
	return webPasswordMatches(s.global.WebConsole, password)
}

// PasswordIsDefault reports whether the console password is still the shipped default
// ("aviationwx"), so the console can force the operator to change it on first use.
func (s *Service) PasswordIsDefault() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return webPasswordMatches(s.global.WebConsole, "aviationwx")
}

// GetWebPort returns the web console port
func (s *Service) GetWebPort() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.global.WebConsole == nil || s.global.WebConsole.Port == 0 {
		return 1229
	}
	return s.global.WebConsole.Port
}

// loadGlobal reads global.json. It returns true when the file does not
// exist (a fresh install). A file that is unreadable, unparseable, or a
// zero-value document is reported as a problem and leaves s.global nil so
// the caller can fall back to in-memory defaults; it is never rewritten.
func (s *Service) loadGlobal(problems *[]string) bool {
	globalPath := filepath.Join(s.baseDir, "global.json")
	data, err := os.ReadFile(globalPath)
	if err != nil {
		if os.IsNotExist(err) {
			return true
		}
		*problems = append(*problems, fmt.Sprintf("global.json: %v", err))
		return false
	}

	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		*problems = append(*problems, fmt.Sprintf("global.json: parse failed: %v", err))
		return false
	}
	// A zero-value document ({} or null) parses into a struct full of zero
	// values and would boot the bridge with the default credential and no
	// API link. Reject it instead of loading it.
	if len(doc) == 0 {
		*problems = append(*problems, "global.json: zero-value config document; refusing to load it")
		return false
	}

	var global GlobalSettings
	if err := json.Unmarshal(data, &global); err != nil {
		*problems = append(*problems, fmt.Sprintf("global.json: parse failed: %v", err))
		return false
	}
	s.global = &global
	return false
}

// loadCameras reads every camera file. A file whose bytes are present but
// invalid is quarantined aside with its bytes preserved; a file that cannot
// be read is reported and left in place. One bad file never drops the rest
// of the tree (issue #201).
func (s *Service) loadCameras(problems *[]string) {
	camerasDir := filepath.Join(s.baseDir, "cameras")
	entries, err := os.ReadDir(camerasDir)
	if err != nil {
		if !os.IsNotExist(err) {
			*problems = append(*problems, fmt.Sprintf("cameras/: %v", err))
		}
		// A missing cameras dir is fine; stations still load.
		return
	}

	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}

		camPath := filepath.Join(camerasDir, entry.Name())
		data, err := os.ReadFile(camPath)
		if err != nil {
			// Unreadable, not invalid: the bytes may be fine and the file
			// may not be ours to move. Report and skip.
			*problems = append(*problems, fmt.Sprintf("camera file %s: %v", entry.Name(), err))
			continue
		}

		var cam Camera
		if err := json.Unmarshal(data, &cam); err != nil {
			quarantineBadFile(problems, camerasDir, entry.Name(), err)
			continue
		}

		// Normalize upload config for backward compatibility
		NormalizeUploadConfig(cam.Upload)

		if err := ValidateCameraID(cam.ID); err != nil {
			quarantineBadFile(problems, camerasDir, entry.Name(), err)
			continue
		}
		if _, err := CameraConfigPath(s.baseDir, cam.ID); err != nil {
			quarantineBadFile(problems, camerasDir, entry.Name(), err)
			continue
		}

		s.cameras[cam.ID] = &cam
	}
}

// quarantineBadFile moves a config file whose bytes are readable but fail
// parse or validation aside, preserving them under a .corrupt- name for
// forensics, and records the problem. A failed rename (read-only directory)
// is itself the problem: the file stays in place and is skipped.
func quarantineBadFile(problems *[]string, dir, name string, cause error) {
	stamp := time.Now().UTC().Format("20060102-150405")
	dest := filepath.Join(dir, name+".corrupt-"+stamp)
	if err := os.Rename(filepath.Join(dir, name), dest); err != nil {
		*problems = append(*problems, fmt.Sprintf("%s: invalid (%v); quarantine failed: %v", name, cause, err))
		return
	}
	*problems = append(*problems, fmt.Sprintf("%s: invalid (%v); quarantined as %s", name, cause, filepath.Base(dest)))
}

// ConfigProblems returns the boot-time config load problems: files that
// were corrupt, quarantined, unreadable, or not writable, and any global
// that could not be loaded. Empty when the config loaded clean. The list
// is fixed at boot: a later console save does not clear it, because it
// describes what this boot found on disk.
func (s *Service) ConfigProblems() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string(nil), s.loadProblems...)
}

// probeFileWritable reports whether path can be opened for writing.
func probeFileWritable(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return f.Close()
}

// probeDirWritable reports whether files can be created in dir, which is
// what the atomic save path (temp file plus rename) needs.
func probeDirWritable(dir string) error {
	tmp, err := os.CreateTemp(dir, ".config-wprobe-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	return os.Remove(name)
}

// checkConfigWritable probes every config file and directory for write
// access at boot. A file the bridge user cannot write is a loud problem
// now, not a surprise at the first console save (issue #201). It also
// reports whether global.json (or the config directory, when the file does
// not exist yet) is writable, so best-effort boot saves can be skipped
// instead of failing.
func checkConfigWritable(baseDir string) ([]string, bool) {
	return checkConfigWritableWith(baseDir, probeFileWritable, probeDirWritable)
}

func checkConfigWritableWith(baseDir string, fileProbe, dirProbe func(string) error) ([]string, bool) {
	var problems []string

	globalPath := filepath.Join(baseDir, "global.json")
	globalWritable := true
	if _, err := os.Stat(globalPath); err == nil {
		if err := fileProbe(globalPath); err != nil {
			problems = append(problems, fmt.Sprintf("global.json: not writable: %v", err))
			globalWritable = false
		}
	} else if err := dirProbe(baseDir); err != nil {
		problems = append(problems, fmt.Sprintf("config directory: not writable: %v", err))
		globalWritable = false
	}

	for _, sub := range []string{"cameras", "stations"} {
		dir := filepath.Join(baseDir, sub)
		if err := dirProbe(dir); err != nil {
			problems = append(problems, fmt.Sprintf("%s/: not writable: %v", sub, err))
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue // the load path already reported an unreadable directory
		}
		for _, entry := range entries {
			if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
				continue
			}
			if err := fileProbe(filepath.Join(dir, entry.Name())); err != nil {
				problems = append(problems, fmt.Sprintf("%s/%s: not writable: %v", sub, entry.Name(), err))
			}
		}
	}

	return problems, globalWritable
}

// WriteFileAtomic writes data to path atomically: it writes to a same-directory temp
// file, syncs it, then renames over the destination, so a failed or partial write can
// never leave a truncated file at path (see CODE_STYLE.md "Atomic writes").
func WriteFileAtomic(path string, data []byte) error {
	return writeFileAtomicMode(path, data, 0600)
}

func writeFileAtomicMode(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once renamed
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

// saveGlobal saves global config to disk (caller must hold lock)
func (s *Service) saveGlobal() error {
	path := filepath.Join(s.baseDir, "global.json")

	// Backup existing file before overwriting
	if _, err := os.Stat(path); err == nil {
		backupPath := path + ".bak"
		if err := copyFile(path, backupPath); err != nil {
			// Log warning but don't fail - backup is best-effort
			fmt.Fprintf(os.Stderr, "Warning: could not backup global config: %v\n", err)
		}
	}

	data, err := json.MarshalIndent(s.global, "", "  ")
	if err != nil {
		return err
	}

	// Write with proper permissions (0600 = owner read/write; holds API key + console password)
	if err := WriteFileAtomic(path, data); err != nil {
		return fmt.Errorf("write global config: %w", err)
	}

	// Ensure parent directory has correct permissions
	if err := os.Chmod(s.baseDir, 0755); err != nil {
		// Don't fail on chmod error, just log
		fmt.Fprintf(os.Stderr, "Warning: could not set directory permissions: %v\n", err)
	}

	return nil
}

// saveCameraFile saves a camera config to disk (caller must hold lock)
func (s *Service) saveCameraFile(cam Camera) error {
	path, err := CameraConfigPath(s.baseDir, cam.ID)
	if err != nil {
		return err
	}

	// Backup existing file before overwriting
	if _, err := os.Stat(path); err == nil {
		backupPath := path + ".bak"
		if err := copyFile(path, backupPath); err != nil {
			// Log warning but don't fail - backup is best-effort
			fmt.Fprintf(os.Stderr, "Warning: could not backup camera config: %v\n", err)
		}
	}

	data, err := json.MarshalIndent(cam, "", "  ")
	if err != nil {
		return err
	}

	// Write with proper permissions (0644 = rw-r--r--)
	if err := writeFileAtomicMode(path, data, 0644); err != nil {
		return fmt.Errorf("write camera config: %w", err)
	}

	// Ensure cameras directory has correct permissions
	camerasDir := filepath.Join(s.baseDir, "cameras")
	if err := os.Chmod(camerasDir, 0755); err != nil {
		// Don't fail on chmod error
		fmt.Fprintf(os.Stderr, "Warning: could not set cameras directory permissions: %v\n", err)
	}

	return nil
}

// notifyListeners calls all registered listeners (caller must hold lock)
func (s *Service) notifyListeners(event ConfigEvent) {
	for _, fn := range s.listeners {
		// Call async to avoid blocking the caller
		go fn(event)
	}
}

// copyFile creates a backup copy of a file
func copyFile(src, dst string) error {
	sourceFile, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer func() {
		if err := sourceFile.Close(); err != nil {
			return
		}
	}()

	destFile, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("create destination: %w", err)
	}
	defer func() {
		if err := destFile.Close(); err != nil {
			return
		}
	}()

	// OpenFile applies the mode only on create; tighten a pre-existing backup.
	if err := os.Chmod(dst, 0600); err != nil {
		return fmt.Errorf("set destination permissions: %w", err)
	}

	if _, err := io.Copy(destFile, sourceFile); err != nil {
		return fmt.Errorf("copy data: %w", err)
	}

	// Sync to ensure data is written to disk
	if err := destFile.Sync(); err != nil {
		return fmt.Errorf("sync destination: %w", err)
	}

	return nil
}
