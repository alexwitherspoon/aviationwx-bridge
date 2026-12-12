package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

func TestStationsCRUD(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	pass := server.configService.GetWebPassword()

	t.Run("list empty", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/stations", nil)
		req.SetBasicAuth("admin", pass)
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		var list []map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
			t.Fatal(err)
		}
		if len(list) != 0 {
			t.Fatalf("len = %d", len(list))
		}
	})

	var createdID string
	t.Run("create", func(t *testing.T) {
		body := map[string]interface{}{
			"name":                  "Scappoose Davis",
			"type":                  config.StationTypeDavisWeatherLinkLive,
			"enabled":               true,
			"host":                  "192.168.1.50",
			"poll_interval_seconds": 10,
			"txid":                  1,
		}
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/stations", bytes.NewReader(raw))
		req.SetBasicAuth("admin", pass)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}
		var got map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		createdID, _ = got["id"].(string)
		if createdID == "" {
			t.Fatal("missing id")
		}
		if got["host"] != "192.168.1.50" {
			t.Fatalf("host = %v", got["host"])
		}
	})

	t.Run("update", func(t *testing.T) {
		body := map[string]interface{}{
			"name":                  "Scappoose Davis North",
			"type":                  config.StationTypeDavisWeatherLinkLive,
			"enabled":               false,
			"host":                  "192.168.1.51",
			"poll_interval_seconds": 20,
			"txid":                  2,
		}
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPut, "/api/stations/"+createdID, bytes.NewReader(raw))
		req.SetBasicAuth("admin", pass)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}
		st, err := server.configService.GetStation(createdID)
		if err != nil {
			t.Fatal(err)
		}
		if st.Host != "192.168.1.51" || st.Enabled || st.Txid == nil || *st.Txid != 2 {
			t.Fatalf("updated = %+v", st)
		}
	})

	t.Run("update omits txid keeps transmitter", func(t *testing.T) {
		body := map[string]interface{}{
			"name": "Scappoose Davis Renamed",
			"host": "192.168.1.51",
		}
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPut, "/api/stations/"+createdID, bytes.NewReader(raw))
		req.SetBasicAuth("admin", pass)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}
		st, err := server.configService.GetStation(createdID)
		if err != nil {
			t.Fatal(err)
		}
		if st.Name != "Scappoose Davis Renamed" || st.Txid == nil || *st.Txid != 2 {
			t.Fatalf("txid should be preserved: %+v", st)
		}
	})

	t.Run("update null txid clears transmitter", func(t *testing.T) {
		body := map[string]interface{}{
			"txid": nil,
		}
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPut, "/api/stations/"+createdID, bytes.NewReader(raw))
		req.SetBasicAuth("admin", pass)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
		}
		st, err := server.configService.GetStation(createdID)
		if err != nil {
			t.Fatal(err)
		}
		if st.Txid != nil {
			t.Fatalf("txid should be cleared: %+v", st)
		}
	})

	t.Run("delete", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/api/stations/"+createdID, nil)
		req.SetBasicAuth("admin", pass)
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusNoContent {
			t.Fatalf("status = %d", w.Code)
		}
		if _, err := server.configService.GetStation(createdID); err == nil {
			t.Fatal("expected not found after delete")
		}
	})
}

