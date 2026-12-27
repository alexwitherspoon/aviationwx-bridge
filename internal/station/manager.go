package station

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/bridgeapi"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/logger"
)

// WeatherPoster posts weather observations to the AviationWX bridge API.
type WeatherPoster interface {
	PostWeather(ctx context.Context, req bridgeapi.WeatherRequest) error
	APIConfigured() bool
}

// Manager runs LAN poll loops for configured stations and optionally posts weather.
type Manager struct {
	cfgService *config.Service
	poster     WeatherPoster
	log        *logger.Logger
	providers  map[string]Provider

	mu      sync.Mutex
	workers map[string]*stationWorker
	status  map[string]StationStatus
	ring    *outboundRing
	postMu  sync.Mutex // serializes flush + PostWeather across station workers

	// lastCatchupPost paces ring flush at ≤1 Hz per SourceID (separate from live).
	lastCatchupPost map[string]time.Time

	uplink *weatherUplink

	lanFailLogMu sync.Mutex
	lanFailLogAt map[string]time.Time

	catchupStop chan struct{}
	catchupDone chan struct{}
	stopOnce    sync.Once
	runCtx      context.Context
	runCancel   context.CancelFunc

	hub *interceptorHub // nil when no interceptor stations

	tempestHub *TempestHub // nil when no tempest stations

	// rebuildMu serializes hub teardown and republish across concurrent
	// SyncFromConfig callbacks. m.mu only brackets the pointer swap; the
	// stop/start/publish window it does not cover would otherwise let a
	// second sync stop or overwrite a hub the first sync just published.
	// Never held while calling a hub stop or start, so it cannot deadlock
	// with them.
	rebuildMu sync.Mutex

	syncMu       sync.Mutex // serializes whole SyncFromConfig passes
	mqttSources  map[string]*MQTTSource
	mqttLastEmit map[string]time.Time // guarded by mu; paces MQTT at ≤1 Hz per station
	gillSources  map[string]*GillSource
	gillLastEmit map[string]time.Time // guarded by mu; paces Gill at ≤1 Hz per station, at dispatch time

	// recentPayloads is an in-memory newest-first log for console (no disk).
	recentMu       sync.Mutex
	recentPayloads []PayloadLogEntry
}

// PayloadLogEntry is one line for the Weather page raw payload log (newest first).
type PayloadLogEntry struct {
	At         time.Time   `json:"at"`
	ObservedAt time.Time   `json:"observed_at,omitempty"`
	StationID  string      `json:"station_id"`
	LANOK      bool        `json:"lan_ok"`
	Posted     *bool       `json:"posted,omitempty"` // set when a weather POST was attempted
	Message    string      `json:"message,omitempty"`
	Raw        interface{} `json:"raw,omitempty"`
}

const (
	maxPayloadLog  = 40
	maxRawLogBytes = 4096
	// catchupTickInterval must be shorter than GlobalMinPollInterval so due
	// samples are not skipped an extra second when the ticker phase lands just
	// before the pace window.
	catchupTickInterval = 200 * time.Millisecond

	// tempestSilenceGrace is how long a routed Tempest station may go without
	// any UDP datagram before the watchdog marks it degraded. The console
	// broadcasts obs_st once per minute by default, and pre-175-firmware
	// power-save mode stretches that toward ~5 minutes, so the grace must
	// cover ~5 minutes of worst-case silence without degrading a healthy
	// station.
	tempestSilenceGrace = 8 * time.Minute
)

// ManagerConfig wires a Manager.
type ManagerConfig struct {
	ConfigService *config.Service
	Poster        WeatherPoster
	Log           *logger.Logger
}

// NewManager creates a station manager. Call SyncFromConfig to start workers.
func NewManager(cfg ManagerConfig) *Manager {
	log := cfg.Log
	if log == nil {
		log = logger.Default()
	}
	m := &Manager{
		cfgService: cfg.ConfigService,
		poster:     cfg.Poster,
		log:        log.With("component", "station"),
		providers: map[string]Provider{
			ProviderDavisWeatherLinkLive: NewDavis(),
			ProviderEcowittGateway:       NewEcowitt(),
			ProviderWeatherLinkIP:        NewWeatherLinkIP(),
		},
		workers:         make(map[string]*stationWorker),
		status:          make(map[string]StationStatus),
		ring:            newOutboundRing(),
		lastCatchupPost: make(map[string]time.Time),
		uplink:          newWeatherUplink(),
		lanFailLogAt:    make(map[string]time.Time),
		mqttSources:     make(map[string]*MQTTSource),
		mqttLastEmit:    make(map[string]time.Time),
		gillSources:     make(map[string]*GillSource),
		gillLastEmit:    make(map[string]time.Time),
		catchupStop:     make(chan struct{}),
		catchupDone:     make(chan struct{}),
	}
	m.ring.onSoftMaxDrop = func(dropped int) {
		m.log.Info("weather outbound ring SoftMax trimmed", "dropped", dropped, "cap", OutboundWeatherSoftMax)
	}
	m.runCtx, m.runCancel = context.WithCancel(context.Background())
	go m.runCatchup()
	return m
}

