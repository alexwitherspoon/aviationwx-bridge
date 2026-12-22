package station

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

// gillTestFrame wraps a body in Gill ASCII framing (STX, body, ETX, XOR
// checksum, CRLF) the way the instrument emits it. The bodies are verbatim
// full data strings from the MaxiMet and MetPak manuals.
func gillTestFrame(body string) []byte {
	var sum byte
	for _, b := range body {
		sum ^= byte(b)
	}
	out := []byte{gillSTX}
	out = append(out, body...)
	out = append(out, gillETX)
	out = append(out, hex.EncodeToString([]byte{sum})...)
	out = append(out, '\r', '\n')
	return out
}

// Frame bodies copied from the vendor manuals.
const (
	// MaxiMet GMX200 full data string (MaxiMet manual issue 14).
	gillBodyGMX200 = "Q,048,000.02,106,000,000.00,000,000.00,0100,058,07:58,12:08,16:19,143:+09,16:57,17:39,18:19,00,+00,+1,,2018-01-16T09:29:31.1,+05.0,0000"
	// MaxiMet GMX240 full data string (MaxiMet manual issue 14).
	gillBodyGMX240 = "Q,180,000.06,133,000.21,00000.000,000.000,+50.763060:-001.540268:+0001.60,2017-11-02T15:07:27.6,+05.0,0004"
	// MetPak default data string with a time field, factory-default clock
	// (MetPak manual issue 3, MetSet View Output).
	gillBodyMetPakTime = "Q,127,000.03,000,2000-01-01T00:40:50.2,+10.5,0000"
	// MetPak Pro default data string: no time field at all (MetPak manual
	// issue 3, para 2.2.2).
	gillBodyMetPakNoTime = "Q,249,000.01,1017.3,049.2,+021.4,+010.3,+040.45,+000.06,+000.04,0000.000,+11.6,00"
)

func TestGillFrameReader_SingleFrame(t *testing.T) {
	r := &gillFrameReader{}
	frames := r.feed(gillTestFrame(gillBodyGMX200))
	if len(frames) != 1 {
		t.Fatalf("frames = %d, want 1", len(frames))
	}
	if string(frames[0]) != gillBodyGMX200 {
		t.Fatalf("body = %q", frames[0])
	}
}

func TestGillFrameReader_SplitAcrossFeeds(t *testing.T) {
	raw := gillTestFrame(gillBodyGMX200)
	r := &gillFrameReader{}

	// Feed byte by byte: the worst case for every state boundary, including
	// the two-byte checksum split.
	var frames [][]byte
	for i := 0; i < len(raw); i++ {
		frames = append(frames, r.feed(raw[i:i+1])...)
	}
	if len(frames) != 1 || string(frames[0]) != gillBodyGMX200 {
		t.Fatalf("reassembled %d frames, want 1 with the full body", len(frames))
	}
}

func TestGillFrameReader_BackToBackWithoutTerminator(t *testing.T) {
	// ASCTERM can be configured to no terminator: frames run together.
	body2 := "Q,100,005.00,120,000.50,2026-12-10T12:00:00,+05.0,0000"
	first := gillTestFrame(gillBodyGMX200)
	raw := append(first[:len(first)-2], gillTestFrame(body2)...)
	r := &gillFrameReader{}
	frames := r.feed(raw)
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want 2", len(frames))
	}
	if string(frames[0]) != gillBodyGMX200 || string(frames[1]) != body2 {
		t.Fatalf("bodies = %q, %q", frames[0], frames[1])
	}
}

func TestGillFrameReader_GarbageBeforeFirstSTX(t *testing.T) {
	r := &gillFrameReader{}
	prefix := []byte("noise\r\n\x00\x01\x04\r\n")
	frames := r.feed(append(prefix, gillTestFrame(gillBodyGMX200)...))
	if len(frames) != 1 || string(frames[0]) != gillBodyGMX200 {
		t.Fatalf("frames = %d, want the single clean frame", len(frames))
	}
	if r.takeDropped() != 0 {
		t.Fatal("stray bytes outside a frame are not dropped frames")
	}
}

func TestGillFrameReader_TruncatedFrameResyncs(t *testing.T) {
	raw := gillTestFrame(gillBodyGMX200)
	// Cut the first frame mid-body, then append a clean frame. The reader
	// must resynchronize on the cut frame's own STX and deliver only the
	// clean one.
	cut := len(raw) / 2
	r := &gillFrameReader{}
	frames := r.feed(append(raw[:cut], gillTestFrame(gillBodyGMX240)...))
	if len(frames) != 1 || string(frames[0]) != gillBodyGMX240 {
		t.Fatalf("frames = %d, want the single clean frame", len(frames))
	}
	if r.takeDropped() != 1 {
		t.Fatal("truncated frame should count as one drop")
	}
}