func TestStationsMQTTBrokerChangeClearsPassword(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	pass := server.configService.GetWebPassword()

	create := map[string]interface{}{
		"name":       "MQTT",
		"type":       config.StationTypeMQTT,
		"enabled":    true,
		"broker_url": "tcp://broker-a:1883",
		"topic":      "weather/station",
		"username":   "user",
		"password":   "secret",
	}
	raw, _ := json.Marshal(create)
	req := httptest.NewRequest(http.MethodPost, "/api/stations", bytes.NewReader(raw))
	req.SetBasicAuth("admin", pass)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", w.Code, w.Body.String())
	}
	var got map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	id, _ := got["id"].(string)
	if id == "" {
		t.Fatal("missing id")
	}
	if got["password_set"] != true {
		t.Fatalf("password_set = %v, want true", got["password_set"])
	}

	update := func(body map[string]interface{}) map[string]interface{} {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPut, "/api/stations/"+id, bytes.NewReader(raw))
		req.SetBasicAuth("admin", pass)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("update status = %d body=%s", w.Code, w.Body.String())
		}
		var m map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	stored := func() config.Station {
		st, err := server.configService.GetStation(id)
		if err != nil {
			t.Fatal(err)
		}
		return *st
	}

	t.Run("same broker keeps password", func(t *testing.T) {
		m := update(map[string]interface{}{"topic": "weather/other"})
		if m["password_set"] != true {
			t.Fatalf("password_set = %v, want true", m["password_set"])
		}
		if stored().Password != "secret" {
			t.Fatalf("password = %q, want secret", stored().Password)
		}
	})

	t.Run("broker change clears password", func(t *testing.T) {
		m := update(map[string]interface{}{"broker_url": "tcp://broker-b:1883"})
		if m["password_set"] != false {
			t.Fatalf("password_set = %v, want false", m["password_set"])
		}
		if stored().Password != "" {
			t.Fatalf("password = %q, want empty", stored().Password)
		}
		if stored().BrokerURL != "tcp://broker-b:1883" {
			t.Fatalf("broker_url = %q", stored().BrokerURL)
		}
	})

	t.Run("same broker with port omitted keeps password", func(t *testing.T) {
		// Set a fresh password, then re-enter the same broker without the
		// default port. Normalization fills the port, so this is the same
		// broker and the password must not be cleared.
		m := update(map[string]interface{}{"password": "kept"})
		if m["password_set"] != true {
			t.Fatalf("password_set = %v, want true", m["password_set"])
		}
		m = update(map[string]interface{}{"broker_url": "tcp://broker-b"})
		if m["password_set"] != true {
			t.Fatalf("password_set = %v, want true (portless re-entry is the same broker)", m["password_set"])
		}
		if stored().Password != "kept" {
			t.Fatalf("password = %q, want kept", stored().Password)
		}
		if stored().BrokerURL != "tcp://broker-b:1883" {
			t.Fatalf("broker_url = %q, want tcp://broker-b:1883", stored().BrokerURL)
		}
	})

	t.Run("broker change with new password keeps the new one", func(t *testing.T) {
		m := update(map[string]interface{}{
			"broker_url": "tcp://broker-c:1883",
			"password":   "newsecret",
		})
		if m["password_set"] != true {
			t.Fatalf("password_set = %v, want true", m["password_set"])
		}
		if stored().Password != "newsecret" {
			t.Fatalf("password = %q, want newsecret", stored().Password)
		}
	})
}

func TestStationsMQTTUsernameChangeClearsPassword(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	pass := server.configService.GetWebPassword()

	create := map[string]interface{}{
		"name":       "MQTT",
		"type":       config.StationTypeMQTT,
		"enabled":    true,
		"broker_url": "tcp://broker-a:1883",
		"topic":      "weather/station",
		"username":   "user",
		"password":   "secret",
	}
	raw, _ := json.Marshal(create)
	req := httptest.NewRequest(http.MethodPost, "/api/stations", bytes.NewReader(raw))
	req.SetBasicAuth("admin", pass)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", w.Code, w.Body.String())
	}
	var got map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	id, _ := got["id"].(string)
	if id == "" {
		t.Fatal("missing id")
	}
	if got["password_set"] != true {
		t.Fatalf("password_set = %v, want true", got["password_set"])
	}

	update := func(body map[string]interface{}) map[string]interface{} {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPut, "/api/stations/"+id, bytes.NewReader(raw))
		req.SetBasicAuth("admin", pass)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("update status = %d body=%s", w.Code, w.Body.String())
		}
		var m map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	stored := func() config.Station {
		st, err := server.configService.GetStation(id)
		if err != nil {
			t.Fatal(err)
		}
		return *st
	}

	t.Run("same username keeps password", func(t *testing.T) {
		m := update(map[string]interface{}{"topic": "weather/other"})
		if m["password_set"] != true {
			t.Fatalf("password_set = %v, want true", m["password_set"])
		}
		if stored().Password != "secret" {
			t.Fatalf("password = %q, want secret", stored().Password)
		}
	})

	t.Run("username change clears password", func(t *testing.T) {
		m := update(map[string]interface{}{"username": "user2"})
		if m["password_set"] != false {
			t.Fatalf("password_set = %v, want false", m["password_set"])
		}
		if stored().Password != "" {
			t.Fatalf("password = %q, want empty", stored().Password)
		}
		if stored().Username != "user2" {
			t.Fatalf("username = %q", stored().Username)
		}
	})

	t.Run("username change with new password keeps the new one", func(t *testing.T) {
		m := update(map[string]interface{}{
			"username": "user3",
			"password": "newsecret",
		})
		if m["password_set"] != true {
			t.Fatalf("password_set = %v, want true", m["password_set"])
		}
		if stored().Password != "newsecret" {
			t.Fatalf("password = %q, want newsecret", stored().Password)
		}
		if stored().Username != "user3" {
			t.Fatalf("username = %q, want user3", stored().Username)
		}
	})
}

