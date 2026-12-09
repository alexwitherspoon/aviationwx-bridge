package station

import (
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
