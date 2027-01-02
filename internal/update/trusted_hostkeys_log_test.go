package update

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
)

const rosterChangeEvent = "trusted ssh roster updated"

// rosterTestSeq keeps every invocation of these tests on its own host. The
// log buffer is process-global and survives -count reruns, so a fixed host
// would see the previous iteration's events.
var rosterTestSeq atomic.Uint64

func uniqueRosterTestHost(prefix string) string {
	return fmt.Sprintf("%s-%d.test", prefix, rosterTestSeq.Add(1))
}

// rosterEventsForHost returns the roster change events logged for one host.
// Each test run uses its own host (see uniqueRosterTestHost), so filtering by
// host keeps one test's events isolated from the rest of the suite's and from
// earlier -count iterations.
func rosterEventsForHost(t *testing.T, host string) []logger.LogEntry {
	t.Helper()
	var out []logger.LogEntry
	for _, e := range logger.GetRecentLogs(1000) {
		if e.Message != rosterChangeEvent {
			continue
		}
		if h, ok := e.Attrs["host"].(string); ok && h == host {
			out = append(out, e)
		}
	}
	return out
}

func TestWriteTrustedHostKeys_logsSeededRoster(t *testing.T) {
	dir := t.TempDir()
	host := uniqueRosterTestHost("upload.log-seed")
	if err := writeTrustedHostKeysForEndpoint(dir, host, 2222, []string{"SHA256:aaa", "SHA256:bbb"}, "https-roster"); err != nil {
		t.Fatal(err)
	}
	events := rosterEventsForHost(t, host)
	if len(events) != 1 {
		t.Fatalf("got %d roster events, want 1", len(events))
	}
	e := events[0]
	if e.Level != "INFO" {
		t.Fatalf("level = %q, want INFO", e.Level)
	}
	added, _ := e.Attrs["added"].([]string)
	removed, _ := e.Attrs["removed"].([]string)
	if len(added) != 2 || added[0] != "SHA256:aaa" || added[1] != "SHA256:bbb" {
		t.Fatalf("added = %v, want [SHA256:aaa SHA256:bbb]", added)
	}
	if len(removed) != 0 {
		t.Fatalf("removed = %v, want empty", removed)
	}
	if e.Attrs["source"] != "https-roster" {
		t.Fatalf("source = %v, want https-roster", e.Attrs["source"])
	}
	if _, ok := e.Attrs["updated_at"].(time.Time); !ok {
		t.Fatalf("updated_at missing: %v", e.Attrs)
	}
}

func TestWriteTrustedHostKeys_silentWhenRosterUnchanged(t *testing.T) {
	dir := t.TempDir()
	host := uniqueRosterTestHost("upload.log-quiet")
	fps := []string{"SHA256:aaa", "SHA256:bbb"}
	if err := writeTrustedHostKeysForEndpoint(dir, host, 2222, fps, "https-roster"); err != nil {
		t.Fatal(err)
	}
	if err := writeTrustedHostKeysForEndpoint(dir, host, 2222, fps, "https-roster"); err != nil {
		t.Fatal(err)
	}
	if events := rosterEventsForHost(t, host); len(events) != 1 {
		t.Fatalf("got %d roster events for unchanged roster, want 1 (initial seed only)", len(events))
	}
}

func TestWriteTrustedHostKeys_logsAddedRemovedFingerprints(t *testing.T) {
	dir := t.TempDir()
	host := uniqueRosterTestHost("upload.log-diff")
	if err := writeTrustedHostKeysForEndpoint(dir, host, 2222, []string{"SHA256:aaa", "SHA256:bbb"}, "https-roster"); err != nil {
		t.Fatal(err)
	}
	if err := writeTrustedHostKeysForEndpoint(dir, host, 2222, []string{"SHA256:bbb", "SHA256:ccc"}, "https-roster"); err != nil {
		t.Fatal(err)
	}
	events := rosterEventsForHost(t, host)
	if len(events) != 2 {
		t.Fatalf("got %d roster events, want 2", len(events))
	}
	// Newest first: the second write is the diff event.
	e := events[0]
	added, _ := e.Attrs["added"].([]string)
	removed, _ := e.Attrs["removed"].([]string)
	if len(added) != 1 || added[0] != "SHA256:ccc" {
		t.Fatalf("added = %v, want [SHA256:ccc]", added)
	}
	if len(removed) != 1 || removed[0] != "SHA256:aaa" {
		t.Fatalf("removed = %v, want [SHA256:aaa]", removed)
	}
}