// SyncFromConfig starts, restarts, or stops poll workers, interceptor listen
// routes, and MQTT subscriptions. Serialized with syncMu so concurrent config
// notifications cannot interleave and let a stale snapshot resurrect a removed
// station.
func (m *Manager) SyncFromConfig() {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()

	// Shutdown has begun: do not reconcile, which could add a worker or MQTT
	// source after Stop has snapshotted them.
	select {
	case <-m.catchupStop:
		return
	default:
	}

	stations := m.cfgService.ListStations()
	wanted := make(map[string]config.Station, len(stations))
	for _, st := range stations {
		wanted[st.ID] = st
	}

	var toStop []*stationWorker

	m.mu.Lock()
	for id, w := range m.workers {
		st, ok := wanted[id]
		if !ok || !shouldRunPollWorker(st) || !samePollConfig(w.cfg, st) {
			toStop = append(toStop, w)
			delete(m.workers, id)
		}
	}
	m.mu.Unlock()

	for _, w := range toStop {
		w.stop()
	}

	m.mu.Lock()

	for id, st := range wanted {
		m.status[id] = m.statusFromConfig(st, m.status[id])
		if !st.Enabled {
			continue
		}
		if st.Type == config.StationTypeHTTPInterceptor {
			s := m.status[id]
			s.WaitingForTxid = false
			m.status[id] = s
			continue
		}
		if !shouldRunPollWorker(st) {
			continue
		}
		if _, running := m.workers[id]; running {
			continue
		}
		prov, err := m.providerFor(st.Type)
		if err != nil {
			m.log.Warn("unsupported station type", "station", id, "type", st.Type, "error", err)
			continue
		}
		w := newStationWorker(m, st, prov)
		m.workers[id] = w
		go w.run()
		m.log.Info("station poll started",
			"station", id,
			"type", st.Type,
			"host", st.Host,
			"interval_s", pollInterval(st).Seconds())
	}

	for id := range m.status {
		if _, ok := wanted[id]; !ok {
			delete(m.status, id)
		}
	}
	m.mu.Unlock()

	// Stop removed MQTT sources before the postMu prune so a delivery worker
	// cannot requeue a failed observation for a deleted station between the
	// prune and Stop. Stop drains the worker, so no in-flight delivery can
	// requeue after the prune.
	m.syncMQTTSources(wanted)

	// Same ordering for Gill: Stop drains the delivery worker, so a removed
	// station cannot requeue an observation for the ring after the prune.
	m.syncGillSources(wanted)

	// Hub syncs run before the postMu section: a rebuild stops the old hub,
	// and its in-flight post holds postMu for up to the post timeout. Running
	// the ring prune first would make the rebuild wait on that post, while the
	// ring prune only touches per-source ring state that the rebuild does not
	// need. The two sections use independent locks, so the order is free.
	m.syncInterceptorHub(wanted)
	m.syncTempestHub(wanted)

	m.postMu.Lock()
	keep := make(map[string]struct{}, len(wanted))
	for id := range wanted {
		keep[id] = struct{}{}
	}
	m.ring.RetainSources(keep)
	for id := range m.lastCatchupPost {
		if _, ok := wanted[id]; !ok {
			delete(m.lastCatchupPost, id)
		}
	}
	m.postMu.Unlock()
}

