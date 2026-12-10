package station

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/bridgeapi"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

func TestTempestStatusDatagramDoesNotDegrade(t *testing.T) {
	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Catch-all station (no serial filter) receives every datagram.
	if _, err := svc.AddStation(config.Station{
		ID:         "station-tempest",
		Name:       "Tempest",
		Type:       config.StationTypeTempestUDP,
		Enabled:    true,
		ListenAddr: "127.0.0.1:0",
	}); err != nil {
		t.Fatal(err)
	}
	poster := &fakePoster{configured: true}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	mgr.SyncFromConfig()
	defer mgr.Stop()

	if mgr.tempestHub == nil {
		t.Fatal("tempest hub not started")
	}
	mgr.tempestHub.handleDatagram([]byte(`{"serial_number":"AR-00004049","type":"device_status","hub_sn":"HB-00000001","timestamp":1510855923,"uptime":2189,"voltage":3.50}`))

	for _, s := range mgr.StatusSnapshot() {
		if s.ID != "station-tempest" {
			continue
		}
		if s.Degraded {
			t.Fatalf("station degraded by status-only datagram: %q", s.LastPollError)
		}
		return
	}
	t.Fatal("station-tempest missing from status")
}

func TestTempestUDPListenerPostsObservation(t *testing.T) {
	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.AddStation(config.Station{
		ID:         "station-tempest",
		Name:       "Tempest",
		Type:       config.StationTypeTempestUDP,
		Enabled:    true,
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatal(err)
	}

	poster := &fakePoster{configured: true}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	mgr.SyncFromConfig()
	defer mgr.Stop()

	if mgr.tempestHub == nil || mgr.tempestHub.localAddr() == nil {
		t.Fatal("tempest hub not started")
	}
	addr := mgr.tempestHub.localAddr()

	conn, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(`{"serial_number":"ST-00000512","type":"obs_st","hub_sn":"HB-00013030","obs":[[1588948614,0.18,0.22,0.27,144,6,1017.57,22.37,50.26,328,0.03,3,0.0,0,0,0,2.410,1]],"firmware_revision":129}`)); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		poster.mu.Lock()
		n := len(poster.posts)
		poster.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	poster.mu.Lock()
	defer poster.mu.Unlock()
	if len(poster.posts) == 0 {
		t.Fatal("expected weather POST from UDP datagram")
	}
	got := poster.posts[0]
	if got.SourceID != st.ID {
		t.Errorf("source_id = %s", got.SourceID)
	}
	if got.Provider != ProviderTempestUDP {
		t.Errorf("provider = %s", got.Provider)
	}
	if got.ObservedAt.Unix() != 1588948614 {
		t.Errorf("observed_at epoch = %d", got.ObservedAt.Unix())
	}
	if got.ProviderMeta == nil || got.ProviderMeta["raw"] == nil {
		t.Error("expected provider_meta.raw on wire")
	}
}

