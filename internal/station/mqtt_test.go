package station

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
	paho "github.com/eclipse/paho.mqtt.golang"
)

func TestBuildMQTTObservation(t *testing.T) {
	receivedAt := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	cfg := config.Station{ID: "station-mqtt", Type: config.StationTypeMQTT}

	tests := []struct {
		name    string
		topic   string
		payload []byte
		wantErr bool
	}{
		{name: "json object", topic: "weather/station", payload: []byte(`{"temp":72.5,"humidity":40}`)},
		{name: "empty object", topic: "w/s", payload: []byte(`{}`)},
		{name: "null rejected", topic: "w/s", payload: []byte(`null`), wantErr: true},
		{name: "array rejected", topic: "w/s", payload: []byte(`[1,2]`), wantErr: true},
		{name: "scalar rejected", topic: "w/s", payload: []byte(`72.5`), wantErr: true},
		{name: "non-json rejected", topic: "w/s", payload: []byte(`temp=72.5`), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			obs, err := buildMQTTObservation(cfg, tt.topic, tt.payload, receivedAt)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if obs.SourceID != cfg.ID {
				t.Errorf("source id = %q", obs.SourceID)
			}
			if obs.Provider != ProviderMQTT {
				t.Errorf("provider = %q", obs.Provider)
			}
			if !obs.ObservedAt.Equal(receivedAt) {
				t.Errorf("observed_at = %v, want %v", obs.ObservedAt, receivedAt)
			}
			if obs.ProviderMeta["topic"] != tt.topic {
				t.Errorf("topic = %v", obs.ProviderMeta["topic"])
			}
			if obs.ProviderMeta["raw"] == nil {
				t.Error("expected raw preserved")
			}
		})
	}
}

func TestMQTTClientOptions(t *testing.T) {
	cfg := config.Station{
		ID:        "station-mqtt",
		Type:      config.StationTypeMQTT,
		BrokerURL: "tcp://broker.local:1883",
		Topic:     "weather/station",
		Username:  "user",
		Password:  "secret",
	}
	opts := mqttClientOptions(cfg)
	if len(opts.Servers) != 1 {
		t.Fatalf("servers = %v", opts.Servers)
	}
	if got := opts.Servers[0].Scheme; got != "tcp" {
		t.Errorf("scheme = %q", got)
	}
	if got := opts.Servers[0].Host; got != "broker.local:1883" {
		t.Errorf("host = %q", got)
	}
	const clientIDPrefix = mqttClientIDPrefix + "station-mqtt-"
	if !strings.HasPrefix(opts.ClientID, clientIDPrefix) || len(opts.ClientID) <= len(clientIDPrefix) {
		t.Errorf("client id = %q, want prefix %q plus a random suffix", opts.ClientID, clientIDPrefix)
	}
	if opts.Username != "user" || opts.Password != "secret" {
		t.Errorf("creds = %q/%q", opts.Username, opts.Password)
	}
	if !opts.CleanSession {
		t.Error("expected clean session")
	}
	if !opts.AutoReconnect {
		t.Error("expected auto reconnect")
	}
	// The incoming packet cap is the payload limit plus the largest non-payload
	// PUBLISH overhead (2-byte topic length prefix + topic + 2-byte packet id).
	wantLimit := uint32(mqttMaxPayloadBytes) + uint32(len(cfg.Topic)) + 4
	if got := opts.MaxIncomingPacketSize; got != wantLimit {
		t.Errorf("max incoming packet size = %d, want %d", got, wantLimit)
	}

	opts = mqttClientOptions(config.Station{ID: "s2", BrokerURL: "tcp://b:1883", Topic: "t"})
	if opts.Username != "" || opts.Password != "" {
		t.Errorf("expected empty creds, got %q/%q", opts.Username, opts.Password)
	}
}

