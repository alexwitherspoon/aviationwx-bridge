package station

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

const tempestAPIMeta = "weatherflow_tempest_udp_v1"

// errTempestNoObsTime marks a Tempest datagram with no observation epoch. In
// the live path the type gate already restricts this to obs_st, so it is a
// malformed full report: the POST is skipped and the station is marked
// degraded. The console Test capture treats it as "not the report yet" and
// keeps listening.
var errTempestNoObsTime = errors.New("tempest datagram has no observation time")

// tempestForwardedType is the only datagram the bridge forwards. obs_st is
// the station's full report (pressure, temperature, humidity, wind), one per
// report interval. obs_air, obs_sky, rapid_wind, and evt_* are partial
// records: the core keeps one latest record per source, so forwarding a
// partial record would displace the full obs_st and drop temperature,
// humidity, and pressure from the published snapshot until the next report.
const tempestForwardedType = "obs_st"

// tempestMaxDatagram bounds a single UDP datagram; Tempest JSON is well under 1 KB.
const tempestMaxDatagram = 8 << 10

// buildTempestObservation maps a WeatherFlow Tempest UDP datagram into an
// Observation. observed_at is the packet's own observation epoch (index 0 of
// obs/ob/evt), never the bridge clock; datagrams without an observation time
// (device_status / hub_status) are rejected rather than posted. It parses
// every epoch-bearing type; the live path only forwards
// tempestForwardedType, while the console Test capture accepts the fastest
// datagram so a link check does not wait a full report interval.
func buildTempestObservation(cfg config.Station, raw json.RawMessage) (*Observation, error) {
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil {
		return nil, fmt.Errorf("tempest datagram is not a JSON object: %w", err)
	}
	if rawMap == nil {
		return nil, fmt.Errorf("tempest datagram is JSON null, want an object")
	}
	epoch, ok := tempestEpoch(raw)
	if !ok {
		return nil, errTempestNoObsTime
	}
	return &Observation{
		SourceID:   cfg.ID,
		Provider:   ProviderTempestUDP,
		ObservedAt: time.Unix(epoch, 0).UTC(),
		ProviderMeta: map[string]interface{}{
			"api": tempestAPIMeta,
			"raw": rawMap,
		},
	}, nil
}

