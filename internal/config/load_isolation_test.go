package config

// Target tests for issue #201: a config load failure must never write
// factory defaults over the config on disk, must isolate a bad sibling
// file instead of dropping the whole tree, and must leave unreadable
// files in place. These compile against the pre-fix API on purpose: they
// were run red against it before the fix landed.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// validGlobalFixture is a global.json that passes load validation with SNTP
// configured, so the SNTP-defaults persistence path never fires in these
// tests and any write to global.json is a clobber, not a legitimate save.
const validGlobalFixture = `{"version":2,"timezone":"UTC","sntp":{"enabled":true}}`

const goodCameraJSON = `{"id":"cam-good","name":"Good","type":"http","enabled":true}`

// badCameraJSON sorts before good.json so the pre-fix reload aborts before
// the healthy camera loads, which is the field failure the issue describes.
const badCameraJSON = `{"id": "cam-broken", "name":`

const goodStationJSON = `{"id":"station-good","name":"Good","type":"gill_ascii","host":"192.168.1.50:8023","enabled":true}`

const badStationJSON = `{"id":"station-broken","name":`

func writeBootFixture(t *testing.T, global string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "global.json"), []byte(global), 0600); err != nil {
		t.Fatal(err)
	}
	// Keys are relative to dir and already carry their subdirectory
	// ("cameras/x.json", "stations/x.json").
	for name, content := range files {
		full := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestBootLoadFailureDoesNotClobberGlobal: a corrupt camera file must not
// rewrite global.json with factory defaults. Pre-fix, the reload aborts on
// the bad file and NewService saves defaults over the real config.
func TestBootLoadFailureDoesNotClobberGlobal(t *testing.T) {
	dir := writeBootFixture(t, validGlobalFixture, map[string]string{
		"cameras/aaa-bad.json": badCameraJSON,
		"cameras/good.json":    goodCameraJSON,
	})

	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "global.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != validGlobalFixture {
		t.Errorf("global.json was rewritten after a load failure:\n got: %s\nwant: %s", raw, validGlobalFixture)
	}
	if cams := svc.ListCameras(); len(cams) != 1 || cams[0].ID != "cam-good" {
		t.Errorf("healthy camera did not survive the bad sibling: %+v", cams)
	}
}

