package station

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
)

const gillAPIMeta = "gill_ascii_v1"

// Gill ASCII framing (MaxiMet and MetPak manuals): STX (0x02), body, ETX
// (0x03), then a two-digit hex XOR checksum of the body bytes. The line
// terminator (CRLF by default, configurable on the instrument) follows the
// checksum and is not part of the frame.
const (
	gillSTX = 0x02
	gillETX = 0x03
)

// gillMaxFrame bounds a single framed body. The largest documented full data
// string (a GPS-equipped MaxiMet) is well under 300 bytes; the cap discards
// a stream that lost its framing instead of accumulating it without bound.
const gillMaxFrame = 4 << 10

// gillStaleFrameWindow is how old a frame's System Date and Time may be
// before the bridge treats the station clock as unset or unsynced. It must
// exceed the largest site-timezone offset (14 h) so a local-configured
// clock can never read stale. It is deliberately looser than the core's
// ~15-minute station clock tolerance: the bridge cannot know the site
// timezone, so it admits any clock the core could still frame, and the
// core is the final gate. A factory-default Gill clock reads 2000-01-01
// and lands here.
const gillStaleFrameWindow = 24 * time.Hour

// gillFutureWindow is the mirror of gillStaleFrameWindow in the future
// direction. A local-configured instrument at a positive UTC offset reads
// ahead of the bridge clock, up to 14 h, so the window must exceed that or
// such a station degrades on sight; the core re-frames the wall clock and
// is the final gate (its freshness and future-skew store checks sit
// inside this window).
const gillFutureWindow = 24 * time.Hour

// errGillNoObsTime marks a Gill frame with no System Date and Time field
// (for example a MetPak report configured without one). The POST is skipped
// and the station degraded: the epic default for a missing observation time.
var errGillNoObsTime = errors.New("gill frame has no observation time")

// errGillClockStale marks a frame whose System Date and Time is older than
// gillStaleFrameWindow: the station clock is unset (factory default) or has
// stopped. Same skip-and-degrade path as errGillNoObsTime, with a message
// that tells the operator which knob to turn.
var errGillClockStale = errors.New("gill frame time is stale; station clock is unset or not synced")

// errGillClockFuture marks a frame whose System Date and Time is more than
// gillFutureWindow ahead of the bridge clock: a broken clock, not a
// positive-offset local one.
var errGillClockFuture = errors.New("gill frame time is in the future; check the station clock")