func TestGillFrameReader_BadChecksum(t *testing.T) {
	raw := gillTestFrame(gillBodyGMX200)
	// Corrupt the last checksum hex digit.
	for i := len(raw) - 1; i >= 0; i-- {
		if isGillHexDigit(raw[i]) {
			if raw[i] == '5' {
				raw[i] = '6'
			} else {
				raw[i] = '5'
			}
			break
		}
	}
	raw = append(raw, gillTestFrame(gillBodyGMX240)...)
	r := &gillFrameReader{}
	frames := r.feed(raw)
	if len(frames) != 1 || string(frames[0]) != gillBodyGMX240 {
		t.Fatalf("frames = %d, want only the clean frame", len(frames))
	}
	if r.takeDropped() != 1 {
		t.Fatal("bad checksum should count as one drop")
	}
}

func TestGillFrameReader_BackToBackSTXIsNotADrop(t *testing.T) {
	// A stray STX with no body before a clean frame is framing noise, not
	// data loss: the reader resynchronizes without counting a drop.
	raw := []byte{gillSTX}
	raw = append(raw, gillTestFrame(gillBodyGMX200)...)
	r := &gillFrameReader{}
	frames := r.feed(raw)
	if len(frames) != 1 || string(frames[0]) != gillBodyGMX200 {
		t.Fatalf("frames = %d, want the single clean frame", len(frames))
	}
	if r.takeDropped() != 0 {
		t.Fatal("bodyless STX should not count as a dropped frame")
	}
}

func TestGillFrameReader_MissingChecksumIsADrop(t *testing.T) {
	// A body whose checksum never arrives (a non-hex byte, here the CRLF
	// terminator, sits where the checksum must be) is data loss.
	body := "Q,090,003.30,001,2026-12-10T12:00:00,+05.0,0000"
	var raw []byte
	raw = append(raw, gillSTX)
	raw = append(raw, body...)
	raw = append(raw, gillETX, '\r', '\n')
	raw = append(raw, gillTestFrame(gillBodyGMX240)...)
	r := &gillFrameReader{}
	frames := r.feed(raw)
	if len(frames) != 1 || string(frames[0]) != gillBodyGMX240 {
		t.Fatalf("frames = %d, want only the clean frame", len(frames))
	}
	if r.takeDropped() != 1 {
		t.Fatal("missing checksum should count as one drop")
	}
}

func TestGillFrameReader_LowercaseChecksum(t *testing.T) {
	body := "Q,090,003.30,001,2026-12-10T12:00:00,+05.0,0000"
	var sum byte
	for _, b := range body {
		sum ^= byte(b)
	}
	lower := strings.ToLower(hex.EncodeToString([]byte{sum}))
	r := &gillFrameReader{}
	var raw []byte
	raw = append(raw, gillSTX)
	raw = append(raw, body...)
	raw = append(raw, gillETX)
	raw = append(raw, lower...)
	frames := r.feed(raw)
	if len(frames) != 1 || string(frames[0]) != body {
		t.Fatalf("lowercase checksum: frames = %d, want 1", len(frames))
	}
}

// gillTestFrameNoTerminator is gillTestFrame without the CRLF line
// terminator (ASCTERM configured to none).
func gillTestFrameNoTerminator(body string) []byte {
	f := gillTestFrame(body)
	return f[:len(f)-2]
}

func TestGillFrameReader_MissingChecksumKeepsNextSTX(t *testing.T) {
	// Terminator configured to none: the byte after a lost checksum is the
	// next frame's STX. Resynchronizing on it keeps the next frame instead
	// of consuming it as outside noise.
	body1 := "Q,090,003.30,001,2026-12-10T12:00:00,+05.0,0000"
	var raw []byte
	raw = append(raw, gillSTX)
	raw = append(raw, body1...)
	raw = append(raw, gillETX) // checksum lost entirely, no terminator
	raw = append(raw, gillTestFrameNoTerminator(gillBodyGMX240)...)
	r := &gillFrameReader{}
	frames := r.feed(raw)
	if len(frames) != 1 || string(frames[0]) != gillBodyGMX240 {
		t.Fatalf("frames = %d, want the clean second frame", len(frames))
	}
	if r.takeDropped() != 1 {
		t.Fatal("the first body should count as one drop")
	}
}

func TestGillFrameReader_OverlongBody(t *testing.T) {
	// A stream that lost its ETX must not accumulate without bound: the
	// reader discards the partial body and resynchronizes on the next STX.
	pat := "Q,180,000.06,133,000.21,"
	long := strings.Repeat(pat, gillMaxFrame/len(pat)+2)
	raw := []byte{gillSTX}
	raw = append(raw, long...)
	raw = append(raw, gillTestFrame(gillBodyGMX200)...)
	r := &gillFrameReader{}
	frames := r.feed(raw)
	if len(frames) != 1 || string(frames[0]) != gillBodyGMX200 {
		t.Fatalf("frames = %d, want the single clean frame", len(frames))
	}
	if r.takeDropped() != 1 {
		t.Fatal("overlong body should count as one drop")
	}
}

