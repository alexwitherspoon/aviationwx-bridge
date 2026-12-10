package station

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

const (
	weatherLinkIPDefaultPort  = 22222
	weatherLinkIPAPIMeta      = "vantage_serial_v1"
	weatherLinkIPLoopSize     = 99
	weatherLinkIPTimeSize     = 8
	weatherLinkIPACK          = 0x06
	weatherLinkIPWakeAttempts = 3
	weatherLinkIPWakeDelay    = 1200 * time.Millisecond
)

// vantageCRCTable is the Davis CRC-CCITT (poly 0x1021) lookup table.
var vantageCRCTable = buildVantageCRCTable()

func buildVantageCRCTable() [256]uint16 {
	var t [256]uint16
	for i := range t {
		crc := uint16(i) << 8
		for j := 0; j < 8; j++ {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
		t[i] = crc
	}
	return t
}

// vantageCRC16 computes the Davis Vantage 16-bit CRC. A valid packet (data +
// its trailing 2 CRC bytes) yields zero.
func vantageCRC16(data []byte) uint16 {
	var crc uint16
	for _, b := range data {
		crc = (vantageCRCTable[(crc>>8)^uint16(b)] ^ (crc << 8)) & 0xffff
	}
	return crc
}

// WeatherLinkIP polls a legacy Davis IP logger over the Vantage serial
// protocol (raw TCP on port 22222). It is distinct from WeatherLink Live Local
// HTTP (davis_weatherlink_live).
type WeatherLinkIP struct {
	dial func(ctx context.Context, addr string) (net.Conn, error)
}

// NewWeatherLinkIP returns a legacy Davis IP logger provider.
func NewWeatherLinkIP() *WeatherLinkIP {
	return &WeatherLinkIP{dial: defaultWeatherLinkIPDial}
}

func defaultWeatherLinkIPDial(ctx context.Context, addr string) (net.Conn, error) {
	d := net.Dialer{Timeout: LANPollTimeout}
	return d.DialContext(ctx, "tcp", addr)
}

// Poll implements Provider. Each call opens a fresh TCP session (wake + GETTIME
// + LOOP) and then closes it so WeatherLink.com uploads can proceed.
func (w *WeatherLinkIP) Poll(ctx context.Context, cfg config.Station) (*Observation, error) {
	addr, err := weatherLinkIPAddr(cfg.Host)
	if err != nil {
		return nil, err
	}
	conn, err := w.dial(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("weatherlink_ip dial: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}

	if err := weatherLinkIPWake(ctx, conn); err != nil {
		return nil, err
	}
	// The wake leaves a short per-attempt read deadline; restore the full poll
	// deadline before the GETTIME and LOOP reads.
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	consoleTime, err := weatherLinkIPGetTime(conn)
	if err != nil {
		return nil, err
	}
	loop, err := weatherLinkIPLoop(conn)
	if err != nil {
		return nil, err
	}

	return &Observation{
		SourceID:   cfg.ID,
		Provider:   ProviderWeatherLinkIP,
		ObservedAt: consoleTime,
		ProviderMeta: map[string]interface{}{
			"api":  weatherLinkIPAPIMeta,
			"port": weatherLinkIPDefaultPort,
			"raw": map[string]interface{}{
				"loop_base64": base64.StdEncoding.EncodeToString(loop),
				"loop_hex":    fmt.Sprintf("%x", loop),
			},
		},
	}, nil
}

func weatherLinkIPAddr(host string) (string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("weatherlink_ip host is empty")
	}
	if _, _, err := net.SplitHostPort(host); err == nil {
		return host, nil
	}
	// Bare hostname, IPv4, or IPv6. Strip optional brackets so JoinHostPort
	// does not produce [[addr]]:port.
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	return net.JoinHostPort(host, fmt.Sprintf("%d", weatherLinkIPDefaultPort)), nil
}

// weatherLinkIPWake sends the wake byte and waits for the \n\r acknowledgement.
//
// A console that has just woken from sleep can miss the first wake byte: the
// serial handler is not yet armed, so the byte is dropped and no ack comes.
// A console can also drop the second byte while it finishes coming up, so we
// retry a bounded number of times. Each attempt reads for at most
// weatherLinkIPWakeDelay, and we pause weatherLinkIPWakeDelay between attempts,
// so the worst case (3 attempts, no ack) is ~6s, comfortably inside the 10s
// poll deadline the manager sets. The per-attempt read deadline is what makes
// a dropped byte fail fast; without it the first attempt would block on the
// shared conn deadline. Callers restore the full poll deadline after a
// successful wake.
func weatherLinkIPWake(ctx context.Context, conn net.Conn) error {
	var lastErr error
	for attempt := 1; attempt <= weatherLinkIPWakeAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("weatherlink_ip wake: %w", ctx.Err())
			case <-time.After(weatherLinkIPWakeDelay):
			}
		}
		_ = conn.SetReadDeadline(time.Now().Add(weatherLinkIPWakeDelay))
		if err := weatherLinkIPWakeOnce(conn); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	return fmt.Errorf("weatherlink_ip wake after %d attempts: %w", weatherLinkIPWakeAttempts, lastErr)
}