// syncInterceptorHub rebuilds the shared interceptor listener (own locking).
// All enabled interceptor stations must share one listen_addr; mismatched
// stations are skipped (not routed) so devices are never pointed at a dead bind.
// Active bind is the listen_addr of the lexicographically smallest station id
// so map iteration order cannot flip the bind across restarts.
func (m *Manager) syncInterceptorHub(wanted map[string]config.Station) {
	type candidate struct {
		id string
		st config.Station
	}
	var enabled []candidate
	for id, st := range wanted {
		if !st.Enabled || st.Type != config.StationTypeHTTPInterceptor {
			continue
		}
		config.NormalizeStationDefaults(&st)
		enabled = append(enabled, candidate{id: id, st: st})
	}
	sort.Slice(enabled, func(i, j int) bool { return enabled[i].id < enabled[j].id })

	routes := make(map[string]interceptorRoute)
	addr := ""
	if len(enabled) > 0 {
		addr = enabled[0].st.ListenAddr
	}
	for _, c := range enabled {
		st := c.st
		if st.ListenAddr != addr {
			m.log.Warn("interceptor listen_addr mismatch; station not routed",
				"station", st.ID, "want", st.ListenAddr, "using", addr)
			m.setStatus(st.ID, func(s *StationStatus) {
				s.Degraded = true
				s.LANOK = false
				s.LastPollError = fmt.Sprintf("listen_addr %q does not match active bind %q", st.ListenAddr, addr)
			})
			continue
		}
		path := st.ListenPath
		if prev, ok := routes[path]; ok {
			m.log.Warn("interceptor listen_path conflict; keeping first station",
				"path", path, "keep", prev.station.ID, "skip", st.ID)
			m.setStatus(st.ID, func(s *StationStatus) {
				s.Degraded = true
				s.LANOK = false
				s.LastPollError = fmt.Sprintf("listen_path %q already used by %s", path, prev.station.ID)
			})
			continue
		}
		routes[path] = interceptorRoute{station: st}
		// Clear stale routing/bind errors once the station is routable again.
		// LANOK stays false until the first device ingest (no poll loop).
		m.setStatus(st.ID, func(s *StationStatus) {
			if interceptorRoutingError(s.LastPollError) {
				s.Degraded = false
				s.LastPollError = ""
			}
		})
	}

	// Hold the rebuild lock across the stop/start/publish window below.
	// config.Service fires SyncFromConfig callbacks concurrently, and m.mu
	// only brackets the pointer swap; without this, two overlapping syncs
	// can stop or republish the same hub.
	m.rebuildMu.Lock()
	defer m.rebuildMu.Unlock()

	m.mu.Lock()
	old := m.hub
	if len(routes) == 0 {
		m.hub = nil
		m.mu.Unlock()
		if old != nil {
			old.stop()
			m.log.Info("interceptor listen stopped")
		}
		return
	}
	if old != nil && old.addr == addr && old.alive() {
		m.mu.Unlock()
		old.setRoutes(routes)
		return
	}
	m.hub = nil
	m.mu.Unlock()

	var pending []interceptorJob
	var lastEmit map[string]time.Time
	if old != nil {
		pending = old.takePending()
		lastEmit = old.snapshotLastEmit()
		old.stop()
	}

	hub := newInterceptorHub(m, addr)
	hub.setRoutes(routes)
	if lastEmit != nil {
		hub.restoreLastEmit(lastEmit)
	}
	if err := hub.start(); err != nil {
		m.log.Warn("interceptor listen failed", "addr", addr, "error", err)
		for _, route := range routes {
			stID := route.station.ID
			errMsg := fmt.Sprintf("interceptor listen failed on %s: %v", addr, err)
			m.setStatus(stID, func(s *StationStatus) {
				s.Degraded = true
				s.LANOK = false
				s.LastPollError = errMsg
			})
		}
		return
	}
	for _, job := range pending {
		hub.enqueue(job.station, job.obs)
	}
	m.mu.Lock()
	m.hub = hub
	m.mu.Unlock()
	m.log.Info("interceptor listen started", "addr", addr, "routes", len(routes))
}

