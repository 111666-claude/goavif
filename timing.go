package goavif

import (
	"fmt"
	"math"
	"math/bits"
	"time"

	"github.com/KarpelesLab/goavif/isobmff"
)

// ticksToDuration converts a sample duration expressed in ticks of
// the given timescale (ticks per second) into a time.Duration.
//
// The multiply-before-divide is done in 128 bits (math/bits.Mul64 /
// Div64) so a tick count can never overflow the intermediate product,
// and the final quotient is range-checked before being narrowed to
// int64. An unrepresentable result (or a zero timescale) is reported
// as an error rather than silently wrapping to a wrong duration.
func ticksToDuration(ticks uint64, timescale uint32) (time.Duration, error) {
	if timescale == 0 {
		return 0, fmt.Errorf("goavif: media timescale is zero")
	}
	// ns = ticks * 1e9 / timescale, computed as a 128-bit product.
	hi, lo := bits.Mul64(ticks, uint64(time.Second))
	if hi >= uint64(timescale) {
		// The quotient would not fit in 64 bits at all.
		return 0, fmt.Errorf("goavif: sample duration %d/%d overflows time.Duration", ticks, timescale)
	}
	ns, _ := bits.Div64(hi, lo, uint64(timescale))
	if ns > math.MaxInt64 {
		return 0, fmt.Errorf("goavif: sample duration %d/%d overflows time.Duration", ticks, timescale)
	}
	return time.Duration(ns), nil
}

// durationToTicks is the inverse of ticksToDuration: it converts a
// presentation delay into ticks of the given timescale, saturating
// multiplication in 128 bits and rejecting results that do not fit
// the 32-bit stts delta field. Negative delays are an error rather
// than being silently turned into a minimum one-tick frame.
func durationToTicks(d time.Duration, timescale uint32) (uint32, error) {
	if timescale == 0 {
		return 0, fmt.Errorf("goavif: media timescale is zero")
	}
	if d < 0 {
		return 0, fmt.Errorf("goavif: negative frame delay %v", d)
	}
	if d == 0 {
		return 0, nil
	}
	hi, lo := bits.Mul64(uint64(d), uint64(timescale))
	if hi >= uint64(time.Second) {
		return 0, fmt.Errorf("goavif: frame delay %v at timescale %d overflows", d, timescale)
	}
	ticks, _ := bits.Div64(hi, lo, uint64(time.Second))
	if ticks > math.MaxUint32 {
		return 0, fmt.Errorf("goavif: frame delay %v at timescale %d exceeds stts range", d, timescale)
	}
	return uint32(ticks), nil
}

// mediaTimescale returns the timescale in which the image track's
// sample durations are expressed. The media header (mdhd) of the
// image track is authoritative; the movie header (mvhd) only applies
// to movie-level timing. A media box missing mdhd, an mdhd with a
// zero timescale, or a truncated header is an error — never a silent
// fallback to a guessed timescale.
func mediaTimescale(moov *isobmff.Moov) (uint32, error) {
	if moov == nil {
		return 0, fmt.Errorf("goavif: avis container has no moov box")
	}
	ts, err := moov.MediaTimescale()
	if err != nil {
		return 0, fmt.Errorf("goavif: %w", err)
	}
	return ts, nil
}