// TestBootRejectsZeroValueGlobal: an empty JSON document ({}) is not a
// loadable config. It must be rejected in favor of in-memory defaults,
// without writing anything to disk.
func TestBootRejectsZeroValueGlobal(t *testing.T) {
	dir := t.TempDir()
	globalPath := filepath.Join(dir, "global.json")
	if err := os.WriteFile(globalPath, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "cameras"), 0755); err != nil {
		t.Fatal(err)
	}

	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}

	raw, err := os.ReadFile(globalPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{}` {
		t.Errorf("zero-value global was rewritten:\n got: %s\nwant: {}", raw)
	}
	// In-memory defaults, not the zero value that was on disk.
	g := svc.GetGlobal()
	if g.Timezone != "UTC" || g.WebConsole == nil || g.WebConsole.PasswordHash != defaultWebPasswordHash {
		t.Errorf("expected factory defaults in memory, got %+v", g)
	}
}

// TestCorruptGlobalBootsOnInMemoryDefaults: an unparseable global.json is
// left on disk untouched, the bridge runs on in-memory defaults, and the
// rest of the tree still loads.
func TestCorruptGlobalBootsOnInMemoryDefaults(t *testing.T) {
	dir := t.TempDir()
	globalPath := filepath.Join(dir, "global.json")
	corrupt := `{"version": 2, "timezone":`
	if err := os.WriteFile(globalPath, []byte(corrupt), 0600); err != nil {
		t.Fatal(err)
	}
	camDir := filepath.Join(dir, "cameras")
	if err := os.MkdirAll(camDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(camDir, "good.json"), []byte(goodCameraJSON), 0644); err != nil {
		t.Fatal(err)
	}

	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}

	raw, err := os.ReadFile(globalPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != corrupt {
		t.Errorf("corrupt global.json was rewritten:\n got: %s\nwant: %s", raw, corrupt)
	}
	g := svc.GetGlobal()
	if g.WebConsole == nil || g.WebConsole.PasswordHash != defaultWebPasswordHash {
		t.Error("expected factory defaults in memory after a corrupt global")
	}
	if cams := svc.ListCameras(); len(cams) != 1 || cams[0].ID != "cam-good" {
		t.Errorf("camera tree did not load behind a corrupt global: %+v", cams)
	}
}

// TestBadCameraFileQuarantinedWithBytesPreserved: a camera file whose bytes
// are present but invalid is quarantined under a .corrupt- name with its
// bytes preserved, and the rest of the tree loads.
func TestBadCameraFileQuarantinedWithBytesPreserved(t *testing.T) {
	dir := writeBootFixture(t, validGlobalFixture, map[string]string{
		"cameras/aaa-bad.json": badCameraJSON,
		"cameras/good.json":    goodCameraJSON,
	})

	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}

	if cams := svc.ListCameras(); len(cams) != 1 || cams[0].ID != "cam-good" {
		t.Errorf("healthy camera did not load: %+v", cams)
	}

	entries, err := os.ReadDir(filepath.Join(dir, "cameras"))
	if err != nil {
		t.Fatal(err)
	}
	var quarantined string
	for _, e := range entries {
		if strings.Contains(e.Name(), ".corrupt-") {
			quarantined = e.Name()
		}
	}
	if quarantined == "" {
		t.Fatalf("no .corrupt- quarantine file in cameras/: %v", entries)
	}
	if !strings.HasPrefix(quarantined, "aaa-bad.json.corrupt-") {
		t.Errorf("quarantine name %q does not preserve the original file name", quarantined)
	}
	data, err := os.ReadFile(filepath.Join(dir, "cameras", quarantined))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != badCameraJSON {
		t.Errorf("quarantined bytes not preserved:\n got: %s\nwant: %s", data, badCameraJSON)
	}
	// The quarantined file must not be picked up as a camera on the next load.
	if _, err := os.Stat(filepath.Join(dir, "cameras", "aaa-bad.json")); !os.IsNotExist(err) {
		t.Error("the corrupt file is still at its original path")
	}
}

// TestBadStationFileQuarantined: the same isolation applies to stations.
func TestBadStationFileQuarantined(t *testing.T) {
	dir := writeBootFixture(t, validGlobalFixture, map[string]string{
		"stations/aaa-bad.json": badStationJSON,
		"stations/good.json":    goodStationJSON,
	})

	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}

	sts := svc.ListStations()
	if len(sts) != 1 || sts[0].ID != "station-good" {
		t.Errorf("healthy station did not load: %+v", sts)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "stations"))
	if err != nil {
		t.Fatal(err)
	}
	var quarantined int
	for _, e := range entries {
		if strings.Contains(e.Name(), ".corrupt-") {
			quarantined++
		}
	}
	if quarantined != 1 {
		t.Errorf("expected one quarantined station file, found %d in %v", quarantined, entries)
	}
}

// TestUnreadableCameraEntryReportedNotQuarantined: an entry that cannot be
// read is reported and left in place, not quarantined. Its bytes may be
// fine; the fault is the read, not the content. A dangling symlink yields a
// read error (ENOENT) for any uid, including root, which bypasses the
// permission bits a chmod-based test would need.
func TestUnreadableCameraEntryReportedNotQuarantined(t *testing.T) {
	dir := writeBootFixture(t, validGlobalFixture, map[string]string{
		"cameras/good.json": goodCameraJSON,
	})
	weird := filepath.Join(dir, "cameras", "weird.json")
	// Point at a target that does not exist, so reading the link fails.
	if err := os.Symlink(filepath.Join(dir, "cameras", "does-not-exist.json"), weird); err != nil {
		t.Fatal(err)
	}

	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}

	if _, err := os.Lstat(weird); err != nil {
		t.Errorf("unreadable entry was moved or removed: %v", err)
	}
	if cams := svc.ListCameras(); len(cams) != 1 || cams[0].ID != "cam-good" {
		t.Errorf("camera tree did not load past the unreadable entry: %+v", cams)
	}
	problems := svc.ConfigProblems()
	if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "weird.json") {
		t.Errorf("unreadable entry was not reported: %v", problems)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "global.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != validGlobalFixture {
		t.Errorf("global.json was rewritten after a load failure:\n got: %s\nwant: %s", raw, validGlobalFixture)
	}
}

// TestFreshInstallWritesDefaults is a guard: the fresh-install path (no
// global.json) must still create the file with defaults. It passes today
// and must stay green through the redesign.
func TestFreshInstallWritesDefaults(t *testing.T) {
	dir := t.TempDir()

	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "global.json"))
	if err != nil {
		t.Fatalf("global.json was not created on a fresh install: %v", err)
	}
	var g GlobalSettings
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatalf("fresh global.json does not parse: %v", err)
	}
	if g.Version != 2 || g.Timezone != "UTC" {
		t.Errorf("unexpected fresh defaults: %+v", g)
	}
	if svc.GetGlobal().WebConsole == nil || svc.GetGlobal().WebConsole.PasswordHash != defaultWebPasswordHash {
		t.Error("fresh install does not carry the default console password hash")
	}
}

// Target tests for the problems API and the boot write check (issue #201).

// TestConfigProblemsSurfaceBootFaults: the problems list names the files
// the boot load could not use.
func TestConfigProblemsSurfaceBootFaults(t *testing.T) {
	dir := writeBootFixture(t, validGlobalFixture, map[string]string{
		"cameras/aaa-bad.json": badCameraJSON,
		"cameras/good.json":    goodCameraJSON,
	})

	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}

	problems := svc.ConfigProblems()
	if len(problems) == 0 {
		t.Fatal("a corrupt camera file recorded no problems")
	}
	joined := strings.Join(problems, "\n")
	if !strings.Contains(joined, "aaa-bad.json") {
		t.Errorf("problems do not name the corrupt file: %v", problems)
	}
}

// TestCleanBootHasNoProblems: a healthy tree records nothing.
func TestCleanBootHasNoProblems(t *testing.T) {
	dir := writeBootFixture(t, validGlobalFixture, map[string]string{
		"cameras/good.json": goodCameraJSON,
	})

	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}
	if problems := svc.ConfigProblems(); len(problems) != 0 {
		t.Errorf("clean boot recorded problems: %v", problems)
	}
}

// TestWriteCheckReportsUnwritableFile: the aggregation logic, driven by
// fake probes so it runs under any uid.
func TestWriteCheckReportsUnwritableFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "global.json"), []byte(validGlobalFixture), 0600); err != nil {
		t.Fatal(err)
	}

	fileProbe := func(path string) error {
		if strings.HasSuffix(path, "global.json") {
			return os.ErrPermission
		}
		return nil
	}
	dirProbe := func(string) error { return nil }

	problems, writable := checkConfigWritableWith(dir, fileProbe, dirProbe)
	if writable {
		t.Error("expected globalWritable=false when the file probe fails")
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "global.json") {
		t.Errorf("unexpected problems: %v", problems)
	}
}

// TestWriteCheckRealProbe exercises the real probes against a read-only
// file. Root bypasses file permissions, so this runs in CI (non-root) and
// skips in root containers.
func TestWriteCheckRealProbe(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses permission checks; exercised by CI as a non-root runner")
	}
	dir := writeBootFixture(t, validGlobalFixture, map[string]string{
		"cameras/good.json": goodCameraJSON,
	})
	globalPath := filepath.Join(dir, "global.json")
	if err := os.Chmod(globalPath, 0444); err != nil {
		t.Fatal(err)
	}

	problems, writable := checkConfigWritable(dir)
	if writable {
		t.Error("expected globalWritable=false for a 0444 global.json")
	}
	if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), "global.json") {
		t.Errorf("expected a problem naming global.json, got %v", problems)
	}
}

// TestSNTPDefaultsPersistedWhenWritable is a guard: a loaded global without
// SNTP still gets its defaults persisted when the file is writable.
func TestSNTPDefaultsPersistedWhenWritable(t *testing.T) {
	dir := t.TempDir()
	global := `{"version":2,"timezone":"UTC"}`
	if err := os.WriteFile(filepath.Join(dir, "global.json"), []byte(global), 0600); err != nil {
		t.Fatal(err)
	}

	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}
	if svc.GetGlobal().SNTP == nil {
		t.Fatal("SNTP defaults missing in memory")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "global.json"))
	if err != nil {
		t.Fatal(err)
	}
	var persisted GlobalSettings
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted.SNTP == nil {
		t.Error("SNTP defaults were not persisted to a writable global.json")
	}
}

// TestSNTPDefaultsNotPersistedWhenGlobalUnwritable: when the global file
// cannot be written, the SNTP defaults stay in memory, the fault is
// reported, and the disk file is untouched. Root bypasses permissions, so
// this runs in CI and skips in root containers.
func TestSNTPDefaultsNotPersistedWhenGlobalUnwritable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses permission checks; exercised by CI as a non-root runner")
	}
	dir := t.TempDir()
	global := `{"version":2,"timezone":"UTC"}`
	globalPath := filepath.Join(dir, "global.json")
	if err := os.WriteFile(globalPath, []byte(global), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(globalPath, 0444); err != nil {
		t.Fatal(err)
	}

	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}
	if svc.GetGlobal().SNTP == nil {
		t.Error("SNTP defaults missing in memory")
	}
	raw, err := os.ReadFile(globalPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != global {
		t.Errorf("unwritable global.json was written anyway:\n got: %s\nwant: %s", raw, global)
	}
	if problems := svc.ConfigProblems(); len(problems) == 0 {
		t.Error("unwritable global.json recorded no problems")
	}
}

// TestCameraAndStationSaveModesArePreserved is a guard for the atomic-save
// rewrite: camera files stay 0644, station files stay 0600, and no temp
// files are left behind.
func TestCameraAndStationSaveModesArePreserved(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}

	if _, err := svc.AddCamera(Camera{
		ID: "cam-mode", Name: "Mode", Type: "http", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddStation(Station{
		ID: "station-mode", Name: "Mode", Type: StationTypeGillASCII,
		Host: "192.168.1.50:8023", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	camInfo, err := os.Stat(filepath.Join(dir, "cameras", "cam-mode.json"))
	if err != nil {
		t.Fatal(err)
	}
	if camInfo.Mode().Perm() != 0644 {
		t.Errorf("camera file mode = %v, want 0644", camInfo.Mode().Perm())
	}
	stInfo, err := os.Stat(filepath.Join(dir, "stations", "station-mode.json"))
	if err != nil {
		t.Fatal(err)
	}
	if stInfo.Mode().Perm() != 0600 {
		t.Errorf("station file mode = %v, want 0600", stInfo.Mode().Perm())
	}
	for _, sub := range []string{"cameras", "stations"} {
		entries, err := os.ReadDir(filepath.Join(dir, sub))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".config-") {
				t.Errorf("temp file left behind in %s: %s", sub, e.Name())
			}
		}
	}
}