// syncTempestHub rebuilds the shared Tempest UDP listener. Enabled stations
// must share one listen_addr (active bind is the lexicographically smallest
// station id); mismatched stations are not routed, so devices are never pointed
// at a dead bind.
func (m *Manager) syncTempestHub(wanted map[string]config.Station) {
	type candidate struct {
		id string
		st config.Station
	}
	var enabled []candidate
	for id, st := range wanted {
		if !st.Enabled || st.Type != config.StationTypeTempestUDP {
			continue
		}
		config.NormalizeStationDefaults(&st)
		enabled = append(enabled, candidate{id: id, st: st})
	}
	sort.Slice(enabled, func(i, j int) bool { return enabled[i].id < enabled[j].id })

	var routed []config.Station
	serialOwner := make(map[string]string)
	catchAllOwner := ""
	addr := ""
	if len(enabled) > 0 {
		addr = enabled[0].st.ListenAddr
	}
	for _, c := range enabled {
		st := c.st
		if st.ListenAddr != addr {
			m.log.Warn("tempest listen_addr mismatch; station not routed",
				"station", st.ID, "want", st.ListenAddr, "using", addr)
			m.setStatus(st.ID, func(s *StationStatus) {
				s.Degraded = true
				s.LANOK = false
				s.LastPollError = fmt.Sprintf("listen_addr %q does not match active bind %q", st.ListenAddr, addr)
			})
			continue
		}
		// The hub routes each datagram to a single station (first match per
		// serial, first empty-serial catch-all). Admitting a second station
		// that claims the same serial or the catch-all would silently starve
		// it, so mark it degraded the way the interceptor marks duplicate
		// listen paths.
		if prev, ok := serialOwner[st.SerialNumber]; ok {
			m.log.Warn("tempest serial conflict; keeping first station",
				"serial", st.SerialNumber, "keep", prev, "skip", st.ID)
			m.setStatus(st.ID, func(s *StationStatus) {
				s.Degraded = true
				s.LANOK = false
				s.LastPollError = fmt.Sprintf("serial %q already used by %s", st.SerialNumber, prev)
			})
			continue
		}
		if strings.TrimSpace(st.SerialNumber) == "" {
			if catchAllOwner != "" {
				m.log.Warn("tempest catch-all conflict; keeping first station",
					"keep", catchAllOwner, "skip", st.ID)
				m.setStatus(st.ID, func(s *StationStatus) {
					s.Degraded = true
					s.LANOK = false
					s.LastPollError = fmt.Sprintf("catch-all filter already used by %s", catchAllOwner)
				})
				continue
			}
			catchAllOwner = st.ID
		} else {
			serialOwner[st.SerialNumber] = st.ID
		}
		routed = append(routed, st)
		// Clear stale routing/bind errors once the station is routable again.
		// LANOK stays false until the first device ingest (no poll loop).
		m.setStatus(st.ID, func(s *StationStatus) {
			if tempestRoutingError(s.LastPollError) {
				s.Degraded = false
				s.LastPollError = ""
			}
		})
	}

	// Hold the rebuild lock across the stop/start/publish window below.
	// config.Service fires SyncFromConfig callbacks concurrently, and m.mu
	// only brackets the pointer swap; without this, two overlapping syncs
	// can stop or republish the same hub.
	m.rebuildMu.Lock()
	defer m.rebuildMu.Unlock()

	m.mu.Lock()
	old := m.tempestHub
	if len(routed) == 0 {
		m.tempestHub = nil
		m.mu.Unlock()
		if old != nil {
			old.stop()
			m.log.Info("tempest listen stopped")
		}
		return
	}
	if old != nil && old.addr == addr {
		m.mu.Unlock()
		old.setRoutes(routed)
		return
	}
	m.tempestHub = nil
	m.mu.Unlock()

	var pending []tempestJob
	var lastEmit map[string]time.Time
	if old != nil {
		pending = old.takePending()
		lastEmit = old.snapshotLastEmit()
		old.stop()
	}

	hub := newTempestHub(m)
	hub.setRoutes(routed)
	if lastEmit != nil {
		hub.restoreLastEmit(lastEmit)
	}
	if err := hub.start(addr); err != nil {
		m.log.Warn("tempest listen failed", "addr", addr, "error", err)
		for _, st := range routed {
			m.setStatus(st.ID, func(s *StationStatus) {
				s.Degraded = true
				s.LANOK = false
				s.LastPollError = fmt.Sprintf("tempest listen failed on %s: %v", addr, err)
			})
		}
		return
	}
	// Re-deliver pending jobs, but only for stations still routed by this sync:
	// a job whose station was de-routed must not post with the old config.
	routedIDs := make(map[string]struct{}, len(routed))
	for _, st := range routed {
		routedIDs[st.ID] = struct{}{}
	}
	for _, job := range pending {
		if _, ok := routedIDs[job.st.ID]; ok {
			hub.enqueue(job.st, job.obs)
		}
	}
	m.mu.Lock()
	m.tempestHub = hub
	m.mu.Unlock()
	m.log.Info("tempest listen started", "addr", addr, "stations", len(routed))
}

func interceptorRoutingError(msg string) bool {
	if msg == "" {
		return false
	}
	return strings.Contains(msg, "listen_addr") ||
		strings.Contains(msg, "listen_path") ||
		strings.Contains(msg, "interceptor listen failed")
}

func tempestRoutingError(msg string) bool {
	if msg == "" {
		return false
	}
	return strings.Contains(msg, "listen_addr") ||
		strings.Contains(msg, "tempest listen failed") ||
		strings.Contains(msg, "already used by")
}

// Stop halts all poll workers, the interceptor listener, MQTT subscriptions,
// and catch-up flush.
func (m *Manager) Stop() {
	m.stopOnce.Do(func() {
		m.runCancel()
		close(m.catchupStop)
	})

	// Serialize the snapshot with SyncFromConfig so no worker or MQTT source is
	// added after shutdown begins.
	m.syncMu.Lock()
	m.mu.Lock()
	toStop := make([]*stationWorker, 0, len(m.workers))
	for id, w := range m.workers {
		toStop = append(toStop, w)
		delete(m.workers, id)
	}
	hub := m.hub
	m.hub = nil
	tempestHub := m.tempestHub
	m.tempestHub = nil
	mqtt := make([]*MQTTSource, 0, len(m.mqttSources))
	for id, src := range m.mqttSources {
		mqtt = append(mqtt, src)
		delete(m.mqttSources, id)
	}
	gill := make([]*GillSource, 0, len(m.gillSources))
	for id, src := range m.gillSources {
		gill = append(gill, src)
		delete(m.gillSources, id)
	}
	m.mu.Unlock()
	m.syncMu.Unlock()
	for _, w := range toStop {
		w.stop()
	}
	if hub != nil {
		hub.stop()
	}
	if tempestHub != nil {
		tempestHub.stop()
	}
	for _, src := range mqtt {
		src.Stop()
	}
	for _, src := range gill {
		src.Stop()
	}
	<-m.catchupDone
}

// StatusSnapshot returns per-station runtime status.
func (m *Manager) StatusSnapshot() []StationStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]StationStatus, 0, len(m.status))
	queued := m.ring.Len()
	for _, st := range m.cfgService.ListStations() {
		s, ok := m.status[st.ID]
		if !ok {
			s = m.statusFromConfig(st, StationStatus{})
		}
		// One shared ring; same depth on every station status.
		s.OutboundQueued = queued
		out = append(out, s)
	}
	return out
}