func TestStationsGillCRUD(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	pass := server.configService.GetWebPassword()

	post := func(body map[string]interface{}) (int, map[string]interface{}, string) {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/stations", bytes.NewReader(raw))
		req.SetBasicAuth("admin", pass)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		server.GetMux().ServeHTTP(w, req)
		var m map[string]interface{}
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		return w.Code, m, w.Body.String()
	}

	t.Run("create with portless host gets the MetStream default port", func(t *testing.T) {
		code, got, rawBody := post(map[string]interface{}{
			"name":    "Gill",
			"type":    config.StationTypeGillASCII,
			"enabled": true,
			"host":    "192.168.1.80",
		})
		if code != http.StatusCreated {
			t.Fatalf("status = %d body=%s", code, rawBody)
		}
		if got["host"] != "192.168.1.80:8023" {
			t.Fatalf("host = %v, want the default port appended", got["host"])
		}
		if _, has := got["poll_interval_seconds"]; has {
			t.Fatal("gill stations have no poll interval; the stream is the instrument's rate")
		}
	})

	t.Run("create with an explicit port is preserved", func(t *testing.T) {
		_, got, rawBody := post(map[string]interface{}{
			"name":    "Gill 2",
			"type":    config.StationTypeGillASCII,
			"enabled": true,
			"host":    "192.168.1.80:9000",
		})
		if rawBody == "" {
			t.Fatal("empty body")
		}
		if got["host"] != "192.168.1.80:9000" {
			t.Fatalf("host = %v, want the operator's port kept", got["host"])
		}
	})

	t.Run("create without a host is rejected", func(t *testing.T) {
		code, _, rawBody := post(map[string]interface{}{
			"name":    "Gill 3",
			"type":    config.StationTypeGillASCII,
			"enabled": true,
		})
		if code != http.StatusBadRequest {
			t.Fatalf("status = %d body=%s, want 400", code, rawBody)
		}
	})
}

func TestStationsCreateRejectsFastPoll(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	pass := server.configService.GetWebPassword()
	body := map[string]interface{}{
		"name":                  "Fast",
		"type":                  config.StationTypeDavisWeatherLinkLive,
		"enabled":               true,
		"host":                  "192.168.1.50",
		"poll_interval_seconds": 5,
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/stations", bytes.NewReader(raw))
	req.SetBasicAuth("admin", pass)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code == http.StatusCreated {
		t.Fatal("expected rejection for poll < 10s")
	}
}

func TestStationsHTTPInterceptorCRUD(t *testing.T) {
	server := testServerWithAuth(t, ServerConfig{})
	pass := server.configService.GetWebPassword()

	body := map[string]interface{}{
		"name":        "WU Interceptor",
		"type":        config.StationTypeHTTPInterceptor,
		"enabled":     true,
		"listen_addr": "127.0.0.1:18090",
		"listen_path": "/weatherstation/updateweatherstation.php",
		"dialect":     config.HTTPInterceptorDialectWunderground,
	}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/stations", bytes.NewReader(raw))
	req.SetBasicAuth("admin", pass)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", w.Code, w.Body.String())
	}
	var got map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	id, _ := got["id"].(string)
	if id == "" {
		t.Fatal("missing id")
	}
	if got["listen_addr"] != "127.0.0.1:18090" {
		t.Fatalf("listen_addr = %v", got["listen_addr"])
	}
	if _, hasHost := got["host"]; hasHost {
		t.Fatal("interceptor response should omit davis host")
	}

	upd := map[string]interface{}{
		"listen_path": "/custom/update.php",
		"listen_addr": "0.0.0.0:8091",
	}
	raw, _ = json.Marshal(upd)
	req = httptest.NewRequest(http.MethodPut, "/api/stations/"+id, bytes.NewReader(raw))
	req.SetBasicAuth("admin", pass)
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("update status = %d body=%s", w.Code, w.Body.String())
	}
	st, err := server.configService.GetStation(id)
	if err != nil {
		t.Fatal(err)
	}
	if st.ListenPath != "/custom/update.php" || st.ListenAddr != "0.0.0.0:8091" {
		t.Fatalf("updated = %+v", st)
	}

	req = httptest.NewRequest(http.MethodDelete, "/api/stations/"+id, nil)
	req.SetBasicAuth("admin", pass)
	w = httptest.NewRecorder()
	server.GetMux().ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d", w.Code)
	}
}
