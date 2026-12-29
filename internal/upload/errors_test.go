package upload

import (
	"errors"
	"fmt"
	"io/fs"
	"testing"
)

// timeoutErr implements net.Error with Timeout() true.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestClassifyUploadError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ErrClassOther},
		{"roster miss", fmt.Errorf("ssh host key %s not in trusted upload roster", "SHA256:abc"), ErrClassHostKeyMismatch},
		{"roster mismatch", errors.New("ssh host key mismatch for upload.aviationwx.org:2222 (got SHA256:a, want SHA256:b)"), ErrClassHostKeyMismatch},
		{"verification failure", errors.New("ssh host key verification: missing server key"), ErrClassHostKeyMismatch},
		{"wrapped roster mismatch", fmt.Errorf("ssh dial: %w", errors.New("ssh host key mismatch for upload.aviationwx.org:2222")), ErrClassHostKeyMismatch},
		{"x crypto generic mismatch", errors.New("ssh: host key mismatch"), ErrClassHostKeyMismatch},
		{"host key mismatch with 403x port", errors.New("ssh host key mismatch for [host]:4031 (got SHA256:a, want SHA256:b)"), ErrClassHostKeyMismatch},
		{"ssh auth failure", errors.New("ssh: unable to authenticate, no successful auth method was used"), ErrClassAuthFailed},
		{"401 unauthorized", errors.New("sftp: 401 unauthorized"), ErrClassAuthFailed},
		{"net timeout", timeoutErr{}, ErrClassTimeout},
		{"wrapped net timeout", fmt.Errorf("dial tcp: %w", timeoutErr{}), ErrClassTimeout},
		{"upload deadline", ErrUploadDeadline, ErrClassTimeout},
		{"wrapped upload deadline", fmt.Errorf("upload timeout after 5m0s: %w", ErrUploadDeadline), ErrClassTimeout},
		{"generic", errors.New("connection reset by peer"), ErrClassOther},
		{"local permission error", &fs.PathError{Op: "open", Path: "/var/bridge/queue/cam1.jpg", Err: errors.New("permission denied")}, ErrClassOther},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClassifyUploadError(tt.err); got != tt.want {
				t.Fatalf("ClassifyUploadError() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUploadFingerprint(t *testing.T) {
	if got := UploadFingerprint(ErrClassHostKeyMismatch); got != "upload.host_key_mismatch" {
		t.Fatalf("UploadFingerprint() = %q, want %q", got, "upload.host_key_mismatch")
	}
	if got := UploadFingerprint(ErrClassAuthFailed); got != "upload.auth_failed" {
		t.Fatalf("UploadFingerprint() = %q, want %q", got, "upload.auth_failed")
	}
}

func TestIsAuthErrorMessage(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"auth method", errors.New("ssh: unable to authenticate, no successful auth method was used"), true},
		{"401", errors.New("sftp: 401 unauthorized"), true},
		{"403", errors.New("sftp: 403 permission denied"), true},
		{"host key rejection is not auth", errors.New("ssh host key mismatch for upload.aviationwx.org:2222 (got SHA256:a, want SHA256:b)"), false},
		{"roster miss is not auth", fmt.Errorf("ssh host key %s not in trusted upload roster", "SHA256:abc"), false},
		{"generic", errors.New("connection reset by peer"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsAuthErrorMessage(tt.err); got != tt.want {
				t.Fatalf("IsAuthErrorMessage() = %v, want %v", got, tt.want)
			}
		})
	}
}

// Target tests for issue #205: the auth markers over-match. The first four
// cases are texts the pre-fix matcher called a credential rejection but are
// not; the last two are the real remote-auth shapes that must stay matched.
func TestIsAuthErrorMessage_NarrowedMarkers(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			"local file permission error",
			&fs.PathError{Op: "open", Path: "/var/bridge/queue/cam1.jpg", Err: errors.New("permission denied")},
			false,
		},
		{
			"local file permission error wrapped",
			fmt.Errorf("read image file: %w", &fs.PathError{Op: "open", Path: "/data/aviationwx/queue/cam1.jpg", Err: errors.New("permission denied")}),
			false,
		},
		{
			"host key rejection with 403x port",
			errors.New("ssh host key mismatch for [host]:4031 (got SHA256:a, want SHA256:b)"),
			false,
		},
		{
			"tcp refusal mentioning a 401x port",
			errors.New("dial tcp [::1]:4012: connect: connection refused"),
			false,
		},
		{
			"x crypto auth failure",
			errors.New("ssh: unable to authenticate, attempted methods [password], no supported methods remain"),
			true,
		},
		{
			"sftp operation denial",
			errors.New(`sftp: "Permission denied" (SSH_FX_PERMISSION_DENIED)`),
			true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsAuthErrorMessage(tt.err); got != tt.want {
				t.Fatalf("IsAuthErrorMessage() = %v, want %v (%s)", got, tt.want, tt.err)
			}
		})
	}
}