// WeatherSubsystemHealth builds the weather subsystem block for API health.
func (m *Manager) WeatherSubsystemHealth() (bridgeapi.SubsystemHealth, bool) {
	stations := m.cfgService.ListStations()
	if len(stations) == 0 {
		return bridgeapi.SubsystemHealth{}, false
	}
	statuses := m.StatusSnapshot()
	lanOK := true
	postOK := true
	degraded := false
	waiting := 0
	enabled := 0
	for _, s := range statuses {
		if !s.Enabled {
			continue
		}
		enabled++
		if s.WaitingForTxid {
			waiting++
			continue
		}
		if !s.LANOK && !s.LastPollAt.IsZero() {
			lanOK = false
		}
		if s.Degraded {
			degraded = true
		}
		if s.LastPostError != "" && s.LastPostAt.IsZero() {
			postOK = false
		}
		if !s.LastPostAt.IsZero() && s.LastPostError != "" {
			postOK = false
		}
	}
	status := bridgeapi.StatusOperational
	if !lanOK {
		status = bridgeapi.StatusDown
	} else if enabled > 0 && (waiting == enabled || degraded) {
		status = bridgeapi.StatusDegraded
	} else if enabled > 0 && m.poster != nil && m.poster.APIConfigured() && !postOK {
		status = bridgeapi.StatusDegraded
	}
	queued := 0
	if len(statuses) > 0 {
		queued = statuses[0].OutboundQueued
	}
	detail := map[string]interface{}{
		"lan_ok":           lanOK,
		"stations_enabled": enabled,
		"waiting_for_txid": waiting,
		"outbound_queued":  queued,
		"wan_uplink_open":  m.uplink != nil && m.uplink.isOpen(),
		"degraded":         degraded,
	}
	if m.poster != nil {
		detail["api_configured"] = m.poster.APIConfigured()
	}
	return bridgeapi.SubsystemHealth{Status: status, Detail: detail}, true
}

// TestPoll runs a single poll (for console Test poll / ISS list). Does not require txid.
func (m *Manager) TestPoll(ctx context.Context, cfg config.Station) (*Observation, error) {
	NormalizeForPoll(&cfg)
	prov, err := m.providerFor(cfg.Type)
	if err != nil {
		return nil, err
	}
	return prov.Poll(ctx, cfg)
}

// RecentPayloads returns newest-first payload log lines.
func (m *Manager) RecentPayloads() []PayloadLogEntry {
	m.recentMu.Lock()
	defer m.recentMu.Unlock()
	out := make([]PayloadLogEntry, len(m.recentPayloads))
	copy(out, m.recentPayloads)
	return out
}

func (m *Manager) providerFor(typ string) (Provider, error) {
	p, ok := m.providers[typ]
	if !ok {
		return nil, fmt.Errorf("unsupported station type %q", typ)
	}
	return p, nil
}

func (m *Manager) statusFromConfig(st config.Station, prev StationStatus) StationStatus {
	prev.ID = st.ID
	prev.Name = st.Name
	prev.Type = st.Type
	prev.Enabled = st.Enabled
	prev.WaitingForTxid = st.Enabled &&
		st.Type == config.StationTypeDavisWeatherLinkLive &&
		st.Txid == nil
	return prev
}

func (m *Manager) setStatus(id string, mut func(*StationStatus)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.status[id]
	mut(&s)
	m.status[id] = s
}

func (m *Manager) notePayload(entry PayloadLogEntry) {
	entry.Raw = truncateRawForConsole(entry.Raw)
	m.recentMu.Lock()
	defer m.recentMu.Unlock()
	m.recentPayloads = append([]PayloadLogEntry{entry}, m.recentPayloads...)
	if len(m.recentPayloads) > maxPayloadLog {
		m.recentPayloads = m.recentPayloads[:maxPayloadLog]
	}
}

func truncateRawForConsole(raw interface{}) interface{} {
	if raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	if len(b) <= maxRawLogBytes {
		return raw
	}
	return map[string]interface{}{
		"_truncated": true,
		"_bytes":     len(b),
		"preview":    string(b[:maxRawLogBytes]),
	}
}

func (m *Manager) postObservation(ctx context.Context, st config.Station, obs *Observation) error {
	if m.poster == nil || !m.poster.APIConfigured() {
		return nil
	}
	req := weatherRequestFromObs(obs)
	m.postMu.Lock()
	defer m.postMu.Unlock()

	flushCtx, flushCancel := context.WithTimeout(ctx, weatherPostTimeout)
	m.flushRing(flushCtx)
	flushCancel()

	if !m.uplink.allowAttempt() {
		m.ring.Push(req)
		msg := "weather WAN unreachable; queued"
		m.setStatus(st.ID, func(s *StationStatus) {
			s.LastPostError = msg
		})
		return errors.New(msg)
	}

	liveCtx, liveCancel := context.WithTimeout(ctx, weatherPostTimeout)
	err := m.poster.PostWeather(liveCtx, req)
	liveCancel()
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		return m.handleWeatherPostErr(st.ID, req, err, true)
	}
	m.noteWeatherPostOK(st.ID)
	return nil
}