// tempestEpoch extracts the observation epoch. Observation messages embed it at
// obs[0][0] (obs_st/obs_air/obs_sky), ob[0] (rapid_wind), or evt[0] (events).
func tempestEpoch(raw json.RawMessage) (int64, bool) {
	var top struct {
		Obs [][]interface{} `json:"obs"`
		Ob  []interface{}   `json:"ob"`
		Evt []interface{}   `json:"evt"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		return 0, false
	}
	var v interface{}
	switch {
	case len(top.Obs) > 0 && len(top.Obs[0]) > 0:
		v = top.Obs[0][0]
	case len(top.Ob) > 0:
		v = top.Ob[0]
	case len(top.Evt) > 0:
		v = top.Evt[0]
	default:
		return 0, false
	}
	f, ok := v.(float64)
	if !ok {
		return 0, false
	}
	return int64(f), true
}

// TempestHub owns the shared UDP listener for tempest stations and routes each
// datagram to the station whose serial_number matches the packet, or to a
// catch-all station with no serial filter.
type TempestHub struct {
	mgr  *Manager
	mu   sync.Mutex
	conn *net.UDPConn
	addr string

	bySerial map[string]config.Station
	catchAll []config.Station

	// Per-source pacing, mirroring the interceptor hub: at most one emit per
	// GlobalMinPollInterval per station, one pending latest-wins job per
	// station while a post is in flight, and a single worker that drains
	// pending. UDP is lossy by nature, so a dropped datagram is not a fault.
	lastEmit   map[string]time.Time
	pending    map[string]tempestJob
	wake       chan struct{}
	done       chan struct{}
	workerStop chan struct{}
	workerDone chan struct{}

	// postCtx is canceled by stop() so an in-flight post aborts instead of
	// holding teardown on the post timeout. Mirrors the interceptor hub.
	postCtx    context.Context
	postCancel context.CancelFunc
	stopOnce   sync.Once
}

type tempestJob struct {
	st  config.Station
	obs *Observation
}

func newTempestHub(m *Manager) *TempestHub {
	parent := context.Background()
	if m != nil && m.runCtx != nil {
		parent = m.runCtx
	}
	ctx, cancel := context.WithCancel(parent)
	return &TempestHub{
		mgr:        m,
		bySerial:   make(map[string]config.Station),
		lastEmit:   make(map[string]time.Time),
		pending:    make(map[string]tempestJob),
		wake:       make(chan struct{}, 1),
		done:       make(chan struct{}),
		workerStop: make(chan struct{}),
		workerDone: make(chan struct{}),
		postCtx:    ctx,
		postCancel: cancel,
	}
}

// setRoutes rebuilds the serial routing table and drops any pacing state for
// stations that are no longer routed, so a de-routed station's pending job
// and last-emit stamp cannot survive into the next sync.
func (h *TempestHub) setRoutes(stations []config.Station) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.bySerial = make(map[string]config.Station)
	h.catchAll = h.catchAll[:0]
	keep := make(map[string]struct{}, len(stations))
	for _, st := range stations {
		keep[st.ID] = struct{}{}
		if strings.TrimSpace(st.SerialNumber) == "" {
			h.catchAll = append(h.catchAll, st)
			continue
		}
		if _, exists := h.bySerial[st.SerialNumber]; !exists {
			h.bySerial[st.SerialNumber] = st
		}
	}
	for id := range h.lastEmit {
		if _, ok := keep[id]; !ok {
			delete(h.lastEmit, id)
		}
	}
	for id := range h.pending {
		if _, ok := keep[id]; !ok {
			delete(h.pending, id)
		}
	}
}

// snapshotLastEmit returns a copy of the per-station last-emit stamps so a
// rebuild can carry the pacing state across to the new hub.
func (h *TempestHub) snapshotLastEmit() map[string]time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.lastEmit) == 0 {
		return nil
	}
	out := make(map[string]time.Time, len(h.lastEmit))
	for id, t := range h.lastEmit {
		out[id] = t
	}
	return out
}

// restoreLastEmit installs carried-over last-emit stamps on a fresh hub.
func (h *TempestHub) restoreLastEmit(last map[string]time.Time) {
	if len(last) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, t := range last {
		h.lastEmit[id] = t
	}
}

// routedStationIDs returns the IDs of stations currently routed to this hub
// (serial-filtered and catch-all). The manager uses it to scope the silence
// watchdog to stations that should be sending data.
func (h *TempestHub) routedStationIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.bySerial)+len(h.catchAll))
	for _, st := range h.bySerial {
		out = append(out, st.ID)
	}
	if len(h.catchAll) > 0 {
		out = append(out, h.catchAll[0].ID)
	}
	return out
}

// stationFor returns the station that should receive a datagram from a device.
func (h *TempestHub) stationFor(serial string) (config.Station, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if st, ok := h.bySerial[serial]; ok {
		return st, true
	}
	if len(h.catchAll) > 0 {
		return h.catchAll[0], true
	}
	return config.Station{}, false
}

// start binds the UDP socket and launches the read and delivery workers.
func (h *TempestHub) start(addr string) error {
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return fmt.Errorf("tempest resolve listen addr: %w", err)
	}
	conn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return fmt.Errorf("tempest listen: %w", err)
	}
	h.mu.Lock()
	h.conn = conn
	h.addr = addr
	h.mu.Unlock()
	go h.readLoop()
	go h.runWorker()
	return nil
}

// localAddr returns the bound address (used by tests that bind an ephemeral port).
func (h *TempestHub) localAddr() *net.UDPAddr {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conn == nil {
		return nil
	}
	return h.conn.LocalAddr().(*net.UDPAddr)
}

func (h *TempestHub) readLoop() {
	buf := make([]byte, tempestMaxDatagram)
	for {
		h.mu.Lock()
		conn := h.conn
		h.mu.Unlock()
		if conn == nil {
			return
		}
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-h.done:
				return
			default:
			}
			continue
		}
		h.handleDatagram(buf[:n])
	}
}

func (h *TempestHub) handleDatagram(b []byte) {
	var meta struct {
		Serial string `json:"serial_number"`
		Type   string `json:"type"`
	}
	if err := json.Unmarshal(b, &meta); err != nil {
		return
	}
	if meta.Type != tempestForwardedType {
		// Partial record (obs_air, obs_sky, rapid_wind, evt_*): not
		// forwarded, not a fault. See tempestForwardedType.
		return
	}
	st, ok := h.stationFor(meta.Serial)
	if !ok {
		return
	}
	obs, err := buildTempestObservation(st, b)
	if err != nil {
		if errors.Is(err, errTempestNoObsTime) {
			// An obs_st with no observation epoch is a malformed full report,
			// not a status heartbeat: skip the POST and mark the station
			// degraded so the console shows the link is up but the report is
			// unusable, rather than silently staying healthy.
			h.mgr.noteMissingTempestObsTime(st, b, time.Now().UTC())
			return
		}
		h.mgr.setStatus(st.ID, func(s *StationStatus) {
			s.Degraded = true
			s.LastPollError = err.Error()
		})
		return
	}
	// ≤1 Hz per station: drop the datagram rather than enqueue.
	now := time.Now().UTC()
	h.mu.Lock()
	last := h.lastEmit[st.ID]
	if !last.IsZero() && now.Sub(last) < GlobalMinPollInterval {
		h.mu.Unlock()
		return
	}
	h.lastEmit[st.ID] = now
	h.pending[st.ID] = tempestJob{st, obs}
	h.mu.Unlock()
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// enqueue queues a latest-wins job for a station and wakes the delivery
// worker. The manager uses it to re-deliver pending jobs across a rebuild.
func (h *TempestHub) enqueue(st config.Station, obs *Observation) {
	h.mu.Lock()
	h.pending[st.ID] = tempestJob{st, obs}
	h.mu.Unlock()
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

func (h *TempestHub) takePending() []tempestJob {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pending) == 0 {
		return nil
	}
	out := make([]tempestJob, 0, len(h.pending))
	for id, job := range h.pending {
		out = append(out, job)
		delete(h.pending, id)
	}
	return out
}

func (h *TempestHub) runWorker() {
	defer close(h.workerDone)
	for {
		select {
		case <-h.workerStop:
			h.dropPending()
			return
		case <-h.wake:
			for {
				select {
				case <-h.workerStop:
					h.dropPending()
					return
				default:
				}
				jobs := h.takePending()
				if len(jobs) == 0 {
					break
				}
				for _, job := range jobs {
					select {
					case <-h.workerStop:
						h.dropPending()
						return
					default:
					}
					h.mgr.handleTempestObservation(h.postCtx, job.st, job.obs)
				}
			}
		}
	}
}

// dropPending clears queued jobs on shutdown.
func (h *TempestHub) dropPending() {
	h.mu.Lock()
	h.pending = make(map[string]tempestJob)
	h.mu.Unlock()
}

func (h *TempestHub) stop() {
	h.stopOnce.Do(func() {
		// Cancel in-flight posts first so the worker is not stuck on the
		// post timeout when we wait for it below.
		if h.postCancel != nil {
			h.postCancel()
		}
		close(h.done)
		h.mu.Lock()
		conn := h.conn
		h.mu.Unlock()
		if conn != nil {
			_ = conn.Close()
		}
		close(h.workerStop)
		<-h.workerDone
	})
}

// handleTempestObservation records status and posts a received observation.
func (m *Manager) handleTempestObservation(parent context.Context, st config.Station, obs *Observation) {
	now := time.Now().UTC()
	entry := PayloadLogEntry{
		At:         now,
		ObservedAt: obs.ObservedAt,
		StationID:  st.ID,
		LANOK:      true,
	}
	if obs.ProviderMeta != nil {
		entry.Raw = obs.ProviderMeta["raw"]
	}

	m.setStatus(st.ID, func(s *StationStatus) {
		s.LANOK = true
		s.Degraded = false
		s.WaitingForTxid = false
		s.LastPollAt = now
		s.LastPollError = ""
		s.LastObservedAt = obs.ObservedAt
	})

	if m.poster != nil && m.poster.APIConfigured() {
		ctx, cancel := context.WithTimeout(parent, weatherPostTimeout)
		postErr := m.postObservation(ctx, st, obs)
		cancel()
		posted := postErr == nil
		entry.Posted = &posted
		if postErr != nil {
			entry.Message = postErr.Error()
		}
	}
	m.notePayload(entry)
}

// noteMissingTempestObsTime records a full obs_st report that carried no
// observation epoch: the station is reachable (LANOK stays true) but the
// report is unusable, so it is marked degraded and the POST is skipped.
// Mirrors noteMissingInterceptorDateutc.
func (m *Manager) noteMissingTempestObsTime(st config.Station, raw json.RawMessage, now time.Time) {
	msg := "malformed obs_st: no observation time; skipped weather POST"
	m.setStatus(st.ID, func(s *StationStatus) {
		s.LANOK = true
		s.Degraded = true
		s.WaitingForTxid = false
		s.LastPollAt = now
		s.LastPollError = msg
		s.LastObservedAt = time.Time{}
	})
	entry := PayloadLogEntry{
		At:        now,
		StationID: st.ID,
		LANOK:     true,
		Message:   msg,
	}
	if len(raw) > 0 {
		var rawMap interface{}
		if err := json.Unmarshal(raw, &rawMap); err == nil {
			entry.Raw = rawMap
		}
	}
	m.notePayload(entry)
	m.log.Info("tempest ingest skipped POST", "station", st.ID, "reason", "no_obs_time")
}

// tempestTestCaptureTimeout bounds how long the console Test listens for a
// datagram.
const tempestTestCaptureTimeout = 5 * time.Second

// TestTempestListen binds a temporary UDP socket and returns the first
// received epoch-bearing datagram, or an error if none arrives within the
// capture timeout. It is a one-shot link check, not a live listener: any
// datagram proves the hub is broadcasting, so it does not wait for the full
// obs_st report (which ships once per report interval).
func (m *Manager) TestTempestListen(ctx context.Context, st config.Station) (*Observation, error) {
	config.NormalizeStationDefaults(&st)
	if st.Type != config.StationTypeTempestUDP {
		return nil, fmt.Errorf("station type is not tempest_udp")
	}
	if strings.TrimSpace(st.ID) == "" {
		st.ID = "preview"
	}
	if err := config.ValidateStation(st); err != nil {
		return nil, err
	}

	udpAddr, err := net.ResolveUDPAddr("udp", st.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("tempest resolve listen addr: %w", err)
	}
	m.mu.Lock()
	hub := m.tempestHub
	m.mu.Unlock()

	conn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		if hub != nil {
			if la := hub.localAddr(); la != nil && la.Port == udpAddr.Port {
				return nil, fmt.Errorf("listen address is in use by the running Tempest listener; check Recent payloads, or pause the station to test")
			}
		}
		return nil, fmt.Errorf("tempest test listen: %w", err)
	}
	defer func() { _ = conn.Close() }()

	type result struct {
		obs *Observation
		err error
	}
	ch := make(chan result, 1)
	go func() {
		buf := make([]byte, tempestMaxDatagram)
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				ch <- result{nil, err}
				return
			}
			if want := st.SerialNumber; want != "" {
				var meta struct {
					Serial string `json:"serial_number"`
				}
				if json.Unmarshal(buf[:n], &meta) != nil || meta.Serial != want {
					continue
				}
			}
			obs, err := buildTempestObservation(st, buf[:n])
			if errors.Is(err, errTempestNoObsTime) {
				continue
			}
			ch <- result{obs, err}
			return
		}
	}()

	select {
	case r := <-ch:
		return r.obs, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(tempestTestCaptureTimeout):
		return nil, fmt.Errorf("no datagram received on %s within %s (is the hub broadcasting?)", st.ListenAddr, tempestTestCaptureTimeout)
	}
}
