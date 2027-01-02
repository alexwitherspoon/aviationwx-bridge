package upload

import (
	"strings"
	"testing"
)

// TruncateMessage caps operator-visible messages at 200 runes. The console's
// per-camera failure reason and the health reporter's message both pass
// through it, so the cap cannot drift between the two.
func TestTruncateMessage(t *testing.T) {
	if got := TruncateMessage("short"); got != "short" {
		t.Fatalf("short input modified: %q", got)
	}

	exact := strings.Repeat("x", 200)
	if got := TruncateMessage(exact); got != exact {
		t.Fatalf("exactly-200-rune input modified: %d runes", len([]rune(got)))
	}

	long := strings.Repeat("x", 500)
	if got := TruncateMessage(long); len([]rune(got)) != 200 {
		t.Fatalf("truncated to %d runes, want 200", len([]rune(got)))
	}

	// The cap counts runes, not bytes: a multi-byte message keeps 200
	// characters even though that is well over 200 bytes.
	multi := strings.Repeat("é", 500)
	if got := TruncateMessage(multi); len([]rune(got)) != 200 {
		t.Fatalf("multi-byte truncated to %d runes, want 200", len([]rune(got)))
	}
}
