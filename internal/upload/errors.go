package upload

import (
	"errors"
	"io/fs"
	"net"
	"strings"
)

// Stable upload failure classes. They are reported to the core as health
// report error fingerprints (upload.<class>), so renaming one changes what
// operators and dashboards see; add new classes, do not rename.
const (
	ErrClassHostKeyMismatch = "host_key_mismatch"
	ErrClassAuthFailed      = "auth_failed"
	ErrClassTimeout         = "timeout"
	ErrClassOther           = "other"
)

// ErrUploadDeadline is wrapped when an in-flight upload exceeds its
// size-based deadline. It classifies as a timeout by type, without string
// matching on the composed message.
var ErrUploadDeadline = errors.New("upload deadline exceeded")

// UploadFingerprint returns the health report error fingerprint for a class.
func UploadFingerprint(class string) string {
	return "upload." + class
}

// ClassifyUploadError maps an upload error to a stable failure class.
// Host-key rejection is checked before the auth markers: it is the class
// that most often gets misdiagnosed as a credential problem, so it must be
// named correctly even when wrapped.
func ClassifyUploadError(err error) string {
	if err == nil {
		return ErrClassOther
	}
	if errors.Is(err, ErrUploadDeadline) {
		return ErrClassTimeout
	}
	if isHostKeyError(err) {
		return ErrClassHostKeyMismatch
	}
	var nerr net.Error
	if errors.As(err, &nerr) && nerr.Timeout() {
		return ErrClassTimeout
	}
	if IsAuthErrorMessage(err) {
		return ErrClassAuthFailed
	}
	return ErrClassOther
}

// isHostKeyError matches the rejections this bridge's host-key callback
// produces ("ssh host key verification: ...", "ssh host key ... not in
// trusted upload roster", "ssh host key mismatch for ...") and x/crypto's
// generic "ssh: host key mismatch".
func isHostKeyError(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "ssh host key") || strings.Contains(s, "ssh: host key mismatch")
}

// IsAuthErrorMessage reports whether an error is a remote credential
// rejection: the SSH auth failure shape or a server-side auth denial. The
// markers are scoped to that context (issue #205): bare substrings used to
// match a local filesystem permission error or a host-key rejection whose
// label carries a 401x/403x port. The fail2ban backoff decision stays on
// this set, so the narrowing keeps credential-hammering protection on the
// texts a credential rejection actually produces.
func IsAuthErrorMessage(err error) bool {
	if err == nil {
		return false
	}
	// A local filesystem fault is never a credential problem, whatever the
	// text says: a queue-file permission error must not reach the auth
	// backoff or the auth_failed label.
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return false
	}
	// Host-key rejections are their own class: the classifier reports them
	// as host_key_mismatch and the backoff state must agree. Their
	// messages can carry a port whose digits match a status code.
	if isHostKeyError(err) {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "unable to authenticate") ||
		strings.Contains(s, "no successful auth") ||
		strings.Contains(s, "authentication failed") ||
		strings.Contains(s, "unauthorized") ||
		strings.Contains(s, "permission denied") ||
		strings.Contains(s, "access denied") ||
		strings.Contains(s, "login failed") ||
		strings.Contains(s, "login required") ||
		strings.Contains(s, "invalid credential")
}