func TestBuildMQTTObservationPreservesNumberPrecision(t *testing.T) {
	cfg := config.Station{ID: "s", Type: config.StationTypeMQTT}
	obs, err := buildMQTTObservation(cfg, "t", []byte(`{"device_id":9007199254740993}`), time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(obs.ProviderMeta["raw"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "9007199254740993") {
		t.Fatalf("raw lost integer precision: %s", b)
	}
}

func TestBuildMQTTObservationRejectsOversizedPayload(t *testing.T) {
	cfg := config.Station{ID: "s", Type: config.StationTypeMQTT}
	big := make([]byte, mqttMaxPayloadBytes+1)
	for i := range big {
		big[i] = ' '
	}
	big[0] = '{'
	big[len(big)-1] = '}'
	if _, err := buildMQTTObservation(cfg, "t", big, time.Unix(0, 0)); err == nil {
		t.Fatal("expected oversized payload error")
	}
}

func TestSavedPasswordApplies(t *testing.T) {
	saved := config.Station{ID: "s", Type: config.StationTypeMQTT, BrokerURL: "tcp://broker.local", Username: "op"}

	// Same broker, port normalized on both sides.
	st := config.Station{ID: "s", Type: config.StationTypeMQTT, BrokerURL: "tcp://broker.local:1883", Username: "op"}
	if !savedPasswordApplies(st, saved) {
		t.Fatal("expected the same broker with a default port to match")
	}

	// A different broker must not receive the saved secret.
	st.BrokerURL = "tcp://other.local:1883"
	if savedPasswordApplies(st, saved) {
		t.Fatal("expected a different broker to not match")
	}

	// Same broker, different credential identity.
	st.BrokerURL = "tcp://broker.local:1883"
	st.Username = "other"
	if savedPasswordApplies(st, saved) {
		t.Fatal("expected a different username to not match")
	}
}

func TestMQTTSourceStatusKeepsPayloadDegradation(t *testing.T) {
	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.AddStation(config.Station{
		ID:        "st-mqtt",
		Name:      "MQTT",
		Type:      config.StationTypeMQTT,
		BrokerURL: "tcp://localhost:1883",
		Topic:     "weather/t",
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: &fakePoster{configured: true}})
	cb := mgr.mqttSourceStatus(st)

	status := func() StationStatus {
		for _, s := range mgr.StatusSnapshot() {
			if s.ID == st.ID {
				return s
			}
		}
		t.Fatal("station status missing")
		return StationStatus{}
	}

	// A payload error degrades the station; a reconnect must not clear it,
	// because the last data state is still a malformed publish.
	mgr.setStatus(st.ID, func(s *StationStatus) {
		s.ID = st.ID
		s.LANOK = true
		s.Degraded = true
		s.LastPollError = "payload: not a JSON object"
	})
	cb(true, "")
	s := status()
	if !s.Degraded {
		t.Fatal("reconnect cleared a payload degradation")
	}
	if s.LastPollError != "payload: not a JSON object" {
		t.Fatalf("reconnect cleared the payload error: %q", s.LastPollError)
	}

	// A connectivity degradation clears on reconnect.
	mgr.setStatus(st.ID, func(s *StationStatus) {
		s.ID = st.ID
		s.Degraded = true
		s.LastPollError = "mqtt: broker connection lost"
	})
	cb(true, "")
	s = status()
	if s.Degraded || s.LastPollError != "" {
		t.Fatalf("reconnect left a connectivity degradation: degraded=%v err=%q", s.Degraded, s.LastPollError)
	}
}

// TestMQTTStartAfterStopIsNoop pins the removal race: once a source is stopped
// (a config change removed the station), a Start that was already in flight
// must not leave a live subscription retrying in the background.
func TestMQTTStartAfterStopIsNoop(t *testing.T) {
	t.Run("stopped before Start returns nil with no client", func(t *testing.T) {
		cfg := config.Station{ID: "st-mqtt", Type: config.StationTypeMQTT, BrokerURL: "tcp://localhost:1883", Topic: "weather/t"}
		s := newMQTTSource(context.Background(), cfg, nil, nil)
		s.Stop()

		if err := s.Start(); err != nil {
			t.Fatalf("Start after Stop = %v, want nil", err)
		}
		s.mu.Lock()
		c := s.client
		s.mu.Unlock()
		if c != nil {
			t.Fatal("Start after Stop assigned a client")
		}
	})

	t.Run("Stop during connect retry is bounded and Start yields nil", func(t *testing.T) {
		// A refused port fails the dial instantly, so the retry loop is
		// sleeping, not mid-dial. A blackholed address would hang the dial.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		l.Close()

		cfg := config.Station{ID: "st-mqtt", Type: config.StationTypeMQTT, BrokerURL: "tcp://" + addr, Topic: "weather/t"}
		s := newMQTTSource(context.Background(), cfg, nil, nil)

		startErr := make(chan error, 1)
		go func() {
			startErr <- s.Start()
		}()

		// Let the first dial fail so the retry loop is mid-sleep when Stop lands.
		time.Sleep(200 * time.Millisecond)

		// Above the 5s ConnectRetryInterval bound: Stop must not sit out the
		// retry, and Start must yield once the retry bails.
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		stopDone := make(chan struct{})
		go func() {
			s.Stop()
			close(stopDone)
		}()
		select {
		case <-stopDone:
		case <-ctx.Done():
			t.Fatal("Stop did not return within the deadline")
		}

		select {
		case err := <-startErr:
			if err != nil {
				t.Fatalf("Start after Stop = %v, want nil", err)
			}
		case <-ctx.Done():
			t.Fatal("Start did not return after Stop")
		}

		// No live connection may survive: the connect never succeeded, and the
		// retry bailed once it saw the source was stopped.
		s.mu.Lock()
		c := s.client
		s.mu.Unlock()
		if c == nil {
			t.Fatal("expected a client to have been assigned before Stop")
		}
		deadline := time.Now().Add(time.Second)
		for c.IsConnectionOpen() && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if c.IsConnectionOpen() {
			t.Error("connection is still open after Stop")
		}
	})
}

// TestMQTTOfflineDeliveryKeepsConnectivityError pins the delivery-side half of
// the LANOK ownership rule: a queued message that runs after the broker dropped
// must not flip a disconnected source back online, and a data error while
// offline must not overwrite the real (connectivity) reason.
func TestMQTTOfflineDeliveryKeepsConnectivityError(t *testing.T) {
	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.AddStation(config.Station{
		ID:        "st-mqtt",
		Name:      "MQTT",
		Type:      config.StationTypeMQTT,
		BrokerURL: "tcp://localhost:1883",
		Topic:     "weather/t",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Unconfigured poster keeps the test on the status path only: no POST.
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: &fakePoster{}})

	// The deliver handler is bound to its source (issue #227) and drops a
	// message once the station no longer maps to it. Register a source so the
	// identity check passes and the payload path below is genuinely exercised
	// rather than short-circuited by the replacement drop.
	mgr.mu.Lock()
	src := newMQTTSource(mgr.runCtx, st, nil, nil)
	mgr.mqttSources[st.ID] = src
	mgr.mu.Unlock()
	defer src.Stop()

	status := func() StationStatus {
		for _, s := range mgr.StatusSnapshot() {
			if s.ID == st.ID {
				return s
			}
		}
		t.Fatal("station status missing")
		return StationStatus{}
	}

	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	obs, err := buildMQTTObservation(st, "weather/t", []byte(`{"temp":72.5,"humidity":40}`), now)
	if err != nil {
		t.Fatal(err)
	}

	// A queued delivery that runs after the broker dropped must not flip the
	// source online or clear the connectivity error; it still records that data
	// arrived.
	mgr.setStatus(st.ID, func(s *StationStatus) {
		s.ID = st.ID
		s.LANOK = false
		s.Degraded = true
		s.LastPollError = "mqtt: broker connection lost"
	})
	mgr.deliverMQTTObservation(context.Background(), st, obs, now)
	s := status()
	if s.LANOK {
		t.Fatal("offline delivery flipped the source online")
	}
	if s.LastPollError != "mqtt: broker connection lost" {
		t.Fatalf("offline delivery cleared the connectivity error: %q", s.LastPollError)
	}
	if !s.Degraded {
		t.Fatal("offline delivery cleared the degradation")
	}
	if !s.LastPollAt.Equal(now) {
		t.Errorf("LastPollAt = %v, want %v", s.LastPollAt, now)
	}
	if !s.LastObservedAt.Equal(now) {
		t.Errorf("LastObservedAt = %v, want %v", s.LastObservedAt, now)
	}

	// A malformed payload while offline records no status at all: the source is
	// already degraded for the real reason, so a data error must not overwrite
	// it.
	sentinel := now.Add(-time.Hour)
	mgr.setStatus(st.ID, func(s *StationStatus) {
		s.ID = st.ID
		s.LANOK = false
		s.Degraded = true
		s.LastPollError = "mqtt: broker connection lost"
		s.LastPollAt = sentinel
	})
	mgr.mqttHandler(st, src)(context.Background(), "weather/t", []byte("not-json"), now)
	s = status()
	if s.LANOK {
		t.Fatal("offline malformed payload flipped the source online")
	}
	if !s.Degraded {
		t.Fatal("offline malformed payload cleared the degradation")
	}
	if s.LastPollError != "mqtt: broker connection lost" {
		t.Fatalf("offline malformed payload overwrote the connectivity error: %q", s.LastPollError)
	}
	if !s.LastPollAt.Equal(sentinel) {
		t.Errorf("offline malformed payload wrote LastPollAt = %v, want unchanged %v", s.LastPollAt, sentinel)
	}
}

// TestMQTTSupersededSourceStatusIsBound pins the instance-binding fix: when a
// config change replaces a station's MQTT source, a stale watchdog or
// connection-lost callback from the removed source must not degrade the
// replacement. syncMQTTSources starts the replacement before stopping the old
// one, so a delayed event from the old source can land while the replacement
// is live, and deliverMQTTObservation never reasserts LANOK, so the
// degradation would otherwise stick.
func TestMQTTSupersededSourceStatusIsBound(t *testing.T) {
	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.AddStation(config.Station{
		ID:        "st-mqtt",
		Name:      "MQTT",
		Type:      config.StationTypeMQTT,
		Enabled:   true,
		BrokerURL: "tcp://localhost:1883",
		Topic:     "weather/t",
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: &fakePoster{configured: true}})
	defer mgr.Stop()

	mgr.SyncFromConfig()
	first := mgr.mqttSources[st.ID]
	if first == nil {
		t.Fatal("no MQTT source registered after sync")
	}

	// Change the topic so the next sync replaces the source.
	if err := svc.UpdateStation(st.ID, func(s *config.Station) error {
		s.Topic = "weather/t2"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mgr.SyncFromConfig()
	replacement := mgr.mqttSources[st.ID]
	if replacement == nil {
		t.Fatal("no replacement MQTT source after supersede")
	}
	if replacement == first {
		t.Fatal("topic change did not replace the source")
	}

	status := func() StationStatus {
		for _, s := range mgr.StatusSnapshot() {
			if s.ID == st.ID {
				return s
			}
		}
		t.Fatal("station status missing")
		return StationStatus{}
	}

	// Baseline: the replacement is healthy.
	mgr.setStatus(st.ID, func(s *StationStatus) {
		s.ID = st.ID
		s.LANOK = true
		s.Degraded = false
		s.LastPollError = ""
	})

	// A stale connection-lost event from the removed source is a no-op: it is
	// no longer the registered source for this station.
	first.status(false, "broker connection lost")
	s := status()
	if !s.LANOK {
		t.Fatal("stale callback from the removed source flipped the replacement offline")
	}
	if s.Degraded {
		t.Fatal("stale callback from the removed source degraded the replacement")
	}
	if s.LastPollError != "" {
		t.Fatalf("stale callback from the removed source set an error: %q", s.LastPollError)
	}

	// The replacement's own callback still applies, so the binding is
	// per-instance, not broken by the supersede.
	replacement.status(false, "broker connection lost")
	s = status()
	if s.LANOK {
		t.Fatal("replacement's own callback did not mark it offline")
	}
	if !s.Degraded {
		t.Fatal("replacement's own callback did not degrade it")
	}
	if s.LastPollError != "mqtt: broker connection lost" {
		t.Fatalf("replacement's own callback set the wrong error: %q", s.LastPollError)
	}
}

// TestBoundMQTTSourceStatusIsAtomic pins the liveness check and the status
// mutation sharing one critical section in boundMQTTSourceStatus. A stale
// callback (bound to a superseded source) must never clobber the replacement's
// status. The two-lock pattern (check, unlock, then mutate) has a window where
// a stale call that passed the check is preempted while the source is
// superseded and then lands on the replacement. The fix makes the check and the
// mutation one critical section.
//
// The window is a scheduling race, so the test hammers it: each cycle
// registers a source, fires its bound callback from goroutines, supersedes it,
// and asserts the replacement's status is still the healthy one the main loop
// set, not a stale callback's degradation.
func TestBoundMQTTSourceStatusIsAtomic(t *testing.T) {
	svc, err := config.NewService(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st, err := svc.AddStation(config.Station{
		ID:        "st-mqtt",
		Name:      "MQTT",
		Type:      config.StationTypeMQTT,
		Enabled:   true,
		BrokerURL: "tcp://localhost:1883",
		Topic:     "weather/t",
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(ManagerConfig{ConfigService: svc, Poster: &fakePoster{configured: true}})
	defer mgr.Stop()
	mgr.SyncFromConfig()
	if mgr.mqttSources[st.ID] == nil {
		t.Fatal("no MQTT source registered after sync")
	}
	// The test drives the station's source slot with synthetic sources, so
	// release the real one SyncFromConfig started to avoid a leaked connection.
	mgr.mqttSources[st.ID].Stop()

	statusOf := func() StationStatus {
		for _, s := range mgr.StatusSnapshot() {
			if s.ID == st.ID {
				return s
			}
		}
		t.Fatal("station status missing")
		return StationStatus{}
	}

	const cycles = 100
	for i := 0; i < cycles; i++ {
		// Build the synthetic source through newMQTTSource so its done and
		// workerDone channels exist; a zero value would panic in Stop.
		src := newMQTTSource(context.Background(), st, nil, nil)
		mgr.mu.Lock()
		mgr.mqttSources[st.ID] = src
		s := mgr.status[st.ID]
		s.LANOK = true
		s.Degraded = false
		s.LastPollError = ""
		mgr.status[st.ID] = s
		mgr.mu.Unlock()

		// Fire src's bound callback from two goroutines until stopped.
		cb := mgr.boundMQTTSourceStatus(st, src)
		ready := make(chan struct{}, 2)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for g := 0; g < 2; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ready <- struct{}{}
				for {
					select {
					case <-stop:
						return
					default:
						cb(false, "stale broker connection lost")
					}
				}
			}()
		}
		<-ready
		<-ready

		// Supersede while the stale callbacks are in flight, then restore a
		// healthy status for the replacement.
		replacement := newMQTTSource(context.Background(), st, nil, nil)
		mgr.mu.Lock()
		mgr.mqttSources[st.ID] = replacement
		s = mgr.status[st.ID]
		s.LANOK = true
		s.Degraded = false
		s.LastPollError = ""
		mgr.status[st.ID] = s
		mgr.mu.Unlock()

		close(stop)
		wg.Wait()
		// Both fakes are idle now; stop them so their deliverLoop goroutines
		// exit instead of leaking one per cycle.
		src.Stop()
		replacement.Stop()

		// The replacement's status must be the healthy one the main loop set.
		// A stale callback that clobbered it (the two-lock window) leaves it
		// degraded.
		got := statusOf()
		if !got.LANOK {
			t.Fatalf("cycle %d: stale callback clobbered the replacement's LANOK", i)
		}
		if got.Degraded {
			t.Fatalf("cycle %d: stale callback degraded the replacement", i)
		}
		if got.LastPollError != "" {
			t.Fatalf("cycle %d: stale callback set an error on the replacement: %q", i, got.LastPollError)
		}
	}
}

// fakeMQTTClient is a paho.Client stub for the connection-lost handler. Only
// IsConnectionOpen is exercised; the rest are inert.
type fakeMQTTClient struct {
	open bool
}

func (f *fakeMQTTClient) IsConnected() bool      { return f.open }
func (f *fakeMQTTClient) IsConnectionOpen() bool { return f.open }
func (f *fakeMQTTClient) Connect() paho.Token    { return nil }
func (f *fakeMQTTClient) Disconnect(quiesce uint) {
}
func (f *fakeMQTTClient) Publish(topic string, qos byte, retained bool, payload interface{}) paho.Token {
	return nil
}
func (f *fakeMQTTClient) Subscribe(topic string, qos byte, callback paho.MessageHandler) paho.Token {
	return nil
}
func (f *fakeMQTTClient) SubscribeMultiple(filters map[string]byte, callback paho.MessageHandler) paho.Token {
	return nil
}
func (f *fakeMQTTClient) Unsubscribe(topics ...string) paho.Token { return nil }
func (f *fakeMQTTClient) AddRoute(topic string, callback paho.MessageHandler) {
}
func (f *fakeMQTTClient) DeleteRoute(topic string) {}
func (f *fakeMQTTClient) OptionsReader() paho.ClientOptionsReader {
	return paho.ClientOptionsReader{}
}

// TestMQTTConnectionLostIgnoresStaleReconnect pins the IsConnectionOpen guard:
// paho fires OnConnectionLost in a goroutine, so a loss that lands after an
// auto-reconnect has already re-established the connection must not mark a
// healthy source degraded. A real loss (client no longer open) still reports.
func TestMQTTConnectionLostIgnoresStaleReconnect(t *testing.T) {
	type report struct {
		lanOK bool
		msg   string
	}
	var reports []report
	status := func(lanOK bool, msg string) {
		reports = append(reports, report{lanOK: lanOK, msg: msg})
	}
	cfg := config.Station{ID: "st-mqtt", Type: config.StationTypeMQTT, BrokerURL: "tcp://localhost:1883", Topic: "weather/t"}
	s := newMQTTSource(context.Background(), cfg, nil, status)
	defer s.Stop()

	// Stale loss after a successful reconnect: the client is open again, so
	// the handler must not report.
	s.connectionLost(&fakeMQTTClient{open: true}, errors.New("read tcp: connection reset by peer"))
	if len(reports) != 0 {
		t.Fatalf("stale connection loss reported %d times, want 0", len(reports))
	}

	// A real loss: the client is no longer open, so the handler reports.
	s.connectionLost(&fakeMQTTClient{open: false}, errors.New("read tcp: connection reset by peer"))
	if len(reports) != 1 {
		t.Fatalf("real connection loss reported %d times, want 1", len(reports))
	}
	if reports[0].lanOK {
		t.Fatal("real connection loss reported lanOK=true")
	}
	if reports[0].msg != "broker connection lost" {
		t.Fatalf("real connection loss reported msg %q, want %q", reports[0].msg, "broker connection lost")
	}
}
