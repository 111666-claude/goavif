package goavif

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"math"
	"testing"
	"time"

	"github.com/KarpelesLab/goavif/isobmff"
)

func mkSolidFrame(w, h int, shade uint8, tint uint8) image.Image {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			m.SetRGBA(x, y, color.RGBA{shade, shade, tint, 255})
		}
	}
	return m
}

// boxRange locates a box by a path of child box types and returns the
// absolute [start, end) of its payload within data. Each intermediate
// element must be a container box with plain child boxes (as
// moov/trak/mdia are). Sizes are honored so the walk stops at the
// correct boundary.
func boxRange(data []byte, path []string) (start, end int, ok bool) {
	start, end = 0, len(data)
	for _, want := range path {
		found := false
		for off := start; off+8 <= end; {
			size := uint64(binary.BigEndian.Uint32(data[off:]))
			typ := string(data[off+4 : off+8])
			hdrLen := uint64(8)
			switch size {
			case 1:
				if off+16 > end {
					return 0, 0, false
				}
				size = binary.BigEndian.Uint64(data[off+8:])
				hdrLen = 16
			case 0:
				size = uint64(end - off)
			}
			if size < hdrLen || uint64(off)+size > uint64(end) {
				return 0, 0, false
			}
			if typ == want {
				start, end = off+int(hdrLen), off+int(size)
				found = true
				break
			}
			off += int(size)
		}
		if !found {
			return 0, 0, false
		}
	}
	return start, end, true
}

// boxPayload returns the payload bytes of the box at path.
func boxPayload(data []byte, path []string) ([]byte, bool) {
	start, end, ok := boxRange(data, path)
	if !ok {
		return nil, false
	}
	return data[start:end], true
}

// patchTimescale rewrites the timescale field of a FullBox-style
// header (mvhd or mdhd) at the given box path. Only the timescale
// changes — durations and the stts table are left untouched.
func patchTimescale(t *testing.T, data []byte, path []string, ts uint32) []byte {
	t.Helper()
	start, end, ok := boxRange(data, path)
	if !ok {
		t.Fatalf("box path %v not found", path)
	}
	payload := data[start:end]
	if len(payload) < 12 {
		t.Fatalf("box path %v payload too short: %d", path, len(payload))
	}
	var off int
	switch payload[0] {
	case 0:
		off = 12 // fullbox(4) + creation(4) + modification(4)
	case 1:
		off = 20 // fullbox(4) + creation(8) + modification(8)
	default:
		t.Fatalf("box path %v: unexpected version %d", path, payload[0])
	}
	if len(payload) < off+4 {
		t.Fatalf("box path %v payload too short for timescale: %d", path, len(payload))
	}
	out := append([]byte(nil), data...)
	binary.BigEndian.PutUint32(out[start+off:], ts)
	return out
}

func decodeDurations(t *testing.T, data []byte) []time.Duration {
	t.Helper()
	frames, durations, err := DecodeAll(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("DecodeAll: %v", err)
	}
	if len(frames) != len(durations) {
		t.Fatalf("frame/duration count mismatch: %d vs %d", len(frames), len(durations))
	}
	return durations
}

// TestDecodeAllUsesMediaTimescaleNotMovieTimescale reproduces the
// external-muxer scenario: a two-frame AVIS whose stts deltas are 100
// and 200 at a media timescale of 1000 (100ms / 200ms), but whose
// mvhd timescale is changed to 2000. DecodeAll must keep reporting
// 100ms / 200ms because stts deltas are in media (mdhd) units.
func TestDecodeAllUsesMediaTimescaleNotMovieTimescale(t *testing.T) {
	const dim = 64
	frames := []image.Image{
		mkSolidFrame(dim, dim, 60, 40),
		mkSolidFrame(dim, dim, 180, 120),
	}
	delays := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}

	var buf bytes.Buffer
	if err := EncodeAll(&buf, frames, delays, &Options{Quality: 90}); err != nil {
		t.Fatalf("EncodeAll: %v", err)
	}
	data := buf.Bytes()

	// Sanity: the encoder writes the same timescale into mvhd and mdhd.
	mvhd, ok := boxPayload(data, []string{"moov", "mvhd"})
	if !ok {
		t.Fatal("encoded file has no moov/mvhd")
	}
	mdhd, ok := boxPayload(data, []string{"moov", "trak", "mdia", "mdhd"})
	if !ok {
		t.Fatal("encoded file has no moov/trak/mdia/mdhd")
	}
	movieTS := binary.BigEndian.Uint32(mvhd[12:])
	mediaTS := binary.BigEndian.Uint32(mdhd[12:])
	if movieTS != 1000 || mediaTS != 1000 {
		t.Fatalf("baseline timescales: mvhd=%d mdhd=%d, want 1000/1000", movieTS, mediaTS)
	}

	before := decodeDurations(t, data)
	wantDurations := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}
	for i, want := range wantDurations {
		if before[i] != want {
			t.Fatalf("baseline frame %d duration = %v, want %v", i, before[i], want)
		}
	}

	// Change ONLY mvhd's timescale, exactly like an external muxer
	// using a different movie timescale for the same media.
	patched := patchTimescale(t, data, []string{"moov", "mvhd"}, 2000)
	if got := binary.BigEndian.Uint32(mustPayload(t, patched, "moov", "mvhd")[12:]); got != 2000 {
		t.Fatalf("mvhd timescale patch = %d, want 2000", got)
	}
	// The media header must be untouched.
	if got := binary.BigEndian.Uint32(mustPayload(t, patched, "moov", "trak", "mdia", "mdhd")[12:]); got != 1000 {
		t.Fatalf("mdhd timescale changed to %d, want 1000", got)
	}

	after := decodeDurations(t, patched)
	for i, want := range wantDurations {
		if after[i] != want {
			t.Fatalf("after mvhd timescale change, frame %d duration = %v, want %v (media timescale 1000)",
				i, after[i], want)
		}
	}
}

