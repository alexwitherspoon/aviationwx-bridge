package bridgeapi

import (
	"fmt"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
)

// newErrorMapReporter builds a reporter for error-map tests. No server is
// needed: NoteError and eviction never touch the network.
func newErrorMapReporter(t *testing.T) *Reporter {
	t.Helper()
	svc := testConfigService(t, "awxb_abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKL", "https://127.0.0.1:1")
	return NewReporter(ReporterConfig{
		ConfigService: svc,
		Version:       "test",
		Log:           logger.Default(),
		Interval:      time.Hour,
	})
}

// The per-camera upload.no_attempts family scales with camera count: a
// bridge with many silent cameras must not evict its own signals. Pin the
// headroom: 50 distinct fingerprints all fit, nothing evicted. 50 is the
// core's acceptance limit, see maxErrorFingerprints.
func TestReporterErrorMapFitsHeadroomDistinctFingerprints(t *testing.T) {
	const headroom = 50
	r := newErrorMapReporter(t)

	for i := 0; i < headroom; i++ {
		r.NoteError(fmt.Sprintf("upload.no_attempts:cam%03d", i), "no upload attempt")
	}

	r.mu.Lock()
	n := len(r.errors)
	r.mu.Unlock()
	if n != headroom {
		t.Fatalf("map holds %d entries, want %d distinct fingerprints to fit", n, headroom)
	}
}

// On overflow the map evicts the least-used entry, not an arbitrary one: a
// fingerprint that keeps recurring must not be dropped in favor of a
// one-off. Ties break by fingerprint string so the same map always evicts
// the same entry.
func TestReporterEvictsLowestCountFirst(t *testing.T) {
	r := newErrorMapReporter(t)

	// Fill the map to the cap with singletons, keyed so string order
	// matches numeric order.
	for i := 0; i < maxErrorFingerprints; i++ {
		r.NoteError(fmt.Sprintf("fp:%03d", i), "one-off")
	}

	// Bump the first key so it is no longer a tie candidate.
	r.NoteError("fp:000", "recurring")
	r.NoteError("fp:000", "recurring")

	// One more new fingerprint forces an eviction. The victim must be a
	// count-1 entry, and among those ties the string-smallest.
	r.NoteError("new:signal", "fresh")

	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.errors["fp:001"]; ok {
		t.Error("fp:001 should have been evicted (lowest count, string-smallest tie)")
	}
	e, ok := r.errors["fp:000"]
	if !ok {
		t.Fatal("fp:000 (count 3) should have survived eviction")
	}
	if e.Count != 3 {
		t.Errorf("fp:000 count = %d, want 3", e.Count)
	}
	if _, ok := r.errors["new:signal"]; !ok {
		t.Error("new fingerprint should have been recorded")
	}
	if len(r.errors) != maxErrorFingerprints {
		t.Errorf("map holds %d entries, want %d", len(r.errors), maxErrorFingerprints)
	}
}
