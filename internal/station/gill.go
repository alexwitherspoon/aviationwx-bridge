package station

import (
	"encoding/hex"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/alexwitherspoon/aviationwx-bridge/internal/config"
)

const gillAPIMeta = "gill_ascii_v1"

// Gill ASCII framing (MaxiMet and MetPak manuals): STX (0x02), body, ETX
// (0x03), then a two-digit hex XOR checksum of the body bytes. The line
// terminator (CRLF by default, configurable on the instrument) follows the
// checksum and is not part of the frame.
const (
	gillSTX = 0x02
	gillETX = 0x03
)

// gillMaxFrame bounds a single framed body. The largest documented full data
// string (a GPS-equipped MaxiMet) is well under 300 bytes; the cap discards
// a stream that lost its framing instead of accumulating it without bound.
const gillMaxFrame = 4 << 10

// gillStaleFrameWindow is how old a frame's System Date and Time may be
// before the bridge treats the station clock as unset or unsynced. It must
// exceed the largest site-timezone offset (14 h) so a local-configured clock
// can never read stale, and it sits far above the core's 15-minute station
// clock tolerance, so a frame that passes here is still fresh when the core
// frames it. A factory-default Gill clock reads 2000-01-01 and lands here.
const gillStaleFrameWindow = 24 * time.Hour

// gillFutureSkew mirrors the core's BRIDGE_WEATHER_FUTURE_SKEW_SECONDS: a
// frame time that far ahead of the bridge clock is a broken clock, not a
// skew, and the core's store rejects it at POST time anyway.
const gillFutureSkew = 60 * time.Second

// errGillNoObsTime marks a Gill frame with no System Date and Time field
// (for example a MetPak report configured without one). The POST is skipped
// and the station degraded: the epic default for a missing observation time.
var errGillNoObsTime = errors.New("gill frame has no observation time")

// errGillClockStale marks a frame whose System Date and Time is older than
// gillStaleFrameWindow: the station clock is unset (factory default) or has
// stopped. Same skip-and-degrade path as errGillNoObsTime, with a message
// that tells the operator which knob to turn.
var errGillClockStale = errors.New("gill frame time is stale; station clock is unset or not synced")

// errGillClockFuture marks a frame whose System Date and Time is more than
// gillFutureSkew ahead of the bridge clock.
var errGillClockFuture = errors.New("gill frame time is in the future; check the station clock")

// gillTimeRe matches the ISO System Date and Time field of the Gill ASCII
// full data string: 2018-01-16T09:29:31.1 (fractional seconds optional).
var gillTimeRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?`)

type gillFrameState int

const (
	gillOutside gillFrameState = iota
	gillBody
	gillChecksum
)

// gillFrameReader assembles complete frames from a continuous byte stream.
// It is frame-oriented, not line-oriented: the instrument's line terminator
// is configurable, so newlines are never load-bearing. Bytes that cannot
// belong to a well-formed frame (stray data outside a frame, an overlong
// body, a bad checksum) are dropped and the reader resynchronizes on the
// next STX.
type gillFrameReader struct {
	state    gillFrameState
	body     []byte
	checksum []byte
	dropped  int
}

// feed absorbs stream bytes and returns the complete, checksum-verified
// frame bodies found in them.
func (r *gillFrameReader) feed(data []byte) [][]byte {
	var frames [][]byte
	for _, b := range data {
		switch r.state {
		case gillOutside:
			if b == gillSTX {
				r.state = gillBody
				r.body = r.body[:0]
			}
		case gillBody:
			switch {
			case b == gillETX:
				r.state = gillChecksum
				r.checksum = r.checksum[:0]
			case b == gillSTX:
				// A new STX before an ETX: the previous body was truncated.
				// Count the loss and resynchronize on this frame. A bodyless
				// STX (back-to-back STX) is not data loss.
				if len(r.body) > 0 {
					r.dropped++
				}
				r.body = r.body[:0]
			default:
				r.body = append(r.body, b)
				if len(r.body) >= gillMaxFrame {
					r.drop()
				}
			}
		case gillChecksum:
			if isGillHexDigit(b) {
				r.checksum = append(r.checksum, b)
				if len(r.checksum) == 2 {
					if gillChecksumOK(r.body, r.checksum) {
						frames = append(frames, append([]byte(nil), r.body...))
					} else {
						r.drop()
					}
					r.state = gillOutside
					r.body = r.body[:0]
				}
			} else {
				// A non-hex byte where the checksum must be: the body's
				// checksum never arrived, so the body is lost.
				r.dropped++
				r.state = gillOutside
				r.body = r.body[:0]
			}
		}
	}
	return frames
}

// takeDropped returns and resets the count of frames dropped for framing
// loss, so the owning source can log it at a bounded rate.
func (r *gillFrameReader) takeDropped() int {
	d := r.dropped
	r.dropped = 0
	return d
}

func (r *gillFrameReader) drop() {
	r.state = gillOutside
	r.body = r.body[:0]
	r.dropped++
}

func isGillHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

// gillChecksumOK reports whether checksum (two ASCII hex digits, either
// case) equals the XOR of every body byte.
func gillChecksumOK(body, checksum []byte) bool {
	var sum byte
	for _, b := range body {
		sum ^= b
	}
	got, err := hex.DecodeString(strings.ToUpper(string(checksum)))
	if err != nil || len(got) != 1 {
		return false
	}
	return got[0] == sum
}

// gillObservationTime extracts the frame's System Date and Time as a naive
// wall clock labeled UTC (the WeatherLinkIP GETTIME precedent; the core
// re-frames it against the site timezone with its station clock toolkit).
// The match is the last ISO timestamp in the frame: in every documented
// layout the time field sits near the end, ahead only of the numeric
// supply-voltage and status fields, while the operator user-information
// field can sit before it.
func gillObservationTime(body []byte) (time.Time, bool) {
	matches := gillTimeRe.FindAllIndex(body, -1)
	if len(matches) == 0 {
		return time.Time{}, false
	}
	m := matches[len(matches)-1]
	ts := string(body[m[0]:m[1]])
	layout := "2006-01-02T15:04:05"
	if strings.Contains(ts, ".") {
		layout += ".999999999"
	}
	t, err := time.ParseInLocation(layout, ts, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// buildGillObservation maps a checksum-verified Gill ASCII frame body into
// an Observation. observed_at is the frame's System Date and Time, never the
// bridge clock. Frames with no usable time (missing field, factory-default
// or stopped clock, future clock) are rejected rather than posted: a wrong
// time is worse than a gap, and the core would reject them anyway.
func buildGillObservation(cfg config.Station, body []byte, now time.Time) (*Observation, error) {
	ts, ok := gillObservationTime(body)
	if !ok {
		return nil, errGillNoObsTime
	}
	age := now.Sub(ts)
	if age > gillStaleFrameWindow {
		return nil, errGillClockStale
	}
	if age < -gillFutureSkew {
		return nil, errGillClockFuture
	}
	return &Observation{
		SourceID:   cfg.ID,
		Provider:   ProviderGillASCII,
		ObservedAt: ts,
		ProviderMeta: map[string]interface{}{
			"api": gillAPIMeta,
			"raw": string(body),
		},
	}, nil
}
