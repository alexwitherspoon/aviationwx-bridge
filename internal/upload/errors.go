package upload

import (
	"errors"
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

// IsAuthErrorMessage reports whether an error message looks like a
// credential rejection. The markers are the set the upload worker has always
// used for fail2ban backoff; both must stay in lockstep.
func IsAuthErrorMessage(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "auth") ||
		strings.Contains(s, "401") ||
		strings.Contains(s, "403") ||
		strings.Contains(s, "login") ||
		strings.Contains(s, "credential") ||
		strings.Contains(s, "permission") ||
		strings.Contains(s, "access denied")
}