// gillTimeRe matches the ISO System Date and Time field of the Gill ASCII
// full data string: 2018-01-16T09:29:31.1 (fractional seconds optional).
var gillTimeRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?`)

type gillFrameState int

const (
	gillOutside gillFrameState = iota
	gillBody
	gillChecksum
)

// gillFrameReader assembles complete frames from a continuous byte stream.
// It is frame-oriented, not line-oriented: the instrument's line terminator
// is configurable, so newlines are never load-bearing. Bytes that cannot
// belong to a well-formed frame (stray data outside a frame, an overlong
// body, a bad checksum) are dropped and the reader resynchronizes on the
// next STX.
type gillFrameReader struct {
	state    gillFrameState
	body     []byte
	checksum []byte
	dropped  int
}

// feed absorbs stream bytes and returns the complete, checksum-verified
// frame bodies found in them.
func (r *gillFrameReader) feed(data []byte) [][]byte {
	var frames [][]byte
	for _, b := range data {
		switch r.state {
		case gillOutside:
			if b == gillSTX {
				r.state = gillBody
				r.body = r.body[:0]
			}
		case gillBody:
			switch b {
			case gillETX:
				r.state = gillChecksum
				r.checksum = r.checksum[:0]
			case gillSTX:
				// A new STX before an ETX: the previous body was truncated.
				// Count the loss and resynchronize on this frame. A bodyless
				// STX (back-to-back STX) is not data loss.
				if len(r.body) > 0 {
					r.dropped++
				}
				r.body = r.body[:0]
			default:
				r.body = append(r.body, b)
				if len(r.body) >= gillMaxFrame {
					r.drop()
				}
			}
		case gillChecksum:
			if isGillHexDigit(b) {
				r.checksum = append(r.checksum, b)
				if len(r.checksum) == 2 {
					if gillChecksumOK(r.body, r.checksum) {
						frames = append(frames, append([]byte(nil), r.body...))
					} else {
						r.drop()
					}
					r.state = gillOutside
					r.body = r.body[:0]
				}
			} else {
				// A non-hex byte where the checksum must be: the body's
				// checksum never arrived, so the body is lost. If the byte
				// is the next frame's STX (terminator configured to none),
				// resynchronize on it instead of discarding it.
				r.dropped++
				r.body = r.body[:0]
				if b == gillSTX {
					r.state = gillBody
				} else {
					r.state = gillOutside
				}
			}
		}
	}
	return frames
}

// takeDropped returns and resets the count of frames dropped for framing
// loss, so the owning source can log it at a bounded rate.
func (r *gillFrameReader) takeDropped() int {
	d := r.dropped
	r.dropped = 0
	return d
}

func (r *gillFrameReader) drop() {
	r.state = gillOutside
	r.body = r.body[:0]
	r.dropped++
}

func isGillHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// gillChecksumOK reports whether checksum (two ASCII hex digits, either
// case) equals the XOR of every body byte.
func gillChecksumOK(body, checksum []byte) bool {
	var sum byte
	for _, b := range body {
		sum ^= b
	}
	got, err := hex.DecodeString(strings.ToUpper(string(checksum)))
	if err != nil || len(got) != 1 {
		return false
	}
	return got[0] == sum
}

// gillObservationTime extracts the frame's System Date and Time as a naive
// wall clock labeled UTC (the WeatherLinkIP GETTIME precedent; the core
// re-frames it against the site timezone with its station clock toolkit).
// The match is the last ISO timestamp in the frame: in every documented
// layout the time field sits near the end, ahead only of the numeric
// supply-voltage and status fields, while the operator user-information
// field can sit before it.
func gillObservationTime(body []byte) (time.Time, bool) {
	matches := gillTimeRe.FindAllIndex(body, -1)
	if len(matches) == 0 {
		return time.Time{}, false
	}
	m := matches[len(matches)-1]
	ts := string(body[m[0]:m[1]])
	layout := "2006-01-02T15:04:05"
	if strings.Contains(ts, ".") {
		layout += ".999999999"
	}
	t, err := time.ParseInLocation(layout, ts, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// buildGillObservation maps a checksum-verified Gill ASCII frame body into
// an Observation. observed_at is the frame's System Date and Time, never the
// bridge clock. Frames with no usable time (missing field, factory-default
// or stopped clock, future clock) are rejected rather than posted: a wrong
// time is worse than a gap, and the core would reject them anyway.
func buildGillObservation(cfg config.Station, body []byte, now time.Time) (*Observation, error) {
	ts, ok := gillObservationTime(body)
	if !ok {
		return nil, errGillNoObsTime
	}
	age := now.Sub(ts)
	if age > gillStaleFrameWindow {
		return nil, errGillClockStale
	}
	if age < -gillFutureWindow {
		return nil, errGillClockFuture
	}
	return &Observation{
		SourceID:   cfg.ID,
		Provider:   ProviderGillASCII,
		ObservedAt: ts,
		ProviderMeta: map[string]interface{}{
			"api": gillAPIMeta,
			// The core requires provider_meta.raw to be a non-empty object
			// (weather-store.php rejects a string with 400, and a 400 is
			// not queued for retry), so the verbatim body rides in an
			// object. The core-side adapter reads raw.body.
			"raw": map[string]interface{}{
				"body": string(body),
			},
		},
	}, nil
}

// gillDialTimeout bounds a single TCP dial of the serial-to-TCP bridge.
const gillDialTimeout = 5 * time.Second

// gillReconnectStart and gillReconnectCap bound the backoff between dial
// attempts after the stream drops. The instrument is on the LAN, so the
// window stays short; the cap keeps a powered-off station from pinning the
// dial rate.
const (
	gillReconnectStart = 2 * time.Second
	gillReconnectCap   = 30 * time.Second
)

// gillReadIdleTimeout bounds how long the stream read loop waits for any
// byte before treating the connection as dead. Gill instruments emit full
// data strings about once per second, so a minute of silence is many
// missed frames: it catches a stopped instrument, a serial fault, or a
// half-open TCP connection and routes them to the reconnect path instead
// of a station that reports connected while silently stalled. A var so
// tests can shrink the window.
var gillReadIdleTimeout = 60 * time.Second

// gillTestCaptureTimeout bounds how long the console Test waits for the first
// checksum-verified frame. The instrument emits at 1 Hz, so the window covers
// several frame opportunities. A var so tests can shrink the window.
var gillTestCaptureTimeout = 5 * time.Second

// gillTestReadWindow is the per-attempt read deadline while the console Test
// waits for a frame: one frame period, so a silent stream still reaches the
// capture timeout instead of blocking a Read.
const gillTestReadWindow = time.Second

// gillDropLogInterval is how often a stream that keeps losing framing is
// logged, so a misconfigured instrument degrades the log at a bounded rate.
const gillDropLogInterval = 60 * time.Second

// GillSource holds one TCP stream connection to a Gill instrument (through
// its serial-to-TCP bridge) and forwards each checksum-verified frame to
// handle. It owns no observation or POST logic; the manager wires those in
// through handle, the MQTTSource pattern.
type GillSource struct {
	cfg  config.Station
	log  *logger.Logger
	dial func(ctx context.Context, addr string) (net.Conn, error)

	mu      sync.Mutex
	stopped bool
	conn    net.Conn
	// loopStarted is set by Start so Stop only waits on the connection loop
	// once it has been launched.
	loopStarted bool
	// status reports stream connectivity health to the manager; false marks
	// the station degraded. Set by the caller after the source is registered
	// in the manager, so it can be bound to the source instance.
	status func(lanOK bool, msg string)

	// frameCh is a single-slot latest-wins queue between the read loop and
	// the delivery worker, so a slow POST never blocks stream reads.
	frameCh chan gillFrameMsg
	// handle is set by the caller after the source is registered in the
	// manager, so it can be bound to the source instance; frames cannot
	// reach it before Start.
	handle func(ctx context.Context, body []byte, receivedAt time.Time)

	// postCtx bounds the source's in-flight weather POSTs. It is parented on
	// the manager's run context and canceled by Stop, so a removal that lands
	// mid-POST aborts the POST instead of blocking teardown on the post
	// timeout.
	postCtx    context.Context
	postCancel context.CancelFunc

	stopOnce   sync.Once
	done       chan struct{}
	workerDone chan struct{}
	loopDone   chan struct{}
}

// gillFrameMsg is one verified frame handed to the delivery worker.
type gillFrameMsg struct {
	body       []byte
	receivedAt time.Time
}

// newGillSource builds a source whose weather POSTs are parented on ctx.
// Canceling ctx aborts in-flight POSTs and dials, which is how Stop and a
// config-change removal bound teardown instead of waiting on the post
// timeout.
func newGillSource(ctx context.Context, cfg config.Station, log *logger.Logger, handle func(ctx context.Context, body []byte, receivedAt time.Time), status func(lanOK bool, msg string)) *GillSource {
	postCtx, cancel := context.WithCancel(ctx)
	s := &GillSource{
		cfg:        cfg,
		log:        log.With("station", cfg.ID),
		dial:       defaultGillDial,
		handle:     handle,
		status:     status,
		frameCh:    make(chan gillFrameMsg, 1),
		postCtx:    postCtx,
		postCancel: cancel,
		done:       make(chan struct{}),
		workerDone: make(chan struct{}),
		loopDone:   make(chan struct{}),
	}
	go s.deliverLoop()
	return s
}

func defaultGillDial(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: gillDialTimeout}
	return d.DialContext(ctx, "tcp", addr)
}

// reportStatus invokes the status callback if one is wired.
func (s *GillSource) reportStatus(lanOK bool, msg string) {
	if s.status != nil {
		s.status(lanOK, msg)
	}
}

// enqueue hands a frame to the delivery worker without blocking the read
// loop. The single slot keeps the newest frame when the worker is busy.
func (s *GillSource) enqueue(m gillFrameMsg) {
	select {
	case <-s.done:
		return
	default:
	}
	select {
	case s.frameCh <- m:
	default:
		// Full of an older frame: drop it in favor of the newest.
		select {
		case <-s.frameCh:
		default:
		}
		select {
		case s.frameCh <- m:
		default:
		}
	}
}

// deliverLoop drains queued frames and runs the manager's deliver handler,
// keeping POST work off the read loop.
func (s *GillSource) deliverLoop() {
	defer close(s.workerDone)
	for {
		select {
		case <-s.done:
			return
		case m := <-s.frameCh:
			// Stop may have closed done while the frame sat in the queue;
			// do not post an observation for a source that is going away.
			select {
			case <-s.done:
				return
			default:
			}
			s.handle(s.postCtx, m.body, m.receivedAt)
		}
	}
}

// Start launches the connection loop: dial, read, reconnect with backoff.
// Non-blocking; the loop owns the first dial and reports connectivity
// through the status callback, so an unreachable instrument never blocks
// config sync.
func (s *GillSource) Start() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.loopStarted = true
	s.mu.Unlock()
	go s.runConnLoop()
}

// Stop closes the stream and marks the source stopped so a delayed Start
// cannot create an untracked connection. Safe to call before Start.
func (s *GillSource) Stop() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.stopped = true
		started := s.loopStarted
		conn := s.conn
		s.conn = nil
		s.mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
		// Abort any in-flight POST before waiting on the workers, so teardown
		// does not sit out the post timeout.
		s.postCancel()
		close(s.done)
		<-s.workerDone
		if started {
			<-s.loopDone
		}
	})
}

// runConnLoop dials, reads, and reconnects until stopped. The backoff grows
// across dial failures and resets after a real connection, so a flapping
// link that recovers immediately does not wait out the old failure window.
func (s *GillSource) runConnLoop() {
	defer close(s.loopDone)
	backoff := gillReconnectStart
	for {
		s.mu.Lock()
		stopped := s.stopped
		s.mu.Unlock()
		if stopped {
			return
		}
		conn, err := s.dial(s.postCtx, s.cfg.Host)
		if err != nil {
			s.reportStatus(false, "not connected; retrying in background")
			if !s.sleepBackoff(backoff) {
				return
			}
			backoff = nextGillReconnect(backoff)
			continue
		}
		s.mu.Lock()
		if s.stopped {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.conn = conn
		s.mu.Unlock()
		s.reportStatus(true, "")
		s.readLoop(conn)
		s.mu.Lock()
		if s.conn == conn {
			s.conn = nil
		}
		s.mu.Unlock()
		_ = conn.Close()
		s.reportStatus(false, "stream connection lost")
		backoff = gillReconnectStart
		// A closed session gets the same wait as a failed dial. Without it a
		// peer that accepts and immediately closes (a restarting
		// serial-to-TCP bridge, a port serving something else) is dialed in
		// a tight loop, and every pass re-degrades the station status.
		if !s.sleepBackoff(backoff) {
			return
		}
	}
}

// nextGillReconnect doubles the backoff up to the cap.
func nextGillReconnect(d time.Duration) time.Duration {
	next := d * 2
	if next > gillReconnectCap {
		next = gillReconnectCap
	}
	return next
}

// sleepBackoff waits d unless the source is stopped; it reports whether the
// full wait elapsed.
func (s *GillSource) sleepBackoff(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-s.done:
		return false
	case <-t.C:
		return true
	}
}

// readLoop drains the stream until it errors, feeding verified frames to
// the delivery worker. Any read error is a drop; the connection loop
// reconnects. Each read carries the idle deadline: a gateway that accepts
// and then goes silent would otherwise block here forever, with the
// station reported as connected and no data flowing.
func (s *GillSource) readLoop(conn net.Conn) {
	reader := &gillFrameReader{}
	buf := make([]byte, 4096)
	var lastDropLog time.Time
	for {
		if err := conn.SetReadDeadline(time.Now().Add(gillReadIdleTimeout)); err != nil {
			return
		}
		n, err := conn.Read(buf)
		if n > 0 {
			now := time.Now()
			for _, body := range reader.feed(buf[:n]) {
				s.enqueue(gillFrameMsg{body: body, receivedAt: now})
			}
			if d := reader.takeDropped(); d > 0 {
				if now.Sub(lastDropLog) >= gillDropLogInterval {
					lastDropLog = now
					s.log.Warn("gill stream framing loss", "dropped", d)
				}
			}
		}
		if err != nil {
			return
		}
	}
}

// shouldRunGillStation reports whether SyncFromConfig should keep a Gill
// stream connection for st.
func shouldRunGillStation(st config.Station) bool {
	return st.Enabled && st.Type == config.StationTypeGillASCII &&
		strings.TrimSpace(st.Host) != ""
}

// sameGillConfig reports whether two station configs need no reconnect.
func sameGillConfig(a, b config.Station) bool {
	return a.Host == b.Host
}

// syncGillSources starts, restarts, or stops Gill stream connections in step
// with the configured stations. Start is non-blocking (the connection loop
// owns dialing), so no goroutine wrapper is needed.
func (m *Manager) syncGillSources(wanted map[string]config.Station) {
	var toStop []*GillSource

	m.mu.Lock()
	for id, src := range m.gillSources {
		st, ok := wanted[id]
		if !ok || !shouldRunGillStation(st) || !sameGillConfig(src.cfg, st) {
			toStop = append(toStop, src)
			delete(m.gillSources, id)
			delete(m.gillLastEmit, id)
		}
	}
	for id, st := range wanted {
		if !shouldRunGillStation(st) {
			continue
		}
		if _, running := m.gillSources[id]; running {
			continue
		}
		src := newGillSource(m.runCtx, st, m.log, nil, nil)
		m.gillSources[id] = src
		src.status = m.boundGillSourceStatus(st, src)
		src.handle = m.gillHandler(st, src)
		src.Start()
		m.log.Info("gill stream dial started", "host", st.Host)
	}
	m.mu.Unlock()

	for _, src := range toStop {
		src.Stop()
	}
}

// applyGillSourceStatus mutates a station's status for a connectivity event
// from a Gill source. Connection failures degrade the station; a good event
// restores it, clearing only a connectivity degradation. A frame error stays
// until the next good delivery, which clears it.
func applyGillSourceStatus(s *StationStatus, lanOK bool, msg string) {
	s.LANOK = lanOK
	if lanOK {
		// Back online: clear only a connectivity degradation. A frame error
		// stays until the next good delivery, which clears it.
		if s.LastPollError == "" || strings.HasPrefix(s.LastPollError, "gill: ") {
			s.LastPollError = ""
			s.Degraded = false
		}
		return
	}
	s.Degraded = true
	// A drop must not clobber a pending frame error. The back-online pass
	// clears only "gill: " errors, so a clobbered frame error would vanish
	// on reconnect and the station would look healthy again even though
	// the next frame is rejected the same way.
	if msg != "" && (s.LastPollError == "" || strings.HasPrefix(s.LastPollError, "gill: ")) {
		s.LastPollError = "gill: " + msg
	}
}

// boundGillSourceStatus wraps the status callback with a liveness check. A
// source's read loop can report a drop after the source has been replaced or
// removed (syncGillSources starts the replacement before stopping the old
// one), and a stale "degraded" event from the removed source would land on
// the replacement's station with no delivery left to clear it. The liveness
// check and the status mutation share one critical section, mirroring
// boundMQTTSourceStatus.
func (m *Manager) boundGillSourceStatus(st config.Station, src *GillSource) func(lanOK bool, msg string) {
	return func(lanOK bool, msg string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.gillSources[st.ID] != src {
			return
		}
		s := m.status[st.ID]
		applyGillSourceStatus(&s, lanOK, msg)
		m.status[st.ID] = s
	}
}

// gillHandler returns the deliver callback for a station's stream. It
// validates each frame, thins to the global emit ceiling, and forwards the
// fresh one. The delivery worker passes the source's postCtx through so Stop
// or a config-change removal can abort an in-flight POST.
func (m *Manager) gillHandler(st config.Station, src *GillSource) func(ctx context.Context, body []byte, receivedAt time.Time) {
	return func(ctx context.Context, body []byte, receivedAt time.Time) {
		// A frame can sit in the source's queue across a config change that
		// replaces the source. After the replacement the station belongs to
		// the new source; the old frame would hit the replacement's emit
		// budget, status, and POST path. Drop it, mirroring
		// boundGillSourceStatus.
		m.mu.Lock()
		current := m.gillSources[st.ID]
		m.mu.Unlock()
		if current != src {
			return
		}

		// Validate before consuming the emit budget so a rejected frame does
		// not throttle the following good one.
		obs, err := buildGillObservation(st, body, receivedAt)
		if err != nil {
			// A frame error is a data problem, not a connectivity one: the
			// stream connection is what LANOK tracks, so leave it alone. Only
			// record the frame degradation while connectivity is healthy;
			// while offline the source is already degraded for the real
			// reason.
			m.setStatus(st.ID, func(s *StationStatus) {
				if !s.LANOK {
					return
				}
				s.Degraded = true
				s.LastPollAt = receivedAt.UTC()
				s.LastPollError = err.Error()
			})
			m.log.Warn("gill frame rejected", "error", err)
			return
		}

		// Thin to ≤1 Hz per station at dispatch time, on the wall clock:
		// the core's minimum poll interval is about when POSTs arrive
		// there, and a frame can sit behind another station's postMu hold
		// between its receive and its dispatch. A receive-time gate passes
		// two frames 1 s apart whose dispatches land back to back.
		m.mu.Lock()
		last := m.gillLastEmit[st.ID]
		m.mu.Unlock()
		if !last.IsZero() && time.Since(last) < GlobalMinPollInterval {
			return
		}

		m.deliverGillObservation(ctx, st, obs, receivedAt.UTC())

		// Record after the post attempt: the next dispatch may not start
		// until a full interval after this one finished, so a postMu hold
		// that delayed this dispatch cannot pack two POSTs closer together
		// than the core's minimum poll interval. The record is skipped if
		// the source was replaced mid-POST: the sync already deleted the
		// budget, and a record left by the replaced source would throttle
		// the replacement's first frame for a POST that never completed.
		m.mu.Lock()
		if m.gillSources[st.ID] == src {
			m.gillLastEmit[st.ID] = time.Now()
		}
		m.mu.Unlock()
	}
}

// deliverGillObservation records status and posts a received observation,
// mirroring deliverMQTTObservation. The source's postCtx bounds the POST so
// Stop or a config-change removal aborts it instead of blocking on the post
// timeout.
func (m *Manager) deliverGillObservation(ctx context.Context, st config.Station, obs *Observation, now time.Time) {
	entry := PayloadLogEntry{
		At:         now,
		ObservedAt: obs.ObservedAt,
		StationID:  st.ID,
		LANOK:      true,
	}
	if obs.ProviderMeta != nil {
		entry.Raw = obs.ProviderMeta["raw"]
	}

	// A delivered observation proves the stream is flowing, but LANOK is
	// owned by the connection events: a queued frame can run after the
	// connection dropped, and it must not flip a disconnected source back
	// online. While connectivity is healthy, a good delivery clears any
	// frame degradation; while offline it leaves the connectivity error in
	// place.
	m.setStatus(st.ID, func(s *StationStatus) {
		if s.LANOK {
			s.Degraded = false
			s.LastPollError = ""
		}
		s.WaitingForTxid = false
		s.LastPollAt = now
		s.LastObservedAt = obs.ObservedAt
	})

	if m.poster != nil && m.poster.APIConfigured() {
		postCtx, cancel := context.WithTimeout(ctx, weatherPostTimeout)
		postErr := m.postObservation(postCtx, st, obs)
		cancel()
		posted := postErr == nil
		entry.Posted = &posted
		if postErr != nil {
			entry.Message = postErr.Error()
		}
	}
	m.notePayload(entry)
}

// TestGillASCII dials the configured stream endpoint once and returns the
// first checksum-verified frame as an observation, or the first station
// problem it diagnoses. It is a one-shot console Test, not a live source.
func (m *Manager) TestGillASCII(ctx context.Context, st config.Station) (*Observation, error) {
	config.NormalizeStationDefaults(&st)
	if st.Type != config.StationTypeGillASCII {
		return nil, fmt.Errorf("station type is not gill_ascii")
	}
	if strings.TrimSpace(st.ID) == "" {
		st.ID = "preview"
	}
	if err := config.ValidateStation(st); err != nil {
		return nil, err
	}

	conn, err := defaultGillDial(ctx, st.Host)
	if err != nil {
		return nil, fmt.Errorf("gill connect: %w", err)
	}
	defer func() { _ = conn.Close() }()

	reader := &gillFrameReader{}
	buf := make([]byte, 4096)
	// Wall-clock capture deadline, consulted on every loop pass including
	// the data path: a stream that is never silent (garbage, a wrong baud
	// rate) must still lose to the capture window instead of spinning until
	// the peer closes the connection.
	captureAt := time.Now().Add(gillTestCaptureTimeout)
	ctxDeadline, hasCtxDeadline := ctx.Deadline()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		now := time.Now()
		if now.After(captureAt) {
			return nil, fmt.Errorf("no valid frame received within %s (is the station streaming?)", gillTestCaptureTimeout)
		}
		// The per-pass read deadline is the earliest of the read window,
		// the capture window, and the caller's deadline. A flat now+1s
		// would clobber the caller's deadline on every pass.
		deadline := now.Add(gillTestReadWindow)
		if captureAt.Before(deadline) {
			deadline = captureAt
		}
		if hasCtxDeadline && ctxDeadline.Before(deadline) {
			deadline = ctxDeadline
		}
		_ = conn.SetReadDeadline(deadline)
		n, rerr := conn.Read(buf)
		if n > 0 {
			for _, body := range reader.feed(buf[:n]) {
				obs, berr := buildGillObservation(st, body, time.Now())
				if berr != nil {
					// The stream is flowing; the problem is the station
					// itself, and it will not fix itself (a factory clock
					// never sets itself). Report it instead of waiting for a
					// clean frame.
					return nil, berr
				}
				// A read in flight when the window (or the caller) expired
				// still hands back its frame. A valid frame that late is
				// outside the capture the operator asked for, so it is a
				// timeout (or cancellation), not a success.
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if time.Now().After(captureAt) {
					return nil, fmt.Errorf("no valid frame received within %s (is the station streaming?)", gillTestCaptureTimeout)
				}
				return obs, nil
			}
		}
		if rerr != nil {
			var netErr net.Error
			if !(errors.As(rerr, &netErr) && netErr.Timeout()) {
				return nil, fmt.Errorf("gill stream: %w", rerr)
			}
		}
	}
}