// flushRing posts at most one queued sample per SourceID per GlobalMinPollInterval.
// Catch-up budget is separate from live (worst case ~2 Hz/station). Caller holds postMu.
func (m *Manager) flushRing(ctx context.Context) {
	if m.poster == nil || !m.poster.APIConfigured() {
		return
	}
	// Do not consume a probe slot when there is nothing due to post.
	if !m.uplink.probeDue() {
		return
	}
	now := time.Now().UTC()
	ready := m.ring.PopReady(m.lastCatchupPost, now, GlobalMinPollInterval)
	if len(ready) == 0 {
		return
	}
	if !m.uplink.allowAttempt() {
		m.ring.PushFront(ready...)
		return
	}
	for i, req := range ready {
		if i > 0 && !m.uplink.allowAttempt() {
			m.ring.PushFront(ready[i:]...)
			return
		}
		postCtx, cancel := context.WithTimeout(ctx, weatherPostTimeout)
		err := m.poster.PostWeather(postCtx, req)
		cancel()
		// Stamp on attempt so a down API is not retried every live tick in the same second.
		m.lastCatchupPost[req.SourceID] = time.Now().UTC()
		if err != nil {
			if errors.Is(err, context.Canceled) {
				m.ring.PushFront(ready[i:]...)
				return
			}
			if isPermanentWeatherErr(err) {
				_ = m.handleWeatherPostErr(req.SourceID, req, err, false)
				continue
			}
			_ = m.handleWeatherPostErr(req.SourceID, req, err, false)
			m.ring.PushFront(ready[i:]...)
			return
		}
		m.noteWeatherPostOK(req.SourceID)
	}
}

func (m *Manager) noteWeatherPostOK(stationID string) {
	wasOpen := m.uplink.noteSuccess()
	if wasOpen {
		m.log.Info("weather WAN recovered - draining catch-up")
	}
	if m.uplink.isOpen() {
		// Invariant: a successful POST must close the breaker.
		m.log.Warn("weather uplink still open after successful POST", "station", stationID)
	}
	m.setStatus(stationID, func(s *StationStatus) {
		s.LastPostAt = time.Now().UTC()
		s.LastPostError = ""
	})
	m.mu.Lock()
	s := m.status[stationID]
	m.mu.Unlock()
	if s.LastPostError != "" {
		// Invariant: successful POST must clear last_post_error for this source.
		m.log.Warn("weather post status not cleared after successful POST",
			"station", stationID, "last_post_error", s.LastPostError)
	}
}

// healPostStatusAfterDrain clears stale WAN queue reasons once the ring is empty
// and the uplink is healthy. Permanent 4xx reasons are left for operators.
func (m *Manager) healPostStatusAfterDrain() {
	if m.uplink.isOpen() || m.ring.Len() != 0 {
		return
	}
	cleared := 0
	for _, st := range m.cfgService.ListStations() {
		m.mu.Lock()
		s := m.status[st.ID]
		m.mu.Unlock()
		if !staleWANPostReason(s.LastPostError) {
			continue
		}
		m.setStatus(st.ID, func(ss *StationStatus) {
			if staleWANPostReason(ss.LastPostError) {
				ss.LastPostError = ""
			}
		})
		cleared++
	}
	if cleared > 0 {
		m.log.Info("weather post status healed after catch-up drain", "stations", cleared)
	}
}

func staleWANPostReason(msg string) bool {
	if msg == "" {
		return false
	}
	if msg == "weather WAN unreachable; queued" {
		return true
	}
	// Transport-class leftovers from before breaker fail-fast.
	return strings.Contains(msg, "deadline exceeded") ||
		strings.Contains(msg, "bridge api request:") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "i/o timeout")
}

