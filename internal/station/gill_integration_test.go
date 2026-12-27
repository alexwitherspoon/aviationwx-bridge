package station

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/bridgeapi"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

// startGillStreamServer serves Gill frames on a local TCP listener, the stand-in
// for a serial-to-TCP bridge in front of the instrument. serve handles each
// accepted connection.
func startGillStreamServer(t *testing.T, serve func(t *testing.T, conn net.Conn)) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			go serve(t, conn)
		}
	}()
	t.Cleanup(func() { _ = lis.Close() })
	return lis.Addr().String()
}

// freshGillBody is a Gill full data string with the station clock set to now,
// so the frame passes the staleness gate.
func freshGillBody() string {
	ts := time.Now().UTC().Format("2006-01-02T15:04:05")
	return "Q,180,000.06,133,000.21," + ts + ",+05.0,0000"
}

// writeGillFrame writes one checksum-verified frame to conn.
func writeGillFrame(t *testing.T, conn net.Conn, body string) {
	t.Helper()
	if _, err := conn.Write(gillTestFrame(body)); err != nil {
		t.Errorf("write frame: %v", err)
	}
}

// gillTestStation registers a gill_ascii station pointed at addr and returns
// a manager posting to a fresh fakePoster.
func gillTestStation(t *testing.T, addr string) (config.Station, *Manager, *fakePoster) {
	t.Helper()
	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.AddStation(config.Station{
		ID:      "station-gill",
		Name:    "Gill",
		Type:    config.StationTypeGillASCII,
		Enabled: true,
		Host:    addr,
	})
	if err != nil {
		t.Fatal(err)
	}
	poster := &fakePoster{configured: true}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	return st, mgr, poster
}

// gillStatus finds the station's status in the snapshot.
func gillStatus(t *testing.T, mgr *Manager, id string) StationStatus {
	t.Helper()
	for _, s := range mgr.StatusSnapshot() {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("no status for station %s", id)
	return StationStatus{}
}

// waitGillPosts polls the poster until want observations have landed or the
// deadline passes.
func waitGillPosts(t *testing.T, poster *fakePoster, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		poster.mu.Lock()
		n := len(poster.posts)
		poster.mu.Unlock()
		if n >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected %d weather POSTs, got %d", want, n)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestGillSourcePostsObservation(t *testing.T) {
	serve := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		writeGillFrame(t, conn, freshGillBody())
		time.Sleep(1500 * time.Millisecond)
		writeGillFrame(t, conn, freshGillBody())
		// Hold the connection until the manager closes it. Closing it
		// earlier would let the EOF's "connection lost" status race the
		// LANOK assertion below.
		_, _ = conn.Read(make([]byte, 1))
	}
	addr := startGillStreamServer(t, serve)

	st, mgr, poster := gillTestStation(t, addr)
	defer mgr.Stop()
	mgr.SyncFromConfig()

	// Two frames spaced 1.5 s apart: both clear the 1 Hz gate.
	waitGillPosts(t, poster, 2)

	poster.mu.Lock()
	got := poster.posts[0]
	poster.mu.Unlock()
	if got.SourceID != st.ID {
		t.Errorf("source_id = %s", got.SourceID)
	}
	if got.Provider != ProviderGillASCII {
		t.Errorf("provider = %s", got.Provider)
	}
	if got.ObservedAt.IsZero() {
		t.Error("expected observed_at from the frame clock")
	}
	if got.ProviderMeta == nil || got.ProviderMeta["raw"] == nil {
		t.Error("expected provider_meta.raw on wire")
	}

	s := gillStatus(t, mgr, st.ID)
	if !s.LANOK {
		t.Error("expected LANOK on a connected stream")
	}
	if s.Degraded {
		t.Errorf("expected no degradation, got %q", s.LastPollError)
	}
}

