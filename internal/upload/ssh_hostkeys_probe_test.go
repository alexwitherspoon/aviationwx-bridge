package upload

// Issue #247: ProbeSSHHostKeyFingerprint dials with ssh.Dial, whose
// ClientConfig.Timeout bounds only the TCP connect. A server that accepts
// the connection and then stalls the SSH handshake blocks the probe forever,
// because the aborting HostKeyCallback only fires once the server presents a
// key. The Settings host-key page calls this per roster endpoint, so one
// wedged endpoint hangs its request handler. The fix bounds the handshake the
// same way #209 bounded the upload dial: net.DialTimeout for the TCP leg, then
// a deadline on the conn across NewClientConn. These tests pin both halves: a
// stalled handshake returns within the bound, and a live server still reads the
// fingerprint.

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// startSilentListener accepts TCP connections and then never speaks: the
// accepted conns are held open so the client waits forever on the SSH banner
// and key exchange. That is the stall shape from issue #247.
func startSilentListener(t *testing.T) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range held {
			_ = c.Close()
		}
		mu.Unlock()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return // listener closed at cleanup
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
			// Deliberately never write or close: the stall is the fixture.
		}
	}()
	return hostPortOf(t, ln.Addr().String())
}

// startHostKeyServer runs a minimal SSH server that presents a host key and
// nothing else. The probe reads the key and aborts before auth, so the server
// needs no password callback and no subsystem. It returns the listen address
// and the server public key so the test can check the fingerprint.
func startHostKeyServer(t *testing.T) (string, int, ssh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return // listener closed at cleanup
			}
			go serveHostKeyConn(conn, signer)
		}
	}()
	host, port := hostPortOf(t, ln.Addr().String())
	return host, port, signer.PublicKey()
}

func serveHostKeyConn(conn net.Conn, signer ssh.Signer) {
	serverConfig := &ssh.ServerConfig{
		// The probe reads the host key and aborts before authenticating, so
		// the server never exercises auth. NoClientAuth satisfies the
		// server's requirement for at least one configured auth method;
		// without it NewServerConn fails before the handshake starts.
		NoClientAuth: true,
	}
	serverConfig.AddHostKey(signer)
	// NewServerConn sends the host key during the handshake, which is all the
	// probe needs. The probe aborts right after reading it, so the server-side
	// handshake ends when the client disconnects; there is nothing to serve.
	_, chans, reqs, err := ssh.NewServerConn(conn, serverConfig)
	if err != nil {
		_ = conn.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	for range chans {
	}
}

// callProbeWithin runs the probe and fails the test if it has not returned
// after bound. The bound is many multiples of the probe timeout, so a healthy
// return is never a flake; the pre-fix hang is the only thing it catches.
func callProbeWithin(t *testing.T, host string, port int, timeout, bound time.Duration) (string, error) {
	t.Helper()
	type result struct {
		fp  string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		fp, err := ProbeSSHHostKeyFingerprint(host, port, timeout)
		ch <- result{fp, err}
	}()
	select {
	case r := <-ch:
		return r.fp, r.err
	case <-time.After(bound):
		t.Fatalf("fingerprint probe did not return within %v: the stalled handshake wedged it", bound)
		return "", nil
	}
}

func hostPortOf(t *testing.T, addr string) (string, int) {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

// TestFingerprintProbeBoundsStalledHandshake is the acceptance test for #247:
// a server that accepts the TCP connection and then stalls the SSH handshake
// must not wedge the probe. It returns with an error near the probe timeout
// instead of blocking forever. Pre-fix the probe hangs, because ClientConfig
// .Timeout only bounds the TCP connect and the abort callback never fires.
func TestFingerprintProbeBoundsStalledHandshake(t *testing.T) {
	host, port := startSilentListener(t)

	probeTimeout := 2 * time.Second
	start := time.Now()
	fp, err := callProbeWithin(t, host, port, probeTimeout, 15*time.Second)
	elapsed := time.Since(start)

	if fp != "" {
		t.Errorf("fingerprint = %q, want empty from a server that never presented a key", fp)
	}
	if err == nil {
		t.Error("probe succeeded against a server that never completed the handshake")
	}
	if elapsed > probeTimeout+5*time.Second {
		t.Errorf("probe returned after %v; want near the %v probe timeout", elapsed, probeTimeout)
	}
	t.Logf("probe returned after %v: %v", elapsed, err)
}

// TestFingerprintProbeReadsLiveServerFingerprint guards the success path: a
// server that actually speaks still yields the fingerprint, and it matches the
// server key. The stalled test only proves errors come back, not that a working
// server still works through the new bounded dial.
func TestFingerprintProbeReadsLiveServerFingerprint(t *testing.T) {
	host, port, pub := startHostKeyServer(t)

	fp, err := ProbeSSHHostKeyFingerprint(host, port, 5*time.Second)
	if err != nil {
		t.Fatalf("probe against a live SSH server failed: %v", err)
	}
	if want := ssh.FingerprintSHA256(pub); fp != want {
		t.Errorf("fingerprint = %q, want %q", fp, want)
	}
}
