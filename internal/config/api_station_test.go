package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestValidateAPISettings(t *testing.T) {
	if err := ValidateAPISettings(nil); err != nil {
		t.Fatalf("nil: %v", err)
	}
	if err := ValidateAPISettings(&APISettings{Enabled: false}); err != nil {
		t.Fatalf("disabled: %v", err)
	}
	if err := ValidateAPISettings(&APISettings{Enabled: true}); err == nil {
		t.Fatal("expected error for missing key")
	}
	if err := ValidateAPISettings(&APISettings{Enabled: true, Key: "not-a-real-key"}); err == nil {
		t.Fatal("expected error for bad prefix")
	}
	if err := ValidateAPISettings(&APISettings{Enabled: true, Key: "awxb_short"}); err == nil {
		t.Fatal("expected error for short key")
	}
	if err := ValidateAPISettings(&APISettings{Enabled: true, Key: "awxb_" + strings.Repeat("a", 49)}); err == nil {
		t.Fatal("expected error for long secret")
	}
	okKey := "awxb_" + strings.Repeat("a", 48)
	ok := &APISettings{Enabled: true, Key: okKey}
	if err := ValidateAPISettings(ok); err != nil {
		t.Fatalf("valid: %v", err)
	}
	if !ValidAPIKeyShape(okKey) {
		t.Fatal("ValidAPIKeyShape")
	}
	if err := ValidateAPISettings(&APISettings{
		Enabled: true,
		Key:     okKey,
		BaseURL: "http://localhost",
	}); err == nil {
		t.Fatal("expected https requirement")
	}
	if EffectiveAPIBaseURL(nil) != DefaultAPIBaseURL {
		t.Fatalf("default base URL")
	}
	if !APIConfigured(ok) {
		t.Fatal("expected configured")
	}
}