func TestGillSourcePacesAtOneHz(t *testing.T) {
	var first atomic.Bool
	serve := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		if !first.CompareAndSwap(false, true) {
			time.Sleep(3 * time.Second)
			return
		}
		// A burst of back-to-back frames: only the first may pass the gate.
		for i := 0; i < 3; i++ {
			writeGillFrame(t, conn, freshGillBody())
		}
		time.Sleep(3 * time.Second)
	}
	addr := startGillStreamServer(t, serve)

	_, mgr, poster := gillTestStation(t, addr)
	defer mgr.Stop()
	mgr.SyncFromConfig()

	// Wait past the gate window. If the burst thinned correctly, exactly one
	// POST has landed and no further frames are coming on this connection.
	time.Sleep(1500 * time.Millisecond)
	poster.mu.Lock()
	n := len(poster.posts)
	poster.mu.Unlock()
	if n != 1 {
		t.Fatalf("burst of 3 frames: expected 1 POST (1 Hz gate), got %d", n)
	}
}

func TestGillSourceReconnectsAfterDrop(t *testing.T) {
	var n int32
	serve := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		if atomic.AddInt32(&n, 1) == 1 {
			// First connection: one frame, then the gateway drops.
			writeGillFrame(t, conn, freshGillBody())
			_ = conn.Close()
			return
		}
		// Reconnect: the instrument's next 1 Hz output cycle after the
		// restart, then a long-lived connection.
		time.Sleep(1200 * time.Millisecond)
		writeGillFrame(t, conn, freshGillBody())
		time.Sleep(8 * time.Second)
	}
	addr := startGillStreamServer(t, serve)

	st, mgr, poster := gillTestStation(t, addr)
	defer mgr.Stop()
	mgr.SyncFromConfig()

	waitGillPosts(t, poster, 2)

	// After the reconnect the station is healthy again: LANOK restored and
	// no degradation left behind.
	s := gillStatus(t, mgr, st.ID)
	if !s.LANOK {
		t.Error("expected LANOK after reconnect")
	}
	if s.Degraded {
		t.Errorf("expected no degradation after reconnect, got %q", s.LastPollError)
	}
}

func TestGillSourceDegradesWhenGatewayIsDown(t *testing.T) {
	// The gateway is down at config time (the address refuses connects), so
	// the station must show a visible connectivity degradation, then recover
	// when the gateway comes back.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()

	st, mgr, poster := gillTestStation(t, addr)
	defer mgr.Stop()
	mgr.SyncFromConfig()

	// Dialing a refused address fails fast; the degradation must surface.
	deadline := time.Now().Add(10 * time.Second)
	for {
		s := gillStatus(t, mgr, st.ID)
		if s.Degraded && strings.Contains(s.LastPollError, "not connected") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected a connectivity degradation, got lanOK=%v degraded=%v err=%q", s.LANOK, s.Degraded, s.LastPollError)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Gateway back: the same address now accepts, the instrument streams.
	lis, err = net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				writeGillFrame(t, conn, freshGillBody())
				time.Sleep(5 * time.Second)
			}(conn)
		}
	}()

	waitGillPosts(t, poster, 1)
	s := gillStatus(t, mgr, st.ID)
	if !s.LANOK || s.Degraded {
		t.Errorf("expected recovery after the gateway returned, got lanOK=%v degraded=%v err=%q", s.LANOK, s.Degraded, s.LastPollError)
	}
}

func TestGillTestGillASCII_OK(t *testing.T) {
	body := "Q,180,000.06,133,000.21," + time.Now().UTC().Format("2006-01-02T15:04:05") + ",+05.0,0000"
	serve := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		writeGillFrame(t, conn, body)
		time.Sleep(500 * time.Millisecond)
	}
	addr := startGillStreamServer(t, serve)

	st, mgr, _ := gillTestStation(t, addr)
	obs, err := mgr.TestGillASCII(t.Context(), st)
	if err != nil {
		t.Fatalf("Test: %v", err)
	}
	if obs.Provider != ProviderGillASCII {
		t.Errorf("provider = %s", obs.Provider)
	}
	if rawObj, ok := obs.ProviderMeta["raw"].(map[string]interface{}); !ok {
		t.Fatalf("raw = %T, want an object; the core rejects a raw string with 400 and no retry", obs.ProviderMeta["raw"])
	} else if rawObj["body"] != body {
		t.Fatalf("raw.body = %v, want the verbatim frame body", rawObj["body"])
	}
}