// TestTempestMalformedObsStDegrades: an obs_st that carries no observation
// epoch is a malformed full report, not a status heartbeat. The station is
// reachable (LANOK stays true) but the report is unusable, so it is marked
// degraded and the POST is skipped instead of the station silently staying
// healthy. A following valid report recovers it.
func TestTempestMalformedObsStDegrades(t *testing.T) {
	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddStation(config.Station{
		ID:         "station-tempest",
		Name:       "Tempest",
		Type:       config.StationTypeTempestUDP,
		Enabled:    true,
		ListenAddr: "127.0.0.1:0",
	}); err != nil {
		t.Fatal(err)
	}
	poster := &fakePoster{configured: true}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	mgr.SyncFromConfig()
	defer mgr.Stop()

	if mgr.tempestHub == nil {
		t.Fatal("tempest hub not started")
	}
	statusFor := func(id string) *StationStatus {
		snaps := mgr.StatusSnapshot()
		for i := range snaps {
			if snaps[i].ID == id {
				return &snaps[i]
			}
		}
		return nil
	}

	// obs_st with no obs/ob/evt array: no observation epoch.
	mgr.tempestHub.handleDatagram([]byte(`{"serial_number":"ST-00000512","type":"obs_st","hub_sn":"HB-00013030","firmware_revision":129}`))

	s := statusFor("station-tempest")
	if s == nil {
		t.Fatal("station-tempest missing from status")
	}
	if !s.LANOK {
		t.Error("LANOK should stay true: the hub is reachable")
	}
	if !s.Degraded {
		t.Error("station should be degraded by a malformed obs_st")
	}
	if s.LastPollError == "" || !strings.Contains(s.LastPollError, "no observation time") {
		t.Errorf("LastPollError = %q, want a no-observation-time message", s.LastPollError)
	}
	if !s.LastObservedAt.IsZero() {
		t.Errorf("LastObservedAt = %v, want zero (no usable observation)", s.LastObservedAt)
	}
	if s.WaitingForTxid {
		t.Error("WaitingForTxid should be false")
	}
	poster.mu.Lock()
	nPosts := len(poster.posts)
	poster.mu.Unlock()
	if nPosts != 0 {
		t.Errorf("no weather POST expected for a malformed obs_st, got %d", nPosts)
	}

	// A following valid report recovers the station.
	mgr.tempestHub.handleDatagram([]byte(`{"serial_number":"ST-00000512","type":"obs_st","hub_sn":"HB-00013030","obs":[[1588948614,0.18,0.22,0.27,144,6,1017.57,22.37,50.26,328,0.03,3,0.0,0,0,0,2.410,1]],"firmware_revision":129}`))
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		s = statusFor("station-tempest")
		if s != nil && !s.Degraded && s.LANOK {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	s = statusFor("station-tempest")
	if s == nil {
		t.Fatal("station-tempest missing from status after recovery")
	}
	if s.Degraded {
		t.Errorf("station should recover after a valid report: %q", s.LastPollError)
	}
	if s.LastObservedAt.Unix() != 1588948614 {
		t.Errorf("recovered LastObservedAt epoch = %d, want 1588948614", s.LastObservedAt.Unix())
	}
}

// TestTempestHubSkipsPartialDatagrams: rapid_wind arrives every couple of
// seconds while obs_st ships once per report interval. The core keeps one
// latest record per source, so only obs_st may be posted; a partial record
// would displace it and drop temperature, humidity, and pressure.
func TestTempestHubSkipsPartialDatagrams(t *testing.T) {
	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.AddStation(config.Station{
		ID:         "station-tempest",
		Name:       "Tempest",
		Type:       config.StationTypeTempestUDP,
		Enabled:    true,
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatal(err)
	}

	poster := &fakePoster{configured: true}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	mgr.SyncFromConfig()
	defer mgr.Stop()

	if mgr.tempestHub == nil || mgr.tempestHub.localAddr() == nil {
		t.Fatal("tempest hub not started")
	}
	conn, err := net.DialUDP("udp", nil, mgr.tempestHub.localAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	partials := []string{
		`{"serial_number":"SK-00008453","type":"rapid_wind","hub_sn":"HB-00000001","ob":[1493322445,2.3,128]}`,
		`{"serial_number":"SK-00008453","type":"obs_sky","hub_sn":"HB-00000001","obs":[[1493321340,9000,10,0.0,2.6,4.6,7.4,187,3.12,1,130,null,0,3]]}`,
		`{"serial_number":"ST-00000512","type":"obs_air","hub_sn":"HB-00013030","obs":[[1493321340,1017.57,22.37,50.26]]}`,
	}
	for _, p := range partials {
		if _, err := conn.Write([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(300 * time.Millisecond) // let the read loop drain the partials

	if _, err := conn.Write([]byte(`{"serial_number":"ST-00000512","type":"obs_st","hub_sn":"HB-00013030","obs":[[1588948614,0.18,0.22,0.27,144,6,1017.57,22.37,50.26,328,0.03,3,0.0,0,0,0,2.410,1]],"firmware_revision":129}`)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		poster.mu.Lock()
		n := len(poster.posts)
		poster.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	poster.mu.Lock()
	defer poster.mu.Unlock()
	if len(poster.posts) != 1 {
		t.Fatalf("posts = %d, want exactly 1 (the obs_st)", len(poster.posts))
	}
	rawMap, _ := poster.posts[0].ProviderMeta["raw"].(map[string]json.RawMessage)
	var rawType string
	_ = json.Unmarshal(rawMap["type"], &rawType)
	if rawType != "obs_st" {
		t.Errorf("posted raw type = %q, want obs_st", rawType)
	}
	for _, s := range mgr.StatusSnapshot() {
		if s.ID != st.ID {
			continue
		}
		if s.Degraded {
			t.Fatalf("station degraded by partial datagram: %q", s.LastPollError)
		}
		if !s.LANOK {
			t.Fatal("station not marked LAN OK after the full report")
		}
		return
	}
	t.Fatal("station-tempest missing from status")
}

// TestTempestHubLatestWinsUnderSlowPost: live POSTs are paced at <=1 Hz per
// station, and while a post is in flight the hub keeps one latest-wins
// pending job per station. A report inside the window is dropped; reports
// after the window coalesce into the single pending job, so a slow upstream
// never queues a backlog of stale reports.
func TestTempestHubLatestWinsUnderSlowPost(t *testing.T) {
	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	poster := &blockingPoster{configured: true, release: release, posts: make([]bridgeapi.WeatherRequest, 0)}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	defer mgr.Stop()

	if _, err := svc.AddStation(config.Station{
		ID:         "station-tempest",
		Name:       "Tempest",
		Type:       config.StationTypeTempestUDP,
		Enabled:    true,
		ListenAddr: "127.0.0.1:0",
	}); err != nil {
		t.Fatal(err)
	}
	mgr.SyncFromConfig()

	var hub *TempestHub
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		hub = mgr.tempestHub
		ready := hub != nil && hub.localAddr() != nil
		mgr.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if hub == nil || hub.localAddr() == nil {
		t.Fatal("tempest hub not started")
	}

	conn, err := net.DialUDP("udp", nil, hub.localAddr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	send := func(epoch int64) {
		t.Helper()
		dg := fmt.Sprintf(`{"serial_number":"ST-00000512","type":"obs_st","hub_sn":"HB-00013030","obs":[[%d,0.18,0.22,0.27,144,6,1017.57,22.37,50.26,328,0.03,3,0.0,0,0,0,2.410,1]],"firmware_revision":129}`, epoch)
		if _, err := conn.Write([]byte(dg)); err != nil {
			t.Fatal(err)
		}
	}

	// First report enters the worker and blocks inside PostWeather.
	send(1000)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		poster.mu.Lock()
		n := poster.entered
		poster.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	poster.mu.Lock()
	nEntered := poster.entered
	poster.mu.Unlock()
	if nEntered < 1 {
		t.Fatal("expected the first report to reach PostWeather")
	}

	// Still inside the 1 Hz window: dropped, not enqueued.
	send(2000)

	// After the window, pending is latest-wins while the first post is blocked.
	time.Sleep(GlobalMinPollInterval + 50*time.Millisecond)
	send(3000)
	time.Sleep(GlobalMinPollInterval + 50*time.Millisecond)
	send(4000)

	close(release)

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		poster.mu.Lock()
		n := len(poster.posts)
		poster.mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	poster.mu.Lock()
	defer poster.mu.Unlock()
	if len(poster.posts) < 2 {
		t.Fatalf("expected at least 2 posts (in-flight + latest), got %d", len(poster.posts))
	}
	if len(poster.posts) > 3 {
		t.Fatalf("expected latest-wins to bound posts, got %d", len(poster.posts))
	}
	first, ok := tempestPostEpoch(poster.posts[0])
	if !ok || first != 1000 {
		t.Fatalf("first post should be the in-flight report (epoch 1000), got %d", first)
	}
	last, ok := tempestPostEpoch(poster.posts[len(poster.posts)-1])
	if !ok {
		t.Fatalf("last post has no obs epoch: %#v", poster.posts[len(poster.posts)-1].ProviderMeta)
	}
	if last != 4000 {
		t.Fatalf("last post should be the latest pending report (epoch 4000), got %d", last)
	}
}

// tempestPostEpoch returns the observation epoch (obs[0][0]) of a posted
// tempest report.
func tempestPostEpoch(req bridgeapi.WeatherRequest) (int64, bool) {
	raw, ok := req.ProviderMeta["raw"].(map[string]json.RawMessage)
	if !ok {
		return 0, false
	}
	var obs []interface{}
	if err := json.Unmarshal(raw["obs"], &obs); err != nil || len(obs) == 0 {
		return 0, false
	}
	row, ok := obs[0].([]interface{})
	if !ok || len(row) == 0 {
		return 0, false
	}
	f, ok := row[0].(float64)
	if !ok {
		return 0, false
	}
	return int64(f), true
}

// TestTempestHubRebuildCarriesPendingAndDropsDerouted: a listen_addr change
// that moves the active bind forces a hub rebuild. Pending jobs are carried
// across to the new hub and re-delivered, but only for stations still routed
// by the same sync. A station de-routed by the mismatch must not post a stale
// job. The in-flight report on the old hub is aborted by the rebuild's
// postCancel, so it never posts; only the carried pending posts.
func TestTempestHubRebuildCarriesPendingAndDropsDerouted(t *testing.T) {
	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	poster := &blockingPoster{configured: true, release: release, posts: make([]bridgeapi.WeatherRequest, 0)}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	defer mgr.Stop()

	ln1, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	addr1 := ln1.LocalAddr().String()
	_ = ln1.Close()

	// Two stations on the same addr with distinct serials so both route on the
	// first sync (two empty catch-alls would trip the catch-all conflict).
	if _, err := svc.AddStation(config.Station{
		ID:           "station-a",
		Name:         "A",
		Type:         config.StationTypeTempestUDP,
		Enabled:      true,
		ListenAddr:   addr1,
		SerialNumber: "ST-A",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddStation(config.Station{
		ID:           "station-b",
		Name:         "B",
		Type:         config.StationTypeTempestUDP,
		Enabled:      true,
		ListenAddr:   addr1,
		SerialNumber: "ST-B",
	}); err != nil {
		t.Fatal(err)
	}
	mgr.SyncFromConfig()

	var hub *TempestHub
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		hub = mgr.tempestHub
		ready := hub != nil && hub.localAddr() != nil
		mgr.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if hub == nil || hub.localAddr() == nil {
		t.Fatal("tempest hub not started")
	}

	datagram := func(serial string, epoch int64) []byte {
		return []byte(fmt.Sprintf(`{"serial_number":"%s","type":"obs_st","hub_sn":"HB-00013030","obs":[[%d,0.18,0.22,0.27,144,6,1017.57,22.37,50.26,328,0.03,3,0.0,0,0,0,2.410,1]],"firmware_revision":129}`, serial, epoch))
	}

	// Recent epochs keep a timed-out post inside the ring's 10-min retain
	// window, so catch-up can re-post it if the postMu race delays the
	// rebuild past the 15s post timeout.
	base := time.Now().Unix()

	// A's first report enters the worker and blocks inside PostWeather.
	// release stays unclosed through the rebuild: the rebuild's postCancel
	// aborts the in-flight post, so it never appends to poster.posts.
	hub.handleDatagram(datagram("ST-A", base-30))
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		poster.mu.Lock()
		n := poster.entered
		poster.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	poster.mu.Lock()
	nEntered := poster.entered
	poster.mu.Unlock()
	if nEntered < 1 {
		t.Fatal("expected A's first report to reach PostWeather")
	}

	// After the 1 Hz window, A's newer report and B's report go to pending
	// while A's first post is still blocked.
	time.Sleep(GlobalMinPollInterval + 50*time.Millisecond)
	hub.handleDatagram(datagram("ST-A", base-20))
	hub.handleDatagram(datagram("ST-B", base-10))

	// Move A's listen addr to a fresh port. A sorts first, so the active bind
	// becomes addr2 and B is de-routed by the mismatch; the addr change forces
	// a rebuild.
	ln2, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	addr2 := ln2.LocalAddr().String()
	_ = ln2.Close()

	if err := svc.UpdateStation("station-a", func(s *config.Station) error {
		s.ListenAddr = addr2
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The rebuild's postCancel aborts A's in-flight post, so old.stop()
	// returns promptly without release closing.
	mgr.SyncFromConfig()

	// Let the carried pending post complete; the aborted A:base-30 already
	// returned, so this only unblocks the new hub's A:base-20.
	close(release)

	// A:base-20 is posted by the new hub's worker after the rebuild.
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		poster.mu.Lock()
		has := false
		for _, p := range poster.posts {
			if e, ok := tempestPostEpoch(p); ok && e == base-20 {
				has = true
				break
			}
		}
		poster.mu.Unlock()
		if has {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	poster.mu.Lock()
	posts := append([]bridgeapi.WeatherRequest(nil), poster.posts...)
	poster.mu.Unlock()

	// Exactly one post: the carried pending (A:base-20). The aborted
	// A:base-30 and the de-routed B:base-10 must not post.
	if len(posts) != 1 {
		for i, p := range posts {
			e, _ := tempestPostEpoch(p)
			t.Logf("post[%d] source=%s epoch=%d", i, p.SourceID, e)
		}
		t.Fatalf("expected exactly 1 post (A:base-20 carried), got %d", len(posts))
	}
	only, ok := tempestPostEpoch(posts[0])
	if !ok || only != base-20 {
		t.Fatalf("post should be the carried pending (epoch base-20), got %d", only)
	}
	if posts[0].SourceID != "station-a" {
		t.Fatalf("expected the post to be station-a, got source_id %s", posts[0].SourceID)
	}

	statusFor := func(id string) *StationStatus {
		snaps := mgr.StatusSnapshot()
		for i := range snaps {
			if snaps[i].ID == id {
				return &snaps[i]
			}
		}
		return nil
	}
	b := statusFor("station-b")
	if b == nil {
		t.Fatal("no status for station-b")
	}
	if !b.Degraded {
		t.Error("station-b should be degraded after de-route")
	}
	if !strings.Contains(b.LastPollError, "listen_addr") {
		t.Errorf("station-b LastPollError should mention listen_addr, got %q", b.LastPollError)
	}
	a := statusFor("station-a")
	if a == nil {
		t.Fatal("no status for station-a")
	}
	if a.Degraded {
		t.Errorf("station-a should not be degraded, got LastPollError %q", a.LastPollError)
	}
}

// TestTempestHubStopAbortsInFlightPost: stop() must not hold teardown on the
// post timeout while a post is in flight. stop's postCancel aborts the
// in-flight post, so stop returns promptly and the aborted post never appends
// to the poster.
func TestTempestHubStopAbortsInFlightPost(t *testing.T) {
	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	poster := &blockingPoster{configured: true, release: release, posts: make([]bridgeapi.WeatherRequest, 0)}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	defer mgr.Stop()

	// Catch-all station (no serial filter) receives every obs_st datagram.
	if _, err := svc.AddStation(config.Station{
		ID:         "station-tempest",
		Name:       "Tempest",
		Type:       config.StationTypeTempestUDP,
		Enabled:    true,
		ListenAddr: "127.0.0.1:0",
	}); err != nil {
		t.Fatal(err)
	}
	mgr.SyncFromConfig()

	var hub *TempestHub
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		hub = mgr.tempestHub
		ready := hub != nil && hub.localAddr() != nil
		mgr.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if hub == nil || hub.localAddr() == nil {
		t.Fatal("tempest hub not started")
	}

	datagram := []byte(`{"serial_number":"ST-A","type":"obs_st","hub_sn":"HB-00013030","obs":[[1000,0.18,0.22,0.27,144,6,1017.57,22.37,50.26,328,0.03,3,0.0,0,0,0,2.410,1]],"firmware_revision":129}`)

	// The report enters the worker and blocks inside PostWeather (release
	// stays unclosed), so the post is in flight when stop() runs.
	hub.handleDatagram(datagram)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		poster.mu.Lock()
		n := poster.entered
		poster.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	poster.mu.Lock()
	nEntered := poster.entered
	poster.mu.Unlock()
	if nEntered < 1 {
		t.Fatal("expected the report to reach PostWeather")
	}

	// stop() must abort the in-flight post and return promptly, not hold on
	// the post timeout (weatherPostTimeout = 15s).
	stopped := time.Now()
	hub.stop()
	if elapsed := time.Since(stopped); elapsed > 5*time.Second {
		t.Fatalf("stop() took %v; expected it to abort the in-flight post promptly", elapsed)
	}

	// The aborted post returned without appending, so the poster saw no posts.
	close(release)
	poster.mu.Lock()
	posts := append([]bridgeapi.WeatherRequest(nil), poster.posts...)
	entered := poster.entered
	poster.mu.Unlock()
	if len(posts) != 0 {
		for i, p := range posts {
			e, _ := tempestPostEpoch(p)
			t.Logf("post[%d] source=%s epoch=%d", i, p.SourceID, e)
		}
		t.Fatalf("expected no posts (in-flight post aborted), got %d", len(posts))
	}
	if entered < 1 {
		t.Fatalf("expected the post to have entered PostWeather, entered=%d", entered)
	}
}

// TestTempestListenEmptyIDUsesPreview covers the station test path (TestTempestListen),
// which is called with a station that has not been persisted yet, so its ID is empty.
// It must not fail validation and must capture under the "preview" ID, mirroring
// PreviewInterceptorRequest.
func TestTempestListenEmptyIDUsesPreview(t *testing.T) {
	mgr := NewManager(ManagerConfig{})
	defer mgr.Stop()

	// Grab a free port so the test does not depend on a hardcoded one.
	probe, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	port := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()

	st := config.Station{
		ID:         "",
		Name:       "Tempest",
		Type:       config.StationTypeTempestUDP,
		ListenAddr: fmt.Sprintf("127.0.0.1:%d", port),
	}

	// Send an obs_st datagram in a loop until the test listener binds. UDP writes
	// to an unbound port are dropped, so the first datagram that lands is the one
	// the capture loop sees.
	stopSend := make(chan struct{})
	go func() {
		addr, err := net.ResolveUDPAddr("udp", st.ListenAddr)
		if err != nil {
			return
		}
		conn, err := net.DialUDP("udp", nil, addr)
		if err != nil {
			return
		}
		defer conn.Close()
		payload := []byte(`{"serial_number":"ST-00000512","type":"obs_st","hub_sn":"HB-00013030","obs":[[1588948614,0.18,0.22,0.27,144,6,1017.57,22.37,50.26,328,0.03,3,0.0,0,0,0,2.410,1]],"firmware_revision":129}`)
		for {
			select {
			case <-stopSend:
				return
			default:
			}
			_, _ = conn.Write(payload)
			time.Sleep(10 * time.Millisecond)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	obs, err := mgr.TestTempestListen(ctx, st)
	close(stopSend)
	if err != nil {
		t.Fatalf("TestTempestListen with empty ID: %v", err)
	}
	if obs.SourceID != "preview" {
		t.Errorf("source_id = %q, want preview", obs.SourceID)
	}
	if obs.ObservedAt.Unix() != 1588948614 {
		t.Errorf("observed_at epoch = %d, want 1588948614", obs.ObservedAt.Unix())
	}
}

// TestTempestSilenceWatchdog covers the no-data watchdog: a routed Tempest
// station that stops sending datagrams must be marked degraded after the
// silence grace, and a new datagram must restore it. The test backdates
// LastPollAt instead of waiting the 8-minute grace, so the only real wait is
// the 1.1s sleep past the pacing gate.
func TestTempestSilenceWatchdog(t *testing.T) {
	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.AddStation(config.Station{
		ID:         "station-tempest",
		Name:       "Tempest",
		Type:       config.StationTypeTempestUDP,
		Enabled:    true,
		ListenAddr: "127.0.0.1:0",
	})
	if err != nil {
		t.Fatal(err)
	}
	poster := &fakePoster{configured: true}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	mgr.SyncFromConfig()
	defer mgr.Stop()

	if mgr.tempestHub == nil || mgr.tempestHub.localAddr() == nil {
		t.Fatal("tempest hub not started")
	}
	addr := mgr.tempestHub.localAddr()
	conn, err := net.DialUDP("udp", nil, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	payload := []byte(`{"serial_number":"ST-00000512","type":"obs_st","hub_sn":"HB-00013030","obs":[[1588948614,0.18,0.22,0.27,144,6,1017.57,22.37,50.26,328,0.03,3,0.0,0,0,0,2.410,1]],"firmware_revision":129}`)

	waitFor := func(what string, ok func(StationStatus) bool) {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			for _, s := range mgr.StatusSnapshot() {
				if s.ID == st.ID && ok(s) {
					return
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}

	// 1. A valid report makes the station LANOK and stamps LastPollAt.
	if _, err := conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	waitFor("station LANOK after first report", func(s StationStatus) bool {
		return s.LANOK && !s.Degraded && !s.LastPollAt.IsZero()
	})

	// 2. Backdate LastPollAt past the grace; the next 200ms catchup tick
	// must degrade the silent station.
	mgr.setStatus(st.ID, func(s *StationStatus) {
		s.LastPollAt = time.Now().UTC().Add(-2 * tempestSilenceGrace)
	})
	waitFor("silent station degraded", func(s StationStatus) bool {
		return s.Degraded && !s.LANOK
	})

	// 3. A new report restores the station. Wait past the 1 Hz pacing gate
	// so the second report is not dropped as a duplicate.
	time.Sleep(1100 * time.Millisecond)
	if _, err := conn.Write(payload); err != nil {
		t.Fatal(err)
	}
	waitFor("station recovery after new report", func(s StationStatus) bool {
		return s.LANOK && !s.Degraded
	})
}
