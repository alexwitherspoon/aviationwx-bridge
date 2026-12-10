package station

import (
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

func TestVantageCRC16(t *testing.T) {
	// Documented Davis test vector: crc16([C6 CE A2 03]) == 0xe2b4.
	if got := vantageCRC16([]byte{0xC6, 0xCE, 0xA2, 0x03}); got != 0xe2b4 {
		t.Fatalf("crc16 = %#x, want 0xe2b4", got)
	}
}

func TestVantagePacketCRC(t *testing.T) {
	// A valid packet (data + big-endian CRC) yields zero.
	data := []byte("LOOP packet test data")
	crc := vantageCRC16(data)
	pkt := append(append([]byte{}, data...), byte(crc>>8), byte(crc))
	if got := vantageCRC16(pkt); got != 0 {
		t.Fatalf("crc16(packet) = %#x, want 0", got)
	}
}

func TestParseVantageTime(t *testing.T) {
	raw := []byte{30, 15, 14, 25, 11, 125} // 2025-11-25 14:15:30
	got, ok := parseVantageTime(raw)
	if !ok {
		t.Fatal("parse failed")
	}
	want := time.Date(2025, 11, 25, 14, 15, 30, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("time = %v, want %v", got, want)
	}
	// 2028: the year byte is 0x80. A signed cast would make it negative and
	// decode as 1772; the unsigned decode must keep it in range.
	got, ok = parseVantageTime([]byte{0, 0, 0, 1, 1, 128})
	if !ok {
		t.Fatal("2028 parse failed")
	}
	if !got.Equal(time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("2028 time = %v, want 2028-01-01", got)
	}

	// Impossible dates and out-of-range fields are rejected, not normalized.
	invalid := [][]byte{
		{99, 99, 99, 99, 99, 125}, // every field out of range
		{60, 0, 0, 1, 1, 125},     // second 60
		{0, 0, 0, 31, 2, 125},     // Feb 31 (time.Date would shift to Mar 3)
		{0, 0, 0, 31, 4, 125},     // Apr 31 (time.Date would shift to May 1)
		{0, 0, 0, 1, 1, 99},       // 1999, before the supported range
		{0, 0, 0, 1, 1, 200},      // 2100, after the supported range
	}
	for _, raw := range invalid {
		if _, ok := parseVantageTime(raw); ok {
			t.Fatalf("expected invalid time for %v", raw)
		}
	}
}

func TestWeatherLinkIPAddr(t *testing.T) {
	cases := []struct {
		host string
		want string
	}{
		{"192.168.1.50", "192.168.1.50:22222"},
		{"weather.example.com", "weather.example.com:22222"},
		{"[::1]", "[::1]:22222"},
		{"[fe80::1]", "[fe80::1]:22222"},
	}
	for _, c := range cases {
		got, err := weatherLinkIPAddr(c.host)
		if err != nil {
			t.Fatalf("weatherLinkIPAddr(%q) error: %v", c.host, err)
		}
		if got != c.want {
			t.Fatalf("weatherLinkIPAddr(%q) = %q, want %q", c.host, got, c.want)
		}
		// The result must be dialable: SplitHostPort must accept it.
		if _, _, err := net.SplitHostPort(got); err != nil {
			t.Fatalf("weatherLinkIPAddr(%q) = %q is not dialable: %v", c.host, got, err)
		}
	}

	if _, err := weatherLinkIPAddr("   "); err == nil {
		t.Fatal("expected error for blank host")
	}
}

func TestWeatherLinkIPPoll(t *testing.T) {
	timeBytes := []byte{30, 15, 14, 25, 11, 125} // 2025-11-25 14:15:30
	loopData := make([]byte, 97)
	copy(loopData, "LOO")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		// Wake: read '\n', write '\n\r'.
		buf := make([]byte, 1)
		_, _ = io.ReadFull(conn, buf)
		_, _ = conn.Write([]byte("\n\r"))

		// GETTIME: read "GETTIME\n", write ACK, then 8 bytes (6 time + 2 CRC).
		cmd := make([]byte, 8)
		_, _ = io.ReadFull(conn, cmd)
		_, _ = conn.Write([]byte{weatherLinkIPACK})
		timeCRC := vantageCRC16(timeBytes)
		_, _ = conn.Write(append(append([]byte{}, timeBytes...), byte(timeCRC>>8), byte(timeCRC)))

		// LOOP 1: read "LOOP 1\n", write ACK, then 99 bytes (97 data + 2 CRC).
		loopCmd := make([]byte, 7)
		_, _ = io.ReadFull(conn, loopCmd)
		_, _ = conn.Write([]byte{weatherLinkIPACK})
		loopCRC := vantageCRC16(loopData)
		_, _ = conn.Write(append(append([]byte{}, loopData...), byte(loopCRC>>8), byte(loopCRC)))
	}()

	st := config.Station{ID: "station-wlip", Type: config.StationTypeWeatherLinkIP, Host: ln.Addr().String()}
	obs, err := NewWeatherLinkIP().Poll(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	if obs.Provider != ProviderWeatherLinkIP {
		t.Errorf("provider = %q", obs.Provider)
	}
	if !obs.ObservedAt.Equal(time.Date(2025, 11, 25, 14, 15, 30, 0, time.UTC)) {
		t.Errorf("observed_at = %v", obs.ObservedAt)
	}
	if obs.ProviderMeta["raw"] == nil {
		t.Error("expected raw loop packet")
	}
}

func TestWeatherLinkIPPollRetriesDroppedWake(t *testing.T) {
	// F6 regression: a console waking from sleep can miss the first wake byte
	// (the serial handler is not yet armed), so the first '\n' gets no ack.
	// The wake must retry, not fail the poll. This mock swallows the first
	// newline, then acks the second, then serves GETTIME and LOOP.
	timeBytes := []byte{30, 15, 14, 25, 11, 125} // 2025-11-25 14:15:30
	loopData := make([]byte, 97)
	copy(loopData, "LOO")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var wakeBytes atomic.Int32

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		// Wake: swallow the first '\n' (no ack), ack the second.
		buf := make([]byte, 1)
		for {
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			wakeBytes.Add(1)
			if wakeBytes.Load() >= 2 {
				_, _ = conn.Write([]byte("\n\r"))
				break
			}
		}

		// GETTIME: read "GETTIME\n", write ACK, then 8 bytes (6 time + 2 CRC).
		cmd := make([]byte, 8)
		if _, err := io.ReadFull(conn, cmd); err != nil {
			return
		}
		_, _ = conn.Write([]byte{weatherLinkIPACK})
		timeCRC := vantageCRC16(timeBytes)
		_, _ = conn.Write(append(append([]byte{}, timeBytes...), byte(timeCRC>>8), byte(timeCRC)))

		// LOOP 1: read "LOOP 1\n", write ACK, then 99 bytes (97 data + 2 CRC).
		loopCmd := make([]byte, 7)
		if _, err := io.ReadFull(conn, loopCmd); err != nil {
			return
		}
		_, _ = conn.Write([]byte{weatherLinkIPACK})
		loopCRC := vantageCRC16(loopData)
		_, _ = conn.Write(append(append([]byte{}, loopData...), byte(loopCRC>>8), byte(loopCRC)))
	}()

	st := config.Station{ID: "station-wlip", Type: config.StationTypeWeatherLinkIP, Host: ln.Addr().String()}
	obs, err := NewWeatherLinkIP().Poll(context.Background(), st)
	if err != nil {
		t.Fatalf("Poll should succeed after retrying a dropped wake byte: %v", err)
	}
	if got := wakeBytes.Load(); got < 2 {
		t.Fatalf("expected the console to receive at least 2 wake bytes, got %d", got)
	}
	if !obs.ObservedAt.Equal(time.Date(2025, 11, 25, 14, 15, 30, 0, time.UTC)) {
		t.Errorf("observed_at = %v", obs.ObservedAt)
	}
}

func TestWeatherLinkIPBadACK(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()

		// Wake: read '\n', write '\n\r'.
		buf := make([]byte, 1)
		_, _ = io.ReadFull(conn, buf)
		_, _ = conn.Write([]byte("\n\r"))

		// GETTIME: read "GETTIME\n", write a bogus ACK byte instead of 0x06.
		cmd := make([]byte, 8)
		_, _ = io.ReadFull(conn, cmd)
		_, _ = conn.Write([]byte{0x00})
		// Keep the connection open so the client's ACK read reliably gets the
		// 0x00 byte instead of an EOF, and the error names the bad value.
		time.Sleep(100 * time.Millisecond)
	}()

	st := config.Station{ID: "station-wlip", Type: config.StationTypeWeatherLinkIP, Host: ln.Addr().String()}
	if _, err := NewWeatherLinkIP().Poll(context.Background(), st); err == nil {
		t.Fatal("expected error on bad ACK")
	} else if !strings.Contains(err.Error(), "unexpected ack 0x0") {
		// The error must name the exact bad byte (0x0), so removing ACK
		// validation cannot pass by falling through to a payload EOF.
		t.Fatalf("error does not identify the bad ACK byte: %v", err)
	}
}