func mustPayload(t *testing.T, data []byte, path ...string) []byte {
	t.Helper()
	p, ok := boxPayload(data, path)
	if !ok {
		t.Fatalf("box path %v not found", path)
	}
	return p
}

// TestDecodeAllRejectsZeroMediaTimescale verifies malformed input is
// reported rather than silently decoding with a guessed timescale.
func TestDecodeAllRejectsZeroMediaTimescale(t *testing.T) {
	const dim = 64
	frames := []image.Image{mkSolidFrame(dim, dim, 50, 50), mkSolidFrame(dim, dim, 150, 150)}
	var buf bytes.Buffer
	if err := EncodeAll(&buf, frames, []time.Duration{100 * time.Millisecond, 100 * time.Millisecond}, &Options{Quality: 90}); err != nil {
		t.Fatalf("EncodeAll: %v", err)
	}
	patched := patchTimescale(t, buf.Bytes(), []string{"moov", "trak", "mdia", "mdhd"}, 0)
	if _, _, err := DecodeAll(bytes.NewReader(patched)); err == nil {
		t.Fatal("DecodeAll accepted a zero media timescale")
	}
}

// emptyStbl is a minimal sample table so track selection recognizes
// the track as a media track.
func emptyStbl() *isobmff.Stbl {
	return &isobmff.Stbl{Children: []isobmff.Box{
		&isobmff.Stts{Entries: []isobmff.SttsEntry{{Count: 1, Delta: 10}}},
		&isobmff.Stsc{Entries: []isobmff.StscEntry{{FirstChunk: 1, SamplesPerChunk: 1, DescriptionIdx: 1}}},
		&isobmff.Stsz{SampleSize: 4, SampleCount: 1},
		&isobmff.Stco{Offsets: []uint32{0}},
	}}
}

// TestMediaTimescaleMultipleTracks checks that the image track's mdhd
// is used even when another track (with a different timescale) comes
// first in the moov.
func TestMediaTimescaleMultipleTracks(t *testing.T) {
	other := &isobmff.Trak{Children: []isobmff.Box{&isobmff.Mdia{Children: []isobmff.Box{
		&isobmff.Mdhd{Timescale: 48000},
		&isobmff.Hdlr{HandlerType: isobmff.FourCCOf("soun")},
		&isobmff.Minf{Children: []isobmff.Box{emptyStbl()}},
	}}}}
	img := &isobmff.Trak{Children: []isobmff.Box{&isobmff.Mdia{Children: []isobmff.Box{
		&isobmff.Mdhd{Timescale: 1000},
		&isobmff.Hdlr{HandlerType: isobmff.FourCCOf("pict")},
		&isobmff.Minf{Children: []isobmff.Box{emptyStbl()}},
	}}}}
	moov := &isobmff.Moov{Children: []isobmff.Box{&isobmff.Mvhd{Timescale: 600}, other, img}}

	ts, err := mediaTimescale(moov)
	if err != nil {
		t.Fatalf("mediaTimescale: %v", err)
	}
	if ts != 1000 {
		t.Fatalf("mediaTimescale = %d, want 1000 (image track)", ts)
	}
}

func TestMediaTimescaleMissingTrackHeader(t *testing.T) {
	moov := &isobmff.Moov{Children: []isobmff.Box{&isobmff.Mvhd{Timescale: 1000}}}
	if _, err := mediaTimescale(moov); err == nil {
		t.Fatal("expected error for moov with no image track")
	}
	if _, err := mediaTimescale(nil); err == nil {
		t.Fatal("expected error for nil moov")
	}
}

func TestTicksToDuration(t *testing.T) {
	cases := []struct {
		ticks     uint64
		timescale uint32
		want      time.Duration
	}{
		{100, 1000, 100 * time.Millisecond},
		{200, 1000, 200 * time.Millisecond},
		{90000, 90000, time.Second},
		{0, 1000, 0},
		{1, 1, time.Second},
		{3000, 1000, 3 * time.Second},
	}
	for _, tc := range cases {
		got, err := ticksToDuration(tc.ticks, tc.timescale)
		if err != nil {
			t.Errorf("ticksToDuration(%d, %d): %v", tc.ticks, tc.timescale, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ticksToDuration(%d, %d) = %v, want %v", tc.ticks, tc.timescale, got, tc.want)
		}
	}
}

func TestTicksToDurationRejectsZeroTimescale(t *testing.T) {
	if _, err := ticksToDuration(100, 0); err == nil {
		t.Fatal("expected error for zero timescale")
	}
}

func TestTicksToDurationRejectsOverflow(t *testing.T) {
	// MaxUint64 ticks at 1 tick/second cannot be represented in a
	// time.Duration; it must be an error, not a wrapped value.
	if got, err := ticksToDuration(math.MaxUint64, 1); err == nil {
		t.Fatalf("expected overflow error, got %v", got)
	}
	if got, err := ticksToDuration(math.MaxInt64, 1); err == nil {
		t.Fatalf("expected overflow error for MaxInt64 ticks, got %v", got)
	}
	// Exactly the largest representable duration must succeed.
	maxTicks := uint64(math.MaxInt64) / uint64(time.Second)
	got, err := ticksToDuration(maxTicks, 1)
	if err != nil {
		t.Fatalf("ticksToDuration(%d, 1): %v", maxTicks, err)
	}
	if got > time.Duration(math.MaxInt64) {
		t.Fatalf("duration %v exceeds MaxInt64", got)
	}
}