// handleWeatherPostErr updates uplink/status for a failed POST. When push is true, req is queued.
func (m *Manager) handleWeatherPostErr(stationID string, req bridgeapi.WeatherRequest, err error, push bool) error {
	if isPermanentWeatherErr(err) {
		m.setStatus(stationID, func(s *StationStatus) {
			s.LastPostError = err.Error()
		})
		m.log.Warn("weather POST rejected", "station", stationID, "error", err)
		return err
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	if opened := m.uplink.noteTransientFailure(); opened {
		m.log.Info("weather WAN unreachable - queueing", "station", stationID)
	} else {
		m.log.Debug("weather POST deferred", "station", stationID, "error", err)
	}
	if push {
		m.ring.Push(req)
	}
	m.setStatus(stationID, func(s *StationStatus) {
		s.LastPostError = err.Error()
	})
	return err
}

func (m *Manager) runCatchup() {
	defer close(m.catchupDone)
	t := time.NewTicker(catchupTickInterval)
	defer t.Stop()
	for {
		select {
		case <-m.catchupStop:
			return
		case <-t.C:
			m.tickCatchup()
		}
	}
}

func (m *Manager) tickCatchup() {
	// The watchdog runs on every tick, before the poster and ring gates:
	// a station that goes silent is a health event even when there is no
	// queued work and the poster is not configured.
	m.checkTempestSilence()
	if m.poster == nil || !m.poster.APIConfigured() {
		return
	}
	if m.ring.Len() == 0 {
		m.healPostStatusAfterDrain()
		return
	}
	ctx, cancel := context.WithTimeout(m.runCtx, weatherPostTimeout)
	defer cancel()
	m.postMu.Lock()
	m.flushRing(ctx)
	drained := m.ring.Len() == 0
	m.postMu.Unlock()
	if !m.uplink.isOpen() && drained {
		m.healPostStatusAfterDrain()
	}
}

// checkTempestSilence degrades routed Tempest stations that received data
// and then went quiet. Tempest is push/UDP: a dead console produces no poll
// error to notice, so without this a disconnected station keeps LANOK=true
// forever. A station that never sent anything (LastPollAt zero) is not
// degraded; it is simply waiting for its first report.
func (m *Manager) checkTempestSilence() {
	m.mu.Lock()
	hub := m.tempestHub
	m.mu.Unlock()
	if hub == nil {
		return
	}
	routed := hub.routedStationIDs()
	now := time.Now().UTC()
	for _, id := range routed {
		m.mu.Lock()
		s := m.status[id]
		m.mu.Unlock()
		if s.LastPollAt.IsZero() || now.Sub(s.LastPollAt) < tempestSilenceGrace {
			continue
		}
		err := fmt.Errorf("no UDP data for %s (last report %s)", tempestSilenceGrace, s.LastPollAt.UTC().Format(time.RFC3339))
		m.setStatus(id, func(s *StationStatus) {
			s.LANOK = false
			s.Degraded = true
			s.LastPollError = err.Error()
		})
		m.noteTempestSilence(id, err)
	}
}

// noteTempestSilence logs a degraded-for-silence station at most once a
// minute, mirroring noteLANPollOutcome so the 200ms tick does not spam.
func (m *Manager) noteTempestSilence(stationID string, err error) {
	m.lanFailLogMu.Lock()
	last := m.lanFailLogAt[stationID]
	now := time.Now()
	shouldInfo := last.IsZero() || now.Sub(last) >= time.Minute
	if shouldInfo {
		m.lanFailLogAt[stationID] = now
	}
	m.lanFailLogMu.Unlock()
	if shouldInfo {
		m.log.Info("tempest station silent", "station", stationID, "error", err)
		return
	}
	m.log.Debug("tempest station silent", "station", stationID, "error", err)
}

func weatherRequestFromObs(obs *Observation) bridgeapi.WeatherRequest {
	return bridgeapi.WeatherRequest{
		ObservedAt:   obs.ObservedAt,
		SourceID:     obs.SourceID,
		Provider:     obs.Provider,
		ProviderMeta: obs.ProviderMeta,
		// sample intentionally omitted - core owns units from provider_meta.raw
	}
}

type stationWorker struct {
	mgr    *Manager
	cfg    config.Station
	prov   Provider
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

func newStationWorker(mgr *Manager, cfg config.Station, prov Provider) *stationWorker {
	ctx, cancel := context.WithCancel(context.Background())
	return &stationWorker{
		mgr:    mgr,
		cfg:    cfg,
		prov:   prov,
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
	}
}

func (w *stationWorker) stop() {
	w.cancel()
	<-w.done
}

func (w *stationWorker) run() {
	defer close(w.done)

	interval := pollInterval(w.cfg)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	w.tick(w.ctx)

	for {
		select {
		case <-w.ctx.Done():
			return
		case <-ticker.C:
			w.tick(w.ctx)
		}
	}
}

func (w *stationWorker) tick(ctx context.Context) {
	pollCtx, cancel := context.WithTimeout(ctx, LANPollTimeout+2*time.Second)
	defer cancel()

	obs, err := w.prov.Poll(pollCtx, w.cfg)
	now := time.Now().UTC()
	if err != nil {
		// Providers may return a partial Observation with an error (e.g. Davis
		// HTTP OK but configured txid absent). That is LAN reachable / degraded,
		// not down - keep raw for operator diagnosis.
		lanOK := obs != nil
		w.mgr.setStatus(w.cfg.ID, func(s *StationStatus) {
			s.LANOK = lanOK
			s.Degraded = lanOK
			s.LastPollAt = now
			s.LastPollError = err.Error()
			s.WaitingForTxid = false
			if obs != nil {
				s.LastObservedAt = obs.ObservedAt
			}
		})
		entry := PayloadLogEntry{
			At:        now,
			StationID: w.cfg.ID,
			LANOK:     lanOK,
			Message:   err.Error(),
		}
		if obs != nil {
			entry.ObservedAt = obs.ObservedAt
			if obs.ProviderMeta != nil {
				entry.Raw = obs.ProviderMeta["raw"]
			}
		}
		w.mgr.notePayload(entry)
		w.mgr.noteLANPollOutcome(w.cfg.ID, lanOK, err)
		return
	}

	w.mgr.setStatus(w.cfg.ID, func(s *StationStatus) {
		s.LANOK = true
		s.LastPollAt = now
		s.WaitingForTxid = w.cfg.Type == config.StationTypeDavisWeatherLinkLive && w.cfg.Txid == nil
		s.Degraded = obs.ObservedAt.IsZero()
		s.LastPollError = ""
		s.LastObservedAt = obs.ObservedAt
	})

	entry := PayloadLogEntry{
		At:         now,
		ObservedAt: obs.ObservedAt,
		StationID:  w.cfg.ID,
		LANOK:      true,
	}
	if obs.ProviderMeta != nil {
		entry.Raw = obs.ProviderMeta["raw"]
	}

	// Station timestamp required for POST. Gap is safer than inventing observed_at.
	if obs.ObservedAt.IsZero() {
		msg := "missing observation timestamp (station ts); skipped weather POST"
		w.mgr.setStatus(w.cfg.ID, func(s *StationStatus) {
			s.Degraded = true
			s.LastPollError = msg
			s.LastObservedAt = time.Time{}
		})
		entry.Message = msg
		w.mgr.notePayload(entry)
		w.mgr.log.Info("station poll skipped POST", "station", w.cfg.ID, "reason", "missing_ts")
		return
	}

	if w.mgr.poster != nil && w.mgr.poster.APIConfigured() {
		// Fresh timeout: pollCtx may be nearly spent after a slow Davis fetch.
		postCtx, postCancel := context.WithTimeout(ctx, weatherPostTimeout)
		postErr := w.mgr.postObservation(postCtx, w.cfg, obs)
		postCancel()
		posted := postErr == nil
		entry.Posted = &posted
		if postErr != nil {
			entry.Message = postErr.Error()
		}
	}

	w.mgr.notePayload(entry)
}

func (m *Manager) noteLANPollOutcome(stationID string, lanOK bool, err error) {
	if lanOK {
		m.log.Debug("station poll degraded", "station", stationID, "error", err)
		return
	}
	m.lanFailLogMu.Lock()
	last := m.lanFailLogAt[stationID]
	now := time.Now()
	shouldInfo := last.IsZero() || now.Sub(last) >= time.Minute
	if shouldInfo {
		m.lanFailLogAt[stationID] = now
	}
	m.lanFailLogMu.Unlock()
	if shouldInfo {
		m.log.Info("station LAN unreachable", "station", stationID, "error", err)
		return
	}
	m.log.Debug("station LAN unreachable", "station", stationID, "error", err)
}

func pollInterval(st config.Station) time.Duration {
	sec := st.PollIntervalSeconds
	if sec <= 0 {
		switch st.Type {
		case config.StationTypeEcowittGateway:
			sec = config.DefaultEcowittPollIntervalSeconds
		case config.StationTypeWeatherLinkIP:
			sec = config.DefaultWeatherLinkIPPollIntervalSeconds
		default:
			sec = config.DefaultDavisPollIntervalSeconds
		}
	}
	d := time.Duration(sec) * time.Second
	minSec := config.DefaultDavisPollIntervalSeconds
	if st.Type == config.StationTypeEcowittGateway {
		minSec = config.DefaultEcowittPollIntervalSeconds
	}
	if st.Type == config.StationTypeWeatherLinkIP {
		minSec = config.DefaultWeatherLinkIPPollIntervalSeconds
	}
	if (st.Type == config.StationTypeDavisWeatherLinkLive || st.Type == config.StationTypeEcowittGateway || st.Type == config.StationTypeWeatherLinkIP) &&
		d < time.Duration(minSec)*time.Second {
		d = time.Duration(minSec) * time.Second
	}
	if d < GlobalMinPollInterval {
		d = GlobalMinPollInterval
	}
	return d
}

// shouldRunPollWorker reports whether SyncFromConfig should keep a poll loop.
func shouldRunPollWorker(st config.Station) bool {
	if !st.Enabled {
		return false
	}
	switch st.Type {
	case config.StationTypeDavisWeatherLinkLive:
		return st.Txid != nil
	case config.StationTypeEcowittGateway, config.StationTypeWeatherLinkIP:
		return strings.TrimSpace(st.Host) != ""
	default:
		return false
	}
}

func samePollConfig(a, b config.Station) bool {
	if a.Host != b.Host || a.Type != b.Type || a.Enabled != b.Enabled {
		return false
	}
	if a.PollIntervalSeconds != b.PollIntervalSeconds {
		return false
	}
	if (a.Txid == nil) != (b.Txid == nil) {
		return false
	}
	if a.Txid != nil && b.Txid != nil && *a.Txid != *b.Txid {
		return false
	}
	return true
}

// NormalizeForPoll applies station defaults before a one-shot Test poll.
func NormalizeForPoll(st *config.Station) {
	config.NormalizeStationDefaults(st)
}
