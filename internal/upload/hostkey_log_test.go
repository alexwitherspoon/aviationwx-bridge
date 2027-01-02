package upload

import (
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
	"golang.org/x/crypto/ssh"
)

const pinRotationEvent = "ssh host key pin rotated"

// rotationTestSeq keeps every invocation of these tests on its own host. The
// log buffer is process-global and survives -count reruns, so a fixed host
// would see the previous iteration's events.
var rotationTestSeq atomic.Uint64

func uniqueRotationTestHost() string {
	return fmt.Sprintf("upload.log-rotate-%d.test", rotationTestSeq.Add(1))
}

// rotationEventsForLabel returns the rotation events logged for one label.
// The test below uses its own host (see uniqueRotationTestHost), so filtering
// by label keeps its events isolated from the other rotation tests in this
// package and from earlier -count iterations.
func rotationEventsForLabel(t *testing.T, label string) []logger.LogEntry {
	t.Helper()
	var out []logger.LogEntry
	for _, e := range logger.GetRecentLogs(1000) {
		if e.Message != pinRotationEvent {
			continue
		}
		if h, ok := e.Attrs["host"].(string); ok && h == label {
			out = append(out, e)
		}
	}
	return out
}

func TestHostKeyStore_logsPinRotation(t *testing.T) {
	host := uniqueRotationTestHost()
	dir, path := testHostKeyDir(t)
	store, err := newHostKeyStore(path, dir)
	if err != nil {
		t.Fatal(err)
	}
	// Stub the HTTPS roster sync so the first connect does not do real
	// DNS/network I/O. The rotation path reads the trusted roster from disk
	// (written by writeTrustedJSONForHost below), so the stub does not change
	// what this test asserts.
	store.syncHTTPS = func(string, string, int) error { return nil }
	key1 := testHostKey(t)
	key2 := testHostKey(t)
	label := knownHostLabel(host, 2222)
	cb := store.callback(host, 2222)

	if err := cb("ignored", nil, key1); err != nil {
		t.Fatalf("first connect: %v", err)
	}
	if events := rotationEventsForLabel(t, label); len(events) != 0 {
		t.Fatalf("TOFU should not log a rotation, got %d events", len(events))
	}

	writeTrustedJSONForHost(t, dir, host, 2222, ssh.FingerprintSHA256(key2))
	if err := cb("ignored", nil, key2); err != nil {
		t.Fatalf("trusted rotation: %v", err)
	}

	events := rotationEventsForLabel(t, label)
	if len(events) != 1 {
		t.Fatalf("got %d rotation events, want 1", len(events))
	}
	e := events[0]
	if e.Level != "WARN" {
		t.Fatalf("level = %q, want WARN", e.Level)
	}
	if got, want := e.Attrs["old_fingerprint"], ssh.FingerprintSHA256(key1); got != want {
		t.Fatalf("old_fingerprint = %v, want %v", got, want)
	}
	if got, want := e.Attrs["new_fingerprint"], ssh.FingerprintSHA256(key2); got != want {
		t.Fatalf("new_fingerprint = %v, want %v", got, want)
	}

	// Reconnecting with the same key must not re-log the rotation.
	if err := cb("ignored", nil, key2); err != nil {
		t.Fatalf("repeat connect: %v", err)
	}
	if events := rotationEventsForLabel(t, label); len(events) != 1 {
		t.Fatalf("got %d rotation events after repeat connect, want 1", len(events))
	}
}