// weatherLinkIPWakeOnce performs a single wake: send the byte, wait for the ack.
func weatherLinkIPWakeOnce(conn net.Conn) error {
	if _, err := conn.Write([]byte("\n")); err != nil {
		return fmt.Errorf("wake write: %w", err)
	}
	buf := make([]byte, 2)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return fmt.Errorf("wake read: %w", err)
	}
	if buf[0] != '\n' || buf[1] != '\r' {
		return fmt.Errorf("wake ack %q", buf)
	}
	return nil
}

// weatherLinkIPGetTime requests and parses the console clock.
func weatherLinkIPGetTime(conn net.Conn) (time.Time, error) {
	if _, err := conn.Write([]byte("GETTIME\n")); err != nil {
		return time.Time{}, fmt.Errorf("weatherlink_ip gettime write: %w", err)
	}
	if err := readVantageACK(conn); err != nil {
		return time.Time{}, fmt.Errorf("weatherlink_ip gettime ack: %w", err)
	}
	raw := make([]byte, weatherLinkIPTimeSize)
	if _, err := io.ReadFull(conn, raw); err != nil {
		return time.Time{}, fmt.Errorf("weatherlink_ip gettime read: %w", err)
	}
	if vantageCRC16(raw) != 0 {
		return time.Time{}, fmt.Errorf("weatherlink_ip gettime CRC mismatch")
	}
	t, ok := parseVantageTime(raw[:6])
	if !ok {
		return time.Time{}, fmt.Errorf("weatherlink_ip gettime invalid time")
	}
	return t, nil
}

// weatherLinkIPLoop requests one LOOP packet and verifies its CRC.
func weatherLinkIPLoop(conn net.Conn) ([]byte, error) {
	if _, err := conn.Write([]byte("LOOP 1\n")); err != nil {
		return nil, fmt.Errorf("weatherlink_ip loop write: %w", err)
	}
	if err := readVantageACK(conn); err != nil {
		return nil, fmt.Errorf("weatherlink_ip loop ack: %w", err)
	}
	raw := make([]byte, weatherLinkIPLoopSize)
	if _, err := io.ReadFull(conn, raw); err != nil {
		return nil, fmt.Errorf("weatherlink_ip loop read: %w", err)
	}
	if vantageCRC16(raw) != 0 {
		return nil, fmt.Errorf("weatherlink_ip loop CRC mismatch")
	}
	return raw, nil
}

// readVantageACK reads and validates the single-byte ACK (0x06) the logger
// sends before each binary response.
func readVantageACK(conn net.Conn) error {
	buf := make([]byte, 1)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return fmt.Errorf("read ack: %w", err)
	}
	if buf[0] != weatherLinkIPACK {
		return fmt.Errorf("unexpected ack %#x, want %#x", buf[0], weatherLinkIPACK)
	}
	return nil
}

// parseVantageTime parses the 6 time bytes of a GETTIME response.
//
// NOTE: GETTIME returns the console's local wall clock, not UTC. We label it
// UTC pending real-hardware validation; if consoles run in the site timezone,
// observed_at is offset and needs a timezone correction.
func parseVantageTime(raw []byte) (time.Time, bool) {
	if len(raw) != 6 {
		return time.Time{}, false
	}
	sec := int(raw[0])
	minute := int(raw[1])
	hr := int(raw[2])
	day := int(raw[3])
	mon := int(raw[4])
	// The year byte is the year minus 1900. Decode it unsigned: a signed
	// cast turns 2028 (0x80) into a negative offset and decodes as 1772.
	yr := int(raw[5]) + 1900
	if yr < 2000 || yr > 2099 ||
		mon < 1 || mon > 12 || day < 1 || day > 31 ||
		hr > 23 || minute > 59 || sec > 59 {
		return time.Time{}, false
	}
	t := time.Date(yr, time.Month(mon), day, hr, minute, sec, 0, time.UTC)
	// time.Date normalizes impossible dates (Feb 31 becomes Mar 3). Confirm
	// every field survives the round-trip so a bad console clock is rejected
	// instead of silently shifted to a nearby valid instant.
	if t.Year() != yr || int(t.Month()) != mon || t.Day() != day ||
		t.Hour() != hr || t.Minute() != minute || t.Second() != sec {
		return time.Time{}, false
	}
	return t, true
}
