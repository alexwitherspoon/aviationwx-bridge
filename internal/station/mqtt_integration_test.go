package station

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/bridgeapi"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	paho "github.com/eclipse/paho.mqtt.golang"
	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/hooks/auth"
	"github.com/mochi-mqtt/server/v2/listeners"
)

// startTestMQTTBroker runs an in-memory MQTT broker and returns its broker URL.
func startTestMQTTBroker(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	lis.Close()

	server := mqtt.New(nil)
	if err := server.AddHook(new(auth.Hook), &auth.Options{
		Ledger: &auth.Ledger{Auth: auth.AuthRules{{Remote: "*", Allow: true}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := server.AddListener(listeners.NewTCP(listeners.Config{ID: "t1", Address: addr})); err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve() }()
	t.Cleanup(func() { _ = server.Close() })
	return "tcp://" + addr
}

// connectPublisher returns a connected paho publisher for the test broker.
func connectPublisher(t *testing.T, brokerURL string) paho.Client {
	t.Helper()
	opts := paho.NewClientOptions().AddBroker(brokerURL).SetClientID("test-publisher")
	pub := paho.NewClient(opts)
	tok := pub.Connect()
	tok.Wait()
	if err := tok.Error(); err != nil {
		t.Fatalf("publisher connect: %v", err)
	}
	t.Cleanup(func() { pub.Disconnect(100) })
	return pub
}

func TestMQTTSubscriberPostsObservation(t *testing.T) {
	brokerURL := startTestMQTTBroker(t)

	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.AddStation(config.Station{
		ID:        "station-mqtt",
		Name:      "MQTT",
		Type:      config.StationTypeMQTT,
		Enabled:   true,
		BrokerURL: brokerURL,
		Topic:     "weather/station",
	})
	if err != nil {
		t.Fatal(err)
	}

	poster := &fakePoster{configured: true}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	mgr.SyncFromConfig()
	defer mgr.Stop()

	pub := connectPublisher(t, brokerURL)

	// The subscriber connects asynchronously, so retry the publish until a
	// POST lands (an early publish before SUBACK is dropped, which is fine).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pub.Publish("weather/station", 0, false, `{"temp":72.5,"humidity":40}`)
		time.Sleep(100 * time.Millisecond)
		poster.mu.Lock()
		n := len(poster.posts)
		poster.mu.Unlock()
		if n > 0 {
			break
		}
	}

	poster.mu.Lock()
	defer poster.mu.Unlock()
	if len(poster.posts) == 0 {
		t.Fatal("expected weather POST from MQTT publish")
	}
	got := poster.posts[0]
	if got.SourceID != st.ID {
		t.Errorf("source_id = %s", got.SourceID)
	}
	if got.Provider != ProviderMQTT {
		t.Errorf("provider = %s", got.Provider)
	}
	if got.ObservedAt.IsZero() {
		t.Error("expected observed_at from arrival time")
	}
	if got.ProviderMeta == nil || got.ProviderMeta["raw"] == nil {
		t.Error("expected provider_meta.raw on wire")
	}
}

func TestMQTTSubscriberRejectsNonJSON(t *testing.T) {
	brokerURL := startTestMQTTBroker(t)

	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.AddStation(config.Station{
		ID:        "station-mqtt",
		Name:      "MQTT",
		Type:      config.StationTypeMQTT,
		Enabled:   true,
		BrokerURL: brokerURL,
		Topic:     "weather/station",
	})
	if err != nil {
		t.Fatal(err)
	}

	poster := &fakePoster{configured: true}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	mgr.SyncFromConfig()
	defer mgr.Stop()

	pub := connectPublisher(t, brokerURL)

	deadline := time.Now().Add(5 * time.Second)
	degraded := false
	for time.Now().Before(deadline) {
		pub.Publish("weather/station", 0, false, "not-json")
		time.Sleep(100 * time.Millisecond)
		for _, s := range mgr.StatusSnapshot() {
			if s.ID == st.ID && s.Degraded {
				degraded = true
			}
		}
		if degraded {
			break
		}
	}
	if !degraded {
		t.Fatal("expected station to degrade on non-JSON payload")
	}
	poster.mu.Lock()
	defer poster.mu.Unlock()
	if len(poster.posts) != 0 {
		t.Fatalf("expected no POST for non-JSON payload, got %d", len(poster.posts))
	}
}

func TestMQTTSubscribeCapture(t *testing.T) {
	brokerURL := startTestMQTTBroker(t)

	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Saved station carries a broker password; the console Test omits it and
	// the manager resolves it from the saved config.
	if _, err := svc.AddStation(config.Station{
		ID:        "station-mqtt",
		Name:      "MQTT",
		Type:      config.StationTypeMQTT,
		Enabled:   true,
		BrokerURL: brokerURL,
		Topic:     "weather/station",
		Password:  "secret",
	}); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: &fakePoster{configured: true}})
	defer mgr.Stop()

	type result struct {
		obs *Observation
		err error
	}
	ch := make(chan result, 1)
	go func() {
		obs, err := mgr.TestMQTTSubscribe(context.Background(), config.Station{
			ID:        "station-mqtt",
			Name:      "MQTT",
			Type:      config.StationTypeMQTT,
			BrokerURL: brokerURL,
			Topic:     "weather/station",
		})
		ch <- result{obs, err}
	}()

	pub := connectPublisher(t, brokerURL)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pub.Publish("weather/station", 0, false, `{"temp":72.5}`)
		select {
		case r := <-ch:
			if r.err != nil {
				t.Fatalf("TestMQTTSubscribe: %v", r.err)
			}
			if r.obs == nil || r.obs.Provider != ProviderMQTT {
				t.Fatalf("obs = %+v", r.obs)
			}
			if r.obs.ObservedAt.IsZero() {
				t.Error("expected arrival-time observed_at")
			}
			return
		default:
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("TestMQTTSubscribe timed out without capturing a message")
}

// stagedPoster blocks each POST until the test releases it, then fails with a
// transient error. It pins a delivery worker mid-POST (holding postMu) so a
// station removal can be raced against the worker's requeue path.
type stagedPoster struct {
	mu         sync.Mutex
	configured bool
	release    chan struct{}
	entered    int
}

func (p *stagedPoster) APIConfigured() bool { return p.configured }

func (p *stagedPoster) PostWeather(ctx context.Context, req bridgeapi.WeatherRequest) error {
	p.mu.Lock()
	p.entered++
	p.mu.Unlock()
	select {
	case <-p.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return errors.New("staged post failed")
}

// TestMQTTSourceRemovalPrunesQueuedObservation pins the SyncFromConfig
// ordering: removed MQTT sources must be stopped (which drains the delivery
// worker) before the postMu prune, so a worker cannot requeue a failed
// observation for a deleted station after the ring has been pruned.
func TestMQTTSourceRemovalPrunesQueuedObservation(t *testing.T) {
	brokerURL := startTestMQTTBroker(t)

	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.AddStation(config.Station{
		ID:        "station-mqtt",
		Name:      "MQTT",
		Type:      config.StationTypeMQTT,
		Enabled:   true,
		BrokerURL: brokerURL,
		Topic:     "weather/station",
	})
	if err != nil {
		t.Fatal(err)
	}

	poster := &stagedPoster{configured: true, release: make(chan struct{}, 2)}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	mgr.SyncFromConfig()
	defer mgr.Stop()

	pub := connectPublisher(t, brokerURL)

	entered := func() int {
		poster.mu.Lock()
		defer poster.mu.Unlock()
		return poster.entered
	}
	release := func() {
		select {
		case poster.release <- struct{}{}:
		default:
		}
	}
	ringCount := func(id string) int {
		mgr.ring.mu.Lock()
		defer mgr.ring.mu.Unlock()
		n := 0
		for _, req := range mgr.ring.items {
			if req.SourceID == id {
				n++
			}
		}
		return n
	}

	// Publish A and wait until the delivery worker is mid-POST (holding
	// postMu).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && entered() < 1 {
		pub.Publish("weather/station", 0, false, `{"temp":72.5,"humidity":40}`)
		time.Sleep(100 * time.Millisecond)
	}
	if entered() < 1 {
		t.Fatal("expected the worker to enter the POST for A")
	}

	// Publish B so it sits in the source queue behind the in-flight A.
	mgr.mu.Lock()
	src, ok := mgr.mqttSources[st.ID]
	mgr.mu.Unlock()
	if !ok {
		t.Fatal("mqtt source not running")
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pub.Publish("weather/station", 0, false, `{"temp":72.5,"humidity":40}`)
		src.mu.Lock()
		queued := len(src.msgCh)
		src.mu.Unlock()
		if queued >= 1 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	src.mu.Lock()
	queued := len(src.msgCh)
	src.mu.Unlock()
	if queued < 1 {
		t.Fatal("expected B queued behind the in-flight POST")
	}

	// Remove the station and reconcile in a goroutine. With the fix, the
	// source Stop (which drains the worker) runs before the postMu prune, so
	// SyncFromConfig blocks until the mid-POST worker is done.
	syncDone := make(chan struct{})
	go func() {
		if err := svc.DeleteStation(st.ID); err != nil {
			t.Errorf("DeleteStation: %v", err)
		}
		mgr.SyncFromConfig()
		close(syncDone)
	}()

	// Let the sync goroutine reach the source Stop, then release A and B so a
	// regression (prune before Stop) lets the worker requeue after the prune.
	time.Sleep(300 * time.Millisecond)
	release()
	time.Sleep(300 * time.Millisecond)
	release()

	select {
	case <-syncDone:
	case <-time.After(10 * time.Second):
		t.Fatal("SyncFromConfig did not return after the station removal")
	}

	mgr.mu.Lock()
	_, hasSource := mgr.mqttSources[st.ID]
	_, hasLastEmit := mgr.mqttLastEmit[st.ID]
	mgr.mu.Unlock()
	if hasSource || hasLastEmit {
		t.Fatalf("removed station still tracked: source=%v lastEmit=%v", hasSource, hasLastEmit)
	}
	if n := ringCount(st.ID); n != 0 {
		t.Fatalf("ring still holds %d queued observation(s) for the deleted station", n)
	}
	if n := entered(); n != 1 {
		t.Fatalf("expected exactly one POST (A, aborted), got %d", n)
	}
}

// TestMQTTStopBoundedWhilePostInFlight pins the per-source postCtx: Stop must
// cancel the in-flight weather POST instead of waiting out the 15s POST
// timeout, and the aborted POST must neither post nor requeue.
func TestMQTTStopBoundedWhilePostInFlight(t *testing.T) {
	brokerURL := startTestMQTTBroker(t)

	dir := t.TempDir()
	svc, err := config.NewService(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.AddStation(config.Station{
		ID:        "station-mqtt",
		Name:      "MQTT",
		Type:      config.StationTypeMQTT,
		Enabled:   true,
		BrokerURL: brokerURL,
		Topic:     "weather/station",
	})
	if err != nil {
		t.Fatal(err)
	}

	poster := &blockingPoster{configured: true, release: make(chan struct{})}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	mgr.SyncFromConfig()
	defer mgr.Stop()

	pub := connectPublisher(t, brokerURL)

	// Publish until the POST is in flight (blockingPoster.entered >= 1).
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pub.Publish("weather/station", 0, false, `{"temp":72.5,"humidity":40}`)
		time.Sleep(100 * time.Millisecond)
		poster.mu.Lock()
		n := poster.entered
		poster.mu.Unlock()
		if n >= 1 {
			break
		}
	}
	poster.mu.Lock()
	if poster.entered < 1 {
		t.Fatal("expected the POST to be in flight")
	}
	poster.mu.Unlock()

	// Stop must return well under the 15s POST timeout: it cancels the
	// source's postCtx, which aborts the in-flight POST.
	stopStart := time.Now()
	mgr.Stop()
	if elapsed := time.Since(stopStart); elapsed > 5*time.Second {
		t.Fatalf("Stop took %v, want well under the 15s POST timeout", elapsed)
	}

	// The aborted POST must not have posted or requeued.
	poster.mu.Lock()
	posted := len(poster.posts)
	poster.mu.Unlock()
	if posted != 0 {
		t.Fatalf("expected no POST after abort, got %d", posted)
	}
	mgr.ring.mu.Lock()
	queued := 0
	for _, req := range mgr.ring.items {
		if req.SourceID == st.ID {
			queued++
		}
	}
	mgr.ring.mu.Unlock()
	if queued != 0 {
		t.Fatalf("expected no requeued observation, got %d", queued)
	}
}