func TestGillObservationTime(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		want   time.Time
		wantOK bool
	}{
		{
			name:   "gmx200 fractional seconds",
			body:   gillBodyGMX200,
			want:   time.Date(2018, 1, 16, 9, 29, 31, 100000000, time.UTC),
			wantOK: true,
		},
		{
			name:   "gmx240 gps variant",
			body:   gillBodyGMX240,
			want:   time.Date(2017, 11, 2, 15, 7, 27, 600000000, time.UTC),
			wantOK: true,
		},
		{
			name:   "metpak no time field",
			body:   gillBodyMetPakNoTime,
			wantOK: false,
		},
		{
			name:   "no timestamp at all",
			body:   "Q,180,000.06,133,000.21,+05.0,0000",
			wantOK: false,
		},
		{
			name:   "impossible date",
			body:   "Q,180,000.06,133,000.21,2026-02-30T10:00:00,+05.0,0000",
			wantOK: false,
		},
		{
			// Sunrise/sunset times are hh:mm only and GPS coordinates carry
			// no dashes: neither shape can match the ISO pattern, so the
			// time field is the last (here only) match.
			name:   "sunrise and gps fields do not shadow the time",
			body:   "Q,048,000.02,106,07:58,12:08,16:19,+50.763060:-001.540268,2026-06-01T06:00:00,+05.0,0000",
			want:   time.Date(2026, 6, 1, 6, 0, 0, 0, time.UTC),
			wantOK: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := gillObservationTime([]byte(tt.body))
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v (time %v)", ok, tt.wantOK, got)
			}
			if ok && !got.Equal(tt.want) {
				t.Fatalf("time = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGillObservationTime_LastMatchWins(t *testing.T) {
	// The operator user-information field precedes the time field in the
	// documented layout; a timestamp-shaped value there must not shadow the
	// real clock.
	body := "Q,048,000.02,106,2020-05-05T05:05:05,2026-06-01T06:00:00,+05.0,0000"
	got, ok := gillObservationTime([]byte(body))
	if !ok {
		t.Fatal("ok = false, want the last timestamp")
	}
	want := time.Date(2026, 6, 1, 6, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("time = %v, want %v", got, want)
	}
}

func TestBuildGillObservation(t *testing.T) {
	cfg := config.Station{ID: "station-gill", Type: config.StationTypeGillASCII}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	// A fresh frame: observed_at is the frame clock, raw carries the frame body.
	fresh := "Q,180,000.06,133,000.21,2026-12-10T11:59:50,+05.0,0000"
	obs, err := buildGillObservation(cfg, []byte(fresh), now)
	if err != nil {
		t.Fatalf("fresh frame: %v", err)
	}
	if obs.Provider != ProviderGillASCII || obs.SourceID != "station-gill" {
		t.Fatalf("identity = %q / %q", obs.Provider, obs.SourceID)
	}
	if !obs.ObservedAt.Equal(time.Date(2026, 12, 10, 11, 59, 50, 0, time.UTC)) {
		t.Fatalf("observed_at = %v", obs.ObservedAt)
	}
	if rawObj, ok := obs.ProviderMeta["raw"].(map[string]interface{}); !ok {
		t.Fatalf("raw = %T, want an object; the core rejects a raw string with 400 and no retry", obs.ProviderMeta["raw"])
	} else if rawObj["body"] != fresh {
		t.Fatalf("raw.body = %v, want the verbatim frame body", rawObj["body"])
	}
	if obs.ProviderMeta["api"] != gillAPIMeta {
		t.Fatalf("api = %v", obs.ProviderMeta["api"])
	}

	// No time field: the epic default skip.
	if _, err := buildGillObservation(cfg, []byte(gillBodyMetPakNoTime), now); !errors.Is(err, errGillNoObsTime) {
		t.Fatalf("no time field: err = %v, want errGillNoObsTime", err)
	}

	// Factory-default clock (2000-01-01): stale, same skip path.
	if _, err := buildGillObservation(cfg, []byte(gillBodyMetPakTime), now); !errors.Is(err, errGillClockStale) {
		t.Fatalf("factory clock: err = %v, want errGillClockStale", err)
	}

	// Broken clock two days ahead: outside the symmetric window.
	future := "Q,180,000.06,133,000.21,2026-12-12T12:00:00,+05.0,0000"
	if _, err := buildGillObservation(cfg, []byte(future), now); !errors.Is(err, errGillClockFuture) {
		t.Fatalf("future clock: err = %v, want errGillClockFuture", err)
	}
}

func TestBuildGillObservation_StationLocalClockIsNotStale(t *testing.T) {
	// A local-configured instrument (site at UTC-8) reads 8 hours behind
	// UTC. The bridge must not call that stale: only the core, which knows
	// the site timezone, can frame the wall clock.
	cfg := config.Station{ID: "station-gill", Type: config.StationTypeGillASCII}
	now := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)
	body := "Q,180,000.06,133,000.21,2026-12-10T10:00:00,+05.0,0000"
	if _, err := buildGillObservation(cfg, []byte(body), now); err != nil {
		t.Fatalf("8 h offset: err = %v, want accepted", err)
	}
}

func TestBuildGillObservation_PositiveOffsetLocalClockIsNotFuture(t *testing.T) {
	// The mirror case: a local-configured instrument at UTC+13 (New Zealand
	// in summer) reads 13 hours ahead of the bridge clock. The window must
	// be symmetric or such a station degrades on sight; the core re-frames
	// the wall clock and is the final gate.
	cfg := config.Station{ID: "station-gill", Type: config.StationTypeGillASCII}
	now := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)
	body := "Q,180,000.06,133,000.21,2026-12-11T07:00:00,+05.0,0000"
	if _, err := buildGillObservation(cfg, []byte(body), now); err != nil {
		t.Fatalf("UTC+13 local clock: err = %v, want accepted", err)
	}
}

