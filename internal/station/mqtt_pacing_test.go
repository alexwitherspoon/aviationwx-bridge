package station

// Issue #227: pace MQTT posts at dispatch time like Gill. The MQTT gate
// thinned each station on the monotonic receive time and recorded the emit
// budget before dispatch, while deliverMQTTObservation reaches postObservation
// and its postMu, held for the whole of another station's flush. Two MQTT
// messages received 1 s apart could therefore dispatch back to back behind a
// long flush and land closer than the core's GlobalMinPollInterval. The fix
// mirrors the Gill shape: a source-identity check at entry, a dispatch-time
// gate, and the budget recorded after the post attempt with an identity
// re-check so a source replaced mid-POST does not consume the replacement's
// budget.

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/bridgeapi"
	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

// waitMQTTSource returns the registered MQTT source for a station, waiting
// for sync to register it.
func waitMQTTSource(t *testing.T, mgr *Manager, id string) *MQTTSource {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mgr.mu.Lock()
		src := mgr.mqttSources[id]
		mgr.mu.Unlock()
		if src != nil {
			return src
		}
		if time.Now().After(deadline) {
			t.Fatalf("source %s never registered", id)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func newMQTTTestManager(t *testing.T, brokerURL, topic string, poster WeatherPoster) (*Manager, *config.Service) {
	t.Helper()
	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddStation(config.Station{
		ID:        "station-mqtt",
		Name:      "MQTT",
		Type:      config.StationTypeMQTT,
		Enabled:   true,
		BrokerURL: brokerURL,
		Topic:     topic,
	}); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: poster})
	mgr.SyncFromConfig()
	return mgr, svc
}

// TestMQTTSourcePacesAtDispatchTime: two messages 1 s apart, with the first
// one's dispatch delayed past the second's receive by another station's postMu
// hold. A receive-time gate passes both and they land back to back; the
// dispatch-time gate thins the second because the first's post only just
// landed. Mirrors TestGillSourcePacesAtDispatchTime.
func TestMQTTSourcePacesAtDispatchTime(t *testing.T) {
	brokerURL := startTestMQTTBroker(t)
	poster := &fakePoster{configured: true}
	mgr, _ := newMQTTTestManager(t, brokerURL, "weather/station", poster)
	defer mgr.Stop()

	src := waitMQTTSource(t, mgr, "station-mqtt")

	// Another station's flush holds postMu for longer than the message
	// spacing: message one's dispatch is delayed past message two's receive.
	held := make(chan struct{})
	go func() {
		mgr.postMu.Lock()
		close(held)
		time.Sleep(1200 * time.Millisecond)
		mgr.postMu.Unlock()
	}()
	<-held

	payload := []byte(`{"temp":72.5,"humidity":40}`)
	t0 := time.Now()
	src.handle(context.Background(), "weather/station", payload, t0)

	// Message two arrived 1 s after message one: a receive-time gate passes
	// it, but message one's post only just landed.
	src.handle(context.Background(), "weather/station", payload, t0.Add(time.Second))

	poster.mu.Lock()
	n := len(poster.posts)
	poster.mu.Unlock()
	if n != 1 {
		t.Fatalf("2 messages 1 s apart with a delayed first dispatch: %d posts, want 1 (the second would land <1 s after the first)", n)
	}

	// A full interval after the post landed, the gate opens again.
	time.Sleep(1050 * time.Millisecond)
	src.handle(context.Background(), "weather/station", payload, time.Now())

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		poster.mu.Lock()
		n = len(poster.posts)
		poster.mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	poster.mu.Lock()
	n = len(poster.posts)
	poster.mu.Unlock()
	if n != 2 {
		t.Fatalf("posts = %d, want 2 after the gate reopens", n)
	}
}

// mqttSlowPoster is a fakePoster whose POST takes a visible, in-test
// controlled amount of time, so a replacement can be forced to land inside
// the POST's flight window.
type mqttSlowPoster struct {
	fakePoster
	inFlight atomic.Bool
	delay    time.Duration
}

func (p *mqttSlowPoster) PostWeather(ctx context.Context, req bridgeapi.WeatherRequest) error {
	p.inFlight.Store(true)
	time.Sleep(p.delay)
	p.inFlight.Store(false)
	return p.fakePoster.PostWeather(ctx, req)
}

// TestMQTTSourceReplacedMidPostDoesNotConsumeReplacementBudget pins that a
// source whose POST is still in flight when a config change replaces it does
// not record the emit budget: the record would land after the sync's budget
// delete and throttle the replacement's first frame for a POST that was
// aborted on its way to the core. Mirrors
// TestGillSourceReplacedMidPostDoesNotConsumeReplacementBudget.
func TestMQTTSourceReplacedMidPostDoesNotConsumeReplacementBudget(t *testing.T) {
	brokerURL := startTestMQTTBroker(t)
	poster := &mqttSlowPoster{delay: 400 * time.Millisecond}
	poster.configured = true
	mgr, svc := newMQTTTestManager(t, brokerURL, "weather/station", poster)
	defer mgr.Stop()

	src := waitMQTTSource(t, mgr, "station-mqtt")

	// Drive one message through the real delivery worker so the source's
	// Stop waits for its in-flight POST, the same way a queued frame does.
	src.enqueue(mqttMessage{
		topic:      "weather/station",
		payload:    []byte(`{"temp":72.5,"humidity":40}`),
		receivedAt: time.Now(),
	})

	// Wait for the POST to be in flight at the slow poster.
	deadline := time.Now().Add(5 * time.Second)
	for !poster.inFlight.Load() {
		if time.Now().After(deadline) {
			t.Fatal("POST never started")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Replace the source: change the topic so sameMQTTConfig differs.
	if err := svc.UpdateStation("station-mqtt", func(st *config.Station) error {
		st.Topic = "weather/station2"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mgr.SyncFromConfig()
	// Sync stops the old source, which waits for its in-flight handle, so its
	// record (if any) has already landed by now.

	mgr.mu.Lock()
	srcB := mgr.mqttSources["station-mqtt"]
	last, hasLast := mgr.mqttLastEmit["station-mqtt"]
	mgr.mu.Unlock()
	if hasLast {
		t.Fatalf("replaced source recorded the emit budget at %v; the replacement's first frame would be throttled for an aborted POST", last)
	}
	if srcB == nil {
		t.Fatal("replacement source was not registered")
	}

	// The replacement's first frame posts without a stale budget in the way.
	srcB.handle(context.Background(), "weather/station2", []byte(`{"temp":72.5,"humidity":40}`), time.Now())

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		poster.mu.Lock()
		n := len(poster.posts)
		poster.mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	poster.mu.Lock()
	n := len(poster.posts)
	poster.mu.Unlock()
	if n != 2 {
		t.Fatalf("posts = %d, want 2 (the in-flight one plus the replacement's first frame)", n)
	}
}