func TestGillTestGillASCII_FactoryClock(t *testing.T) {
	// A stream that flows but whose clock never set: the Test must report the
	// station problem, not wait for a frame that will never be clean.
	serve := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		writeGillFrame(t, conn, gillBodyMetPakTime)
		time.Sleep(500 * time.Millisecond)
	}
	addr := startGillStreamServer(t, serve)

	st, mgr, _ := gillTestStation(t, addr)
	_, err := mgr.TestGillASCII(t.Context(), st)
	if err == nil {
		t.Fatal("expected an error for a factory-default station clock")
	}
	if want := errGillClockStale.Error(); err.Error() != want {
		t.Errorf("error = %v, want %q", err, want)
	}
}

func TestGillTestGillASCII_SilentStream(t *testing.T) {
	// Gateway answers the TCP handshake but the instrument never streams:
	// the Test must time out with a message that names the likely cause.
	serve := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		time.Sleep(7 * time.Second)
	}
	addr := startGillStreamServer(t, serve)

	st, mgr, _ := gillTestStation(t, addr)
	_, err := mgr.TestGillASCII(t.Context(), st)
	if err == nil {
		t.Fatal("expected a timeout error for a silent stream")
	}
	if want := "no valid frame received within"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to mention %q", err.Error(), want)
	}
}

func TestGillTestGillASCII_NonSilentGarbage(t *testing.T) {
	// A stream that never falls silent but never forms a frame (wrong baud
	// rate, wrong port on a noisy device): the capture window must still
	// bound the Test instead of spinning until the peer closes the
	// connection.
	serve := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		stop := time.Now().Add(10 * time.Second)
		for time.Now().Before(stop) {
			if _, err := conn.Write([]byte("ZZZZZZZZZZ")); err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	addr := startGillStreamServer(t, serve)

	st, mgr, _ := gillTestStation(t, addr)
	start := time.Now()
	_, err := mgr.TestGillASCII(t.Context(), st)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected a timeout error for a frameless stream")
	}
	if want := "no valid frame received within"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to mention %q", err.Error(), want)
	}
	if elapsed > 8*time.Second {
		t.Errorf("Test took %s; the capture window should bound it", elapsed)
	}
}

func TestGillTestGillASCII_DialFails(t *testing.T) {
	// A closed listener's address refuses the connect.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()

	st, mgr, _ := gillTestStation(t, addr)
	_, err = mgr.TestGillASCII(t.Context(), st)
	if err == nil {
		t.Fatal("expected a dial error for a closed endpoint")
	}
	if want := "gill connect:"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to mention %q", err.Error(), want)
	}
}

// TestGillASCIIEmptyIDUsesPreview covers the console Test path for a station
// that has not been saved yet: the form sends no ID, and validation must not
// reject the request before the dial. The capture goes under "preview", the
// same way TestTempestListen handles it.
func TestGillASCIIEmptyIDUsesPreview(t *testing.T) {
	body := "Q,180,000.06,133,000.21," + time.Now().UTC().Format("2006-01-02T15:04:05") + ",+05.0,0000"
	serve := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		writeGillFrame(t, conn, body)
		time.Sleep(500 * time.Millisecond)
	}
	addr := startGillStreamServer(t, serve)

	st, mgr, _ := gillTestStation(t, addr)
	defer mgr.Stop()
	st.ID = "" // the console form sends no ID for an unsaved station

	obs, err := mgr.TestGillASCII(t.Context(), st)
	if err != nil {
		t.Fatalf("Test: %v (unsaved stations must reach the dial)", err)
	}
	if obs.SourceID != "preview" {
		t.Fatalf("source_id = %q, want preview", obs.SourceID)
	}
}

