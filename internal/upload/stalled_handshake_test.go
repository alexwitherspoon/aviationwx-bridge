package upload

// Target tests for issue #209: a server that accepts the TCP connection
// and then stalls the SSH handshake used to wedge dial() forever, and
// with it the upload worker's probe loop (TestConnection holds the client
// mutex across the whole dial, and the coordinator calls it synchronously
// in its run loop). The fix bounds everything past the TCP connect: key
// exchange, auth, and the SFTP subsystem open. These tests pin both
// halves: a stalled handshake returns within the bound, and a live
// server still completes a full dial, probe, and upload.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const stalledTestUser = "probeuser"
const stalledTestPass = "probecreds"

// startStalledListener accepts TCP connections and then never speaks: the
// accepted conns are held open so the client waits forever on the SSH
// banner and key exchange. That is the exact stall shape from issue #209.
func startStalledListener(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	done := make(chan struct{})
	t.Cleanup(func() {
		close(done)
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
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
			// Deliberately never write or close: the stall is the fixture.
		}
	}()
	return ln.Addr().String()
}

// stalledTestConfig points a client at addr with a 1s connect timeout and
// a fresh (empty, TOFU) known_hosts store.
func stalledTestConfig(t *testing.T, addr string) Config {
	t.Helper()
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	return Config{
		Host:                  "127.0.0.1",
		Port:                  port,
		Username:              stalledTestUser,
		Password:              stalledTestPass,
		TimeoutConnectSeconds: 1,
		KnownHostsPath:        filepath.Join(dir, "ssh_known_hosts"),
	}
}

// requireReturnsWithin runs fn and fails the test if it has not returned
// after bound. The bound is many multiples of the 1s connect timeout, so a
// healthy return is never a flake; the pre-fix hang is the only thing it
// catches.
func requireReturnsWithin(t *testing.T, bound time.Duration, fn func() error) error {
	t.Helper()
	errCh := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				errCh <- fmt.Errorf("panic: %v", r)
			}
		}()
		errCh <- fn()
	}()
	select {
	case err := <-errCh:
		return err
	case <-time.After(bound):
		t.Fatalf("call did not return within %v: the handshake stall wedged it", bound)
		return nil
	}
}

// TestProbeReturnsWhenHandshakeStalls: the coordinator calls TestConnection
// synchronously in its run loop, so a probe that never returns stops every
// camera's uploads and checks. It must come back with an error near the
// connect timeout instead.
func TestProbeReturnsWhenHandshakeStalls(t *testing.T) {
	cfg := stalledTestConfig(t, startStalledListener(t))
	client, err := NewSFTPClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	err = requireReturnsWithin(t, 20*time.Second, client.TestConnection)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("probe succeeded against a server that never completed the handshake")
	}
	if elapsed > 10*time.Second {
		t.Errorf("probe returned after %v; want near the %ds connect timeout", elapsed, cfg.TimeoutConnectSeconds)
	}
	t.Logf("probe returned after %v: %v", elapsed, err)
}

// TestUploadReturnsWhenHandshakeStalls: the upload path's own mitigation
// (the scheduler's deadline plus Interrupt) cannot abort a stalled dial:
// activeSSH is only stored once dial returns, so Interrupt is a no-op
// while the handshake is stalled and the pool goroutine stays stuck. A
// bounded dial is what releases it.
func TestUploadReturnsWhenHandshakeStalls(t *testing.T) {
	cfg := stalledTestConfig(t, startStalledListener(t))
	client, err := NewSFTPClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	err = requireReturnsWithin(t, 20*time.Second, func() error {
		return client.Upload("cam1/frame.jpg", []byte("not-really-an-image"))
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("upload succeeded against a server that never completed the handshake")
	}
	if elapsed > 10*time.Second {
		t.Errorf("upload returned after %v; want near the %ds connect timeout", elapsed, cfg.TimeoutConnectSeconds)
	}
	t.Logf("upload returned after %v: %v", elapsed, err)
}

// startSSHTestServer runs a minimal SSH server on a loopback port: each
// connection authenticates with any password, and any channel that asks
// for the "sftp" subsystem is served by pkg/sftp's server. It keeps the
// success path of dial honest: the stalled tests only prove errors come
// back, not that a working server still works.
func startSSHTestServer(t *testing.T) string {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	serverConfig := &ssh.ServerConfig{
		PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
			return nil, nil // any password; the fixture is about liveness, not auth
		},
	}
	serverConfig.AddHostKey(signer)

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
			go serveSSHTestConn(conn, serverConfig)
		}
	}()

	return ln.Addr().String()
}

func serveSSHTestConn(conn net.Conn, serverConfig *ssh.ServerConfig) {
	_, newChans, globalReqs, err := ssh.NewServerConn(conn, serverConfig)
	if err != nil {
		_ = conn.Close()
		return
	}
	go ssh.DiscardRequests(globalReqs)
	for nc := range newChans {
		ch, requests, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			defer ch.Close()
			for req := range requests {
				if req.Type == "subsystem" && len(req.Payload) >= 4 && string(req.Payload[4:]) == "sftp" {
					if err := req.Reply(true, nil); err != nil {
						return
					}
					srv, err := sftp.NewServer(ch)
					if err != nil {
						return
					}
					_ = srv.Serve()
					return
				}
				_ = req.Reply(false, nil)
			}
		}()
	}
}

// TestProbeAgainstLiveServerSucceeds guards the success path of dial: a
// full handshake, auth, and SFTP session against a server that actually
// speaks. The second probe pins that the first dial leaves nothing broken
// behind (host key store, session cleanup).
func TestProbeAgainstLiveServerSucceeds(t *testing.T) {
	cfg := stalledTestConfig(t, startSSHTestServer(t))
	cfg.TimeoutConnectSeconds = 5
	client, err := NewSFTPClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	if err := client.TestConnection(); err != nil {
		t.Fatalf("probe against a live SSH server failed: %v", err)
	}
	if err := client.TestConnection(); err != nil {
		t.Fatalf("second probe against a live SSH server failed: %v", err)
	}
}

// TestUploadAgainstLiveServerSucceeds guards the full upload path through
// the new dial, including that the connect deadline is cleared once the
// session is established: the file write and rename run after dial
// returns. BasePath is absolute, so the server resolves the upload against
// the OS root and the test never touches the process working directory.
func TestUploadAgainstLiveServerSucceeds(t *testing.T) {
	base := t.TempDir()

	cfg := stalledTestConfig(t, startSSHTestServer(t))
	cfg.TimeoutConnectSeconds = 5
	cfg.BasePath = base
	client, err := NewSFTPClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	data := []byte("frame-bytes")
	if err := client.Upload("cam1/frame.jpg", data); err != nil {
		t.Fatalf("upload against a live SSH server failed: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(base, "cam1", "frame.jpg"))
	if err != nil {
		t.Fatalf("uploaded file missing on the server side: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("uploaded bytes = %q, want %q", got, data)
	}
}