func TestStationCRUD(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	txid := 1
	st, err := svc.AddStation(Station{
		Name:    "Davis WLL",
		Type:    StationTypeDavisWeatherLinkLive,
		Enabled: true,
		Host:    "192.168.1.50",
		Txid:    &txid,
	})
	if err != nil {
		t.Fatalf("AddStation: %v", err)
	}
	if st.ID == "" || st.PollIntervalSeconds != DefaultDavisPollIntervalSeconds {
		t.Fatalf("defaults not applied: %+v", st)
	}

	list := svc.ListStations()
	if len(list) != 1 {
		t.Fatalf("list len = %d", len(list))
	}

	err = svc.UpdateStation(st.ID, func(s *Station) error {
		s.Host = "192.168.1.51"
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateStation: %v", err)
	}
	got, err := svc.GetStation(st.ID)
	if err != nil || got.Host != "192.168.1.51" {
		t.Fatalf("GetStation: %+v err=%v", got, err)
	}

	if err := svc.DeleteStation(st.ID); err != nil {
		t.Fatalf("DeleteStation: %v", err)
	}
	if len(svc.ListStations()) != 0 {
		t.Fatal("expected empty list")
	}
}

func TestStationRejectsFastDavisPoll(t *testing.T) {
	err := ValidateStation(Station{
		ID:                  "st-1",
		Name:                "Davis",
		Type:                StationTypeDavisWeatherLinkLive,
		Host:                "10.0.0.1",
		PollIntervalSeconds: 5,
	})
	if err == nil {
		t.Fatal("expected poll interval error")
	}
}

func TestAPIUpdateGlobalValidates(t *testing.T) {
	dir := t.TempDir()
	svc, err := NewService(dir)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	err = svc.UpdateGlobal(func(g *GlobalSettings) error {
		g.API = &APISettings{Enabled: true, Key: "bad"}
		return nil
	})
	if err == nil {
		t.Fatal("expected validation error")
	}
	err = svc.UpdateGlobal(func(g *GlobalSettings) error {
		g.API = &APISettings{Enabled: true, Key: "awxb_" + strings.Repeat("b", 48)}
		return nil
	})
	if err != nil {
		t.Fatalf("UpdateGlobal: %v", err)
	}
	if !APIConfigured(svc.GetGlobal().API) {
		t.Fatal("api not configured after update")
	}
}

func TestStationUnmarshalEnabledDefault(t *testing.T) {
	var st Station
	if err := json.Unmarshal([]byte(`{"id":"s1","name":"N","type":"davis_weatherlink_live","host":"1.2.3.4"}`), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Enabled {
		t.Fatal("omitted enabled should default true")
	}
	if err := json.Unmarshal([]byte(`{"id":"s2","name":"N","type":"davis_weatherlink_live","host":"1.2.3.4","enabled":false}`), &st); err != nil {
		t.Fatal(err)
	}
	if st.Enabled {
		t.Fatal("explicit false must stick")
	}
}

func TestValidateEcowittStation(t *testing.T) {
	st := Station{
		ID:   "station-ecowitt",
		Name: "Ecowitt",
		Type: StationTypeEcowittGateway,
		Host: "192.168.1.60",
	}
	NormalizeStationDefaults(&st)
	if err := ValidateStation(st); err != nil {
		t.Fatal(err)
	}
	st.PollIntervalSeconds = 5
	if err := ValidateStation(st); err == nil {
		t.Fatal("expected poll floor error")
	}
}

func TestValidateTempestUDPStation(t *testing.T) {
	st := Station{
		ID:   "station-tempest",
		Name: "Tempest",
		Type: StationTypeTempestUDP,
	}
	NormalizeStationDefaults(&st)
	if st.ListenAddr != DefaultTempestUDPListenAddr {
		t.Fatalf("listen_addr = %q, want default %q", st.ListenAddr, DefaultTempestUDPListenAddr)
	}
	if err := ValidateStation(st); err != nil {
		t.Fatal(err)
	}
	st.ListenAddr = "not-an-addr"
	if err := ValidateStation(st); err == nil {
		t.Fatal("expected invalid listen_addr error")
	}
	for _, bad := range []string{"0.0.0.0:", "0.0.0.0:abc", "0.0.0.0:-1", "0.0.0.0:65536"} {
		st.ListenAddr = bad
		if err := ValidateStation(st); err == nil {
			t.Fatalf("listen_addr %q: expected invalid port error", bad)
		}
	}
	st.ListenAddr = "127.0.0.1:0" // ephemeral, used by the UDP listener test
	if err := ValidateStation(st); err != nil {
		t.Fatalf("listen_addr 127.0.0.1:0: %v", err)
	}
}

func TestValidateWeatherLinkIPStation(t *testing.T) {
	st := Station{
		ID:   "station-wlip",
		Name: "WeatherLinkIP",
		Type: StationTypeWeatherLinkIP,
		Host: "192.168.1.70",
	}
	NormalizeStationDefaults(&st)
	if st.PollIntervalSeconds != DefaultWeatherLinkIPPollIntervalSeconds {
		t.Fatalf("poll_interval_seconds = %d, want default %d", st.PollIntervalSeconds, DefaultWeatherLinkIPPollIntervalSeconds)
	}
	if err := ValidateStation(st); err != nil {
		t.Fatal(err)
	}
	st.Host = ""
	if err := ValidateStation(st); err == nil {
		t.Fatal("expected host required error")
	}
}

func TestValidateMQTTStation(t *testing.T) {
	st := Station{
		ID:        "station-mqtt",
		Name:      "MQTT",
		Type:      StationTypeMQTT,
		BrokerURL: "tcp://localhost:1883",
		Topic:     "weather/station",
	}
	NormalizeStationDefaults(&st)
	if err := ValidateStation(st); err != nil {
		t.Fatal(err)
	}
	if st.Username != "" || st.Password != "" {
		t.Fatal("unexpected creds from defaults")
	}

	st.BrokerURL = ""
	if err := ValidateStation(st); err == nil {
		t.Fatal("expected broker_url required error")
	}
	st.BrokerURL = "ssl://localhost:8883"
	if err := ValidateStation(st); err == nil {
		t.Fatal("expected unsupported scheme error")
	}
	st.BrokerURL = "http://localhost:80"
	if err := ValidateStation(st); err == nil {
		t.Fatal("expected non-mqtt scheme rejected")
	}
	st.BrokerURL = "tls://broker.local"
	if err := ValidateStation(st); err != nil {
		t.Fatalf("tls:// broker rejected: %v", err)
	}
	st.BrokerURL = "tcp://localhost"
	st.Topic = ""
	if err := ValidateStation(st); err == nil {
		t.Fatal("expected topic required error")
	}
	st.Topic = "weather/station"
	st.BrokerURL = "tcp://user:secret@localhost:1883"
	if err := ValidateStation(st); err == nil {
		t.Fatal("expected broker_url credentials rejected")
	}

	// Wildcard filters can match several publishers under one station identity.
	st.BrokerURL = "tcp://localhost:1883"
	st.Topic = "weather/+"
	if err := ValidateStation(st); err == nil {
		t.Fatal("expected plus wildcard topic rejected")
	}
	st.Topic = "weather/#"
	if err := ValidateStation(st); err == nil {
		t.Fatal("expected hash wildcard topic rejected")
	}

	// An opaque URL keeps credentials in Opaque; the error must not echo them.
	st.Topic = "weather/station"
	st.BrokerURL = "tcp:user:secret@broker.local"
	err := ValidateStation(st)
	if err == nil {
		t.Fatal("expected opaque broker_url rejected")
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("error echoes the opaque URL credential: %v", err)
	}
}

func TestNormalizeMQTTBrokerURL(t *testing.T) {
	st := Station{
		ID:        "s",
		Name:      "n",
		Type:      StationTypeMQTT,
		BrokerURL: "tcp://broker.local",
		Topic:     "t",
	}
	NormalizeStationDefaults(&st)
	if st.BrokerURL != "tcp://broker.local:1883" {
		t.Fatalf("broker_url = %q, want default port appended", st.BrokerURL)
	}

	// Port present is left untouched.
	st.BrokerURL = "tcp://broker.local:1884"
	NormalizeStationDefaults(&st)
	if st.BrokerURL != "tcp://broker.local:1884" {
		t.Fatalf("broker_url = %q, want port preserved", st.BrokerURL)
	}

	// tls:// gets the MQTT-over-TLS default port 8883.
	st.BrokerURL = "tls://broker.local"
	NormalizeStationDefaults(&st)
	if st.BrokerURL != "tls://broker.local:8883" {
		t.Fatalf("broker_url = %q, want tls default port appended", st.BrokerURL)
	}
	st.BrokerURL = "tls://broker.local:8884"
	NormalizeStationDefaults(&st)
	if st.BrokerURL != "tls://broker.local:8884" {
		t.Fatalf("broker_url = %q, want tls port preserved", st.BrokerURL)
	}

	// Uppercase scheme: url.Parse lowercases it, so the default port still
	// applies instead of paho dialing a portless host.
	st.BrokerURL = "TCP://broker.local"
	NormalizeStationDefaults(&st)
	if st.BrokerURL != "tcp://broker.local:1883" {
		t.Fatalf("broker_url = %q, want uppercase scheme normalized with default port", st.BrokerURL)
	}
}

func TestValidateGillASCIISTation(t *testing.T) {
	st := Station{
		ID:   "station-gill",
		Name: "Gill",
		Type: StationTypeGillASCII,
		Host: "192.168.1.80",
	}
	NormalizeStationDefaults(&st)
	if st.Host != "192.168.1.80:"+DefaultGillASCIIPort {
		t.Fatalf("host = %q, want default port appended", st.Host)
	}
	if err := ValidateStation(st); err != nil {
		t.Fatal(err)
	}

	// A port the operator chose is left untouched.
	st.Host = "192.168.1.80:9000"
	NormalizeStationDefaults(&st)
	if st.Host != "192.168.1.80:9000" {
		t.Fatalf("host = %q, want port preserved", st.Host)
	}
	if err := ValidateStation(st); err != nil {
		t.Fatal(err)
	}

	st.Host = ""
	if err := ValidateStation(st); err == nil {
		t.Fatal("expected host required error")
	}
	for _, bad := range []string{":8023", "192.168.1.80:", "192.168.1.80:abc", "192.168.1.80:0", "192.168.1.80:65536"} {
		st.Host = bad
		if err := ValidateStation(st); err == nil {
			t.Fatalf("host %q: expected invalid error (an empty host dials localhost)", bad)
		}
	}

	// An explicit IPv6 endpoint stays valid.
	st.Host = "[::1]:8023"
	if err := ValidateStation(st); err != nil {
		t.Fatalf("host %q: expected valid, got %v", st.Host, err)
	}
}