// TestGillTestLateFrameIsTimeout pins the capture window semantics: a frame
// that arrives after the window expired is a timeout, not a success. The
// stream is healthy and the frame valid; it is simply late.
func TestGillTestLateFrameIsTimeout(t *testing.T) {
	old := gillTestCaptureTimeout
	gillTestCaptureTimeout = 250 * time.Millisecond
	t.Cleanup(func() { gillTestCaptureTimeout = old })

	serve := func(t *testing.T, conn net.Conn) {
		time.Sleep(450 * time.Millisecond)
		writeGillFrame(t, conn, freshGillBody())
		time.Sleep(500 * time.Millisecond)
	}
	addr := startGillStreamServer(t, serve)
	st, mgr, _ := gillTestStation(t, addr)
	defer mgr.Stop()

	start := time.Now()
	obs, err := mgr.TestGillASCII(t.Context(), st)
	elapsed := time.Since(start)
	if obs != nil || err == nil {
		t.Fatalf("late frame: obs = %+v, err = %v, want a timeout (the window closed first)", obs, err)
	}
	if elapsed >= 800*time.Millisecond {
		t.Fatalf("returned after %s, want to lose to the 250 ms window, not to the late frame", elapsed)
	}
}

// TestGillTestCancelledContextBeatsLateFrame pins that the caller's deadline
// is not clobbered by the per-pass read deadline: a cancelled context wins
// over a frame that arrives while the read is in flight.
func TestGillTestCancelledContextBeatsLateFrame(t *testing.T) {
	serve := func(t *testing.T, conn net.Conn) {
		time.Sleep(300 * time.Millisecond)
		writeGillFrame(t, conn, freshGillBody())
		time.Sleep(300 * time.Millisecond)
	}
	addr := startGillStreamServer(t, serve)
	st, mgr, _ := gillTestStation(t, addr)
	defer mgr.Stop()

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	obs, err := mgr.TestGillASCII(ctx, st)
	elapsed := time.Since(start)
	if obs != nil || err == nil {
		t.Fatalf("cancelled test: obs = %+v, err = %v, want the context error", obs, err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed >= 600*time.Millisecond {
		t.Fatalf("returned after %s, want the 100 ms deadline, not the 300 ms frame", elapsed)
	}
}

// TestGillSourceDeliveryBoundToSource pins that a frame queued on a source
// that a config change replaced is dropped: after the replacement the
// station belongs to the new source, and the old frame would hit the
// replacement's emit budget, status, and POST path. The replacement's own
// delivery must still work.
func TestGillSourceDeliveryBoundToSource(t *testing.T) {
	serveA := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		writeGillFrame(t, conn, freshGillBody())
		time.Sleep(500 * time.Millisecond)
	}
	// Gateway B accepts the stream but stays silent: the only delivery that
	// can land while this test runs is the one the test triggers.
	serveB := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		time.Sleep(2 * time.Second)
	}
	addrA := startGillStreamServer(t, serveA)
	addrB := startGillStreamServer(t, serveB)

	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddStation(config.Station{
		ID: "station-gill", Name: "Gill", Type: config.StationTypeGillASCII,
		Enabled: true, Host: addrA,
	}); err != nil {
		t.Fatal(err)
	}
	poster := &fakePoster{configured: true}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	defer mgr.Stop()
	mgr.SyncFromConfig()

	var srcA *GillSource
	deadline := time.Now().Add(5 * time.Second)
	for srcA == nil {
		mgr.mu.Lock()
		srcA = mgr.gillSources["station-gill"]
		mgr.mu.Unlock()
		if srcA == nil && time.Now().After(deadline) {
			t.Fatal("original source never registered")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Point the station at gateway B: the sync replaces the source.
	if err := svc.UpdateStation("station-gill", func(st *config.Station) error {
		st.Host = addrB
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mgr.SyncFromConfig()
	mgr.mu.Lock()
	srcB := mgr.gillSources["station-gill"]
	mgr.mu.Unlock()
	if srcB == nil || srcB == srcA {
		t.Fatal("replacement source was not registered")
	}

	poster.mu.Lock()
	before := len(poster.posts)
	poster.mu.Unlock()

	// A frame still in the old source's queue arrives after the replacement.
	srcA.handle(context.Background(), []byte(freshGillBody()), time.Now())
	time.Sleep(150 * time.Millisecond)

	poster.mu.Lock()
	after := len(poster.posts)
	poster.mu.Unlock()
	if after != before {
		t.Fatalf("stale source delivered a frame after replacement: posts %d -> %d", before, after)
	}
	mgr.mu.Lock()
	if last, ok := mgr.gillLastEmit["station-gill"]; ok {
		t.Fatalf("stale source set the emit budget at %v; the replacement's first frame would be throttled", last)
	}
	mgr.mu.Unlock()

	// The replacement's own delivery still works.
	srcB.handle(context.Background(), []byte(freshGillBody()), time.Now())
	waitGillPosts(t, poster, before+1)
}

// TestGillSourcePacesRedialsAfterDrop pins that a peer which accepts and
// immediately closes the stream (a restarting serial-to-TCP bridge, or a
// port serving something else) is not dialed in a tight loop: after a
// closed session the source waits out the reconnect start delay before
// dialing again.
func TestGillSourcePacesRedialsAfterDrop(t *testing.T) {
	var dials atomic.Int64
	serve := func(t *testing.T, conn net.Conn) {
		dials.Add(1)
		_ = conn.Close()
	}
	addr := startGillStreamServer(t, serve)
	_, mgr, _ := gillTestStation(t, addr)
	defer mgr.Stop()
	mgr.SyncFromConfig()

	// Five seconds of accept-then-close. With the 2 s redial delay the
	// source dials about three times (t=0, 2, 4); a tight loop would dial
	// dozens on localhost.
	time.Sleep(5 * time.Second)
	n := dials.Load()
	if n > 3 {
		t.Fatalf("%d dials in 5 s of accept-then-close; the redial delay is not bounding the loop", n)
	}
	if n < 2 {
		t.Fatalf("%d dials in 5 s; expected at least the initial dial and one redial", n)
	}
}

// TestGillSourceReconnectsAfterSilentGateway pins that a gateway which
// accepts the stream and then sends nothing does not stall the source
// forever. A silent instrument, a serial fault, or a half-open TCP
// connection leaves the read loop waiting on bytes that never come; the
// idle deadline ends the wait so the connection loop reconnects. Without
// it the station stays reported as connected with no data and no recovery
// path until the gateway or the bridge restarts.
func TestGillSourceReconnectsAfterSilentGateway(t *testing.T) {
	var dials atomic.Int64
	serve := func(t *testing.T, conn net.Conn) {
		dials.Add(1)
		// Hold the stream open and silent: send nothing, exit only when
		// the bridge closes the connection.
		_, _ = conn.Read(make([]byte, 1))
	}
	addr := startGillStreamServer(t, serve)
	_, mgr, _ := gillTestStation(t, addr)
	defer mgr.Stop()

	// Shrink the idle deadline before the first dial so the test does not
	// sit out the production window. The 2 s redial delay after a closed
	// session puts the second dial around 2.2 s; five seconds allows two
	// or three passes and still bounds a tight loop.
	old := gillReadIdleTimeout
	gillReadIdleTimeout = 200 * time.Millisecond
	t.Cleanup(func() { gillReadIdleTimeout = old })

	mgr.SyncFromConfig()
	time.Sleep(5 * time.Second)

	n := dials.Load()
	if n < 2 {
		t.Fatalf("%d dials in 5 s of a silent gateway; the source stalled on the first connection instead of reconnecting", n)
	}
	if n > 3 {
		t.Fatalf("%d dials in 5 s; the redial delay is not bounding the loop", n)
	}
}

// TestGillSourcePacesAtDispatchTime pins that the 1 Hz gate is enforced at
// dispatch time, not receive time: frame one's post is delayed behind
// another station's postMu hold, so two frames received 1 s apart would
// dispatch back to back if the gate ran on the receive clock. The second
// frame must be dropped; a frame a full interval after the post landed
// must still go through.
func TestGillSourcePacesAtDispatchTime(t *testing.T) {
	serve := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		time.Sleep(5 * time.Second)
	}
	addr := startGillStreamServer(t, serve)
	_, mgr, poster := gillTestStation(t, addr)
	defer mgr.Stop()
	mgr.SyncFromConfig()

	var src *GillSource
	deadline := time.Now().Add(5 * time.Second)
	for src == nil {
		mgr.mu.Lock()
		src = mgr.gillSources["station-gill"]
		mgr.mu.Unlock()
		if src == nil && time.Now().After(deadline) {
			t.Fatal("source never registered")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Another station's flush holds postMu for longer than the frame
	// spacing: frame one's dispatch is delayed past frame two's receive.
	held := make(chan struct{})
	go func() {
		mgr.postMu.Lock()
		close(held)
		time.Sleep(1200 * time.Millisecond)
		mgr.postMu.Unlock()
	}()
	<-held

	t0 := time.Now()
	src.handle(context.Background(), []byte(freshGillBody()), t0)

	// Frame two arrived 1 s after frame one: a receive-time gate passes
	// it, but frame one's post only just landed.
	src.handle(context.Background(), []byte(freshGillBody()), t0.Add(time.Second))

	poster.mu.Lock()
	n := len(poster.posts)
	poster.mu.Unlock()
	if n != 1 {
		t.Fatalf("2 frames 1 s apart with a delayed first dispatch: %d posts, want 1 (the second would land <1 s after the first)", n)
	}

	// A full interval after the post landed, the gate opens again.
	time.Sleep(1050 * time.Millisecond)
	src.handle(context.Background(), []byte(freshGillBody()), time.Now())
	waitGillPosts(t, poster, 2)
}

// gillSlowPoster is a fakePoster whose POST takes a visible, in-test
// controlled amount of time, so a replacement can be forced to land inside
// the POST's flight window.
type gillSlowPoster struct {
	fakePoster
	inFlight atomic.Bool
	delay    time.Duration
}

func (p *gillSlowPoster) PostWeather(ctx context.Context, req bridgeapi.WeatherRequest) error {
	p.inFlight.Store(true)
	time.Sleep(p.delay)
	p.inFlight.Store(false)
	return p.fakePoster.PostWeather(ctx, req)
}

// TestGillSourceReplacedMidPostDoesNotConsumeReplacementBudget pins that a
// source whose POST is still in flight when a config change replaces it
// does not record the emit budget: the record would land after the sync's
// budget delete and throttle the replacement's first frame for a POST that
// was aborted on its way to the core.
func TestGillSourceReplacedMidPostDoesNotConsumeReplacementBudget(t *testing.T) {
	// Gateway A delivers one frame on connect and holds the connection:
	// the frame goes through the real read loop and delivery worker, so
	// the source's Stop waits for its in-flight POST. Gateway B is silent.
	serveA := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		writeGillFrame(t, conn, freshGillBody())
		_, _ = conn.Read(make([]byte, 1))
	}
	serveB := func(t *testing.T, conn net.Conn) {
		defer conn.Close()
		time.Sleep(2 * time.Second)
	}
	addrA := startGillStreamServer(t, serveA)
	addrB := startGillStreamServer(t, serveB)

	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddStation(config.Station{
		ID: "station-gill", Name: "Gill", Type: config.StationTypeGillASCII,
		Enabled: true, Host: addrA,
	}); err != nil {
		t.Fatal(err)
	}
	poster := &gillSlowPoster{delay: 400 * time.Millisecond}
	poster.configured = true
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	defer mgr.Stop()
	mgr.SyncFromConfig()

	// Wait for the source's frame to be in flight at the poster.
	deadline := time.Now().Add(5 * time.Second)
	for !poster.inFlight.Load() {
		if time.Now().After(deadline) {
			t.Fatal("POST never started")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if err := svc.UpdateStation("station-gill", func(st *config.Station) error {
		st.Host = addrB
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mgr.SyncFromConfig()
	// Sync stops the old source, which waits for the in-flight handle to
	// finish, so its record (if any) has already landed by now.
	mgr.mu.Lock()
	srcB := mgr.gillSources["station-gill"]
	last, hasLast := mgr.gillLastEmit["station-gill"]
	mgr.mu.Unlock()
	if hasLast {
		t.Fatalf("replaced source recorded the emit budget at %v; the replacement's first frame would be throttled for an aborted POST", last)
	}
	if srcB == nil {
		t.Fatal("replacement source was not registered")
	}

	// The replacement's first frame posts without a stale budget in the way.
	srcB.handle(context.Background(), []byte(freshGillBody()), time.Now())
	time.Sleep(150 * time.Millisecond)
	poster.mu.Lock()
	n := len(poster.posts)
	poster.mu.Unlock()
	if n != 2 {
		t.Fatalf("posts = %d, want 2 (the in-flight one plus the replacement's first frame)", n)
	}
}