// The core contract: provider_meta.raw must be a non-empty object
// (weather-store.php rejects a string with 400, and a 400 is not queued
// for retry). Pin the wire shape so a refactor back to a raw string fails
// CI instead of silently dropping every Gill observation in the field.
func TestGillWireRawIsObject(t *testing.T) {
	cfg := config.Station{ID: "station-gill", Type: config.StationTypeGillASCII}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	fresh := "Q,180,000.06,133,000.21,2026-12-10T11:59:50,+05.0,0000"
	obs, err := buildGillObservation(cfg, []byte(fresh), now)
	if err != nil {
		t.Fatalf("build: %v", err)
	}

	b, err := json.Marshal(weatherRequestFromObs(obs))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var wire map[string]interface{}
	if err := json.Unmarshal(b, &wire); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	meta, ok := wire["provider_meta"].(map[string]interface{})
	if !ok {
		t.Fatalf("provider_meta = %T, want object", wire["provider_meta"])
	}
	raw, ok := meta["raw"].(map[string]interface{})
	if !ok {
		t.Fatalf("wire provider_meta.raw = %T, want object (a string is a 400 at the core)", meta["raw"])
	}
	if len(raw) == 0 {
		t.Fatal("wire provider_meta.raw is empty; the core rejects empty")
	}
	if raw["body"] != fresh {
		t.Fatalf("wire raw.body = %v, want the verbatim frame body", raw["body"])
	}
}

func TestApplyGillSourceStatusDisconnectKeepsFrameError(t *testing.T) {
	// A station streams with a broken clock: the frame error is recorded,
	// then the connection drops. The connectivity event must not clobber
	// the frame error: the back-online pass clears only "gill: " errors,
	// so a clobbered frame error would make the station look healthy again
	// even though the next frame is rejected the same way.
	s := &StationStatus{
		LANOK:         true,
		Degraded:      true,
		LastPollError: errGillClockStale.Error(),
	}
	applyGillSourceStatus(s, false, "stream connection lost")
	if s.LANOK {
		t.Fatal("LANOK = true after a drop")
	}
	if !s.Degraded {
		t.Fatal("Degraded = false after a drop")
	}
	if s.LastPollError != errGillClockStale.Error() {
		t.Fatalf("LastPollError = %q, want the pending frame error to survive the drop", s.LastPollError)
	}

	// Back online: the reconnect did not fix the clock, so the frame error
	// and the degradation stay until a good delivery arrives.
	applyGillSourceStatus(s, true, "")
	if !s.LANOK {
		t.Fatal("LANOK = false after recovery")
	}
	if s.LastPollError != errGillClockStale.Error() {
		t.Fatalf("LastPollError = %q after recovery, want the frame error to stay", s.LastPollError)
	}
	if !s.Degraded {
		t.Fatal("Degraded cleared by a reconnect that delivered no good frame")
	}
}

func TestApplyGillSourceStatusDisconnectReplacesConnectivityError(t *testing.T) {
	// Connectivity errors replace each other: the newer dial failure is the
	// current one.
	s := &StationStatus{
		LANOK:         false,
		Degraded:      true,
		LastPollError: "gill: dial tcp 192.168.1.80:8023: connect: connection refused",
	}
	applyGillSourceStatus(s, false, "stream connection lost")
	if s.LastPollError != "gill: stream connection lost" {
		t.Fatalf("LastPollError = %q, want the newer connectivity error", s.LastPollError)
	}
}
