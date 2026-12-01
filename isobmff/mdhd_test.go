package isobmff

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// mdhdPayload builds an mdhd payload directly, bypassing Mdhd's
// marshaler so tests can produce malformed inputs (zero timescale,
// truncated tails, odd versions).
func mdhdPayload(version uint8, timescale uint32, duration uint64) []byte {
	var b bytes.Buffer
	b.WriteByte(version)
	b.Write([]byte{0, 0, 0}) // flags
	if version == 1 {
		binary.Write(&b, binary.BigEndian, uint64(0)) // creation
		binary.Write(&b, binary.BigEndian, uint64(0)) // modification
		binary.Write(&b, binary.BigEndian, timescale)
		binary.Write(&b, binary.BigEndian, duration)
	} else {
		binary.Write(&b, binary.BigEndian, uint32(0))
		binary.Write(&b, binary.BigEndian, uint32(0))
		binary.Write(&b, binary.BigEndian, timescale)
		binary.Write(&b, binary.BigEndian, uint32(duration))
	}
	binary.Write(&b, binary.BigEndian, uint16(0x55C4)) // und
	binary.Write(&b, binary.BigEndian, uint16(0))
	return b.Bytes()
}

func TestParseMdhdVersions(t *testing.T) {
	cases := []struct {
		name      string
		version   uint8
		timescale uint32
		duration  uint64
	}{
		{"v0", 0, 1000, 300},
		{"v1", 1, 90000, 1 << 33},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := ParseMdhd(mdhdPayload(tc.version, tc.timescale, tc.duration))
			if err != nil {
				t.Fatalf("ParseMdhd: %v", err)
			}
			if m.Version != tc.version {
				t.Errorf("version = %d, want %d", m.Version, tc.version)
			}
			if m.Timescale != tc.timescale {
				t.Errorf("timescale = %d, want %d", m.Timescale, tc.timescale)
			}
			if m.Duration != tc.duration {
				t.Errorf("duration = %d, want %d", m.Duration, tc.duration)
			}
		})
	}
}

func TestParseMdhdTruncated(t *testing.T) {
	full := mdhdPayload(0, 1000, 300)
	for _, n := range []int{0, 3, 4, 8, 12, len(full) - 1} {
		if _, err := ParseMdhd(full[:n]); err == nil {
			t.Errorf("ParseMdhd(%d bytes) succeeded, want error", n)
		}
	}
}

func TestParseMdhdUnknownVersion(t *testing.T) {
	if _, err := ParseMdhd(mdhdPayload(2, 1000, 300)); err == nil {
		t.Fatal("expected error for mdhd version 2")
	}
}

func TestParseMdhdZeroTimescaleStillParses(t *testing.T) {
	// A zero timescale is syntactically valid; the sequence decoder
	// rejects it when converting durations. Parsing it must not fail
	// so unrelated still-image files with a moov are unaffected.
	m, err := ParseMdhd(mdhdPayload(0, 0, 0))
	if err != nil {
		t.Fatalf("ParseMdhd zero timescale: %v", err)
	}
	if m.Timescale != 0 {
		t.Fatalf("timescale = %d, want 0", m.Timescale)
	}
}

func TestMdhdMarshalRoundTrip(t *testing.T) {
	for _, m := range []*Mdhd{
		{Timescale: 1000, Duration: 300, Language: 0x55C4},
		{Timescale: 90000, Duration: 1 << 33, Language: 0x55C4},
	} {
		payload, err := m.MarshalPayload()
		if err != nil {
			t.Fatalf("MarshalPayload: %v", err)
		}
		got, err := ParseMdhd(payload)
		if err != nil {
			t.Fatalf("ParseMdhd: %v", err)
		}
		if got.Timescale != m.Timescale || got.Duration != m.Duration {
			t.Errorf("round trip = %d/%d, want %d/%d",
				got.Timescale, got.Duration, m.Timescale, m.Duration)
		}
	}
}

// makeTrack builds a trak with mdia(mdhd, hdlr, minf(stbl)) and one
// sample in the stbl so ImageTrack selection has something to find.
func makeTrack(handler FourCC, timescale uint32) *Trak {
	stts := &Stts{Entries: []SttsEntry{{Count: 1, Delta: 10}}}
	stsc := &Stsc{Entries: []StscEntry{{FirstChunk: 1, SamplesPerChunk: 1, DescriptionIdx: 1}}}
	stsz := &Stsz{SampleSize: 4, SampleCount: 1}
	stco := &Stco{Offsets: []uint32{0}}
	stbl := &Stbl{Children: []Box{stts, stsc, stsz, stco}}
	minf := &Minf{Children: []Box{stbl}}
	mdhd := &Mdhd{Timescale: timescale}
	hdlr := &Hdlr{HandlerType: handler}
	mdia := &Mdia{Children: []Box{mdhd, hdlr, minf}}
	return &Trak{Children: []Box{mdia}}
}

func TestMediaTimescaleUsesImageTrack(t *testing.T) {
	// Two tracks: a non-image track first (with a very different
	// timescale) and the image track second. The image track's mdhd
	// must win — both for the timescale and the sample table.
	moov := &Moov{Children: []Box{
		&Mvhd{Timescale: 600},
		makeTrack(FourCCOf("soun"), 48000),
		makeTrack(FourCCOf("pict"), 24000),
	}}
	ts, err := moov.MediaTimescale()
	if err != nil {
		t.Fatalf("MediaTimescale: %v", err)
	}
	if ts != 24000 {
		t.Fatalf("MediaTimescale = %d, want 24000 (image track mdhd)", ts)
	}
	stbl := moov.ImageTrackStbl()
	if stbl == nil || stbl != moov.Children[2].(*Trak).Mdia().Minf().Stbl() {
		t.Fatal("ImageTrackStbl did not select the image track")
	}
}

func TestMediaTimescaleIgnoresMvhd(t *testing.T) {
	// mvhd deliberately disagrees with mdhd: stts deltas are in mdhd
	// units, so the media timescale must be returned.
	moov := &Moov{Children: []Box{
		&Mvhd{Timescale: 2000},
		makeTrack(FourCCOf("pict"), 1000),
	}}
	ts, err := moov.MediaTimescale()
	if err != nil {
		t.Fatalf("MediaTimescale: %v", err)
	}
	if ts != 1000 {
		t.Fatalf("MediaTimescale = %d, want 1000 (mdhd, not mvhd)", ts)
	}
}

func TestMediaTimescaleZeroRejected(t *testing.T) {
	moov := &Moov{Children: []Box{
		&Mvhd{Timescale: 1000},
		makeTrack(FourCCOf("pict"), 0),
	}}
	if ts, err := moov.MediaTimescale(); err == nil {
		t.Fatalf("MediaTimescale = %d, want error for zero mdhd timescale", ts)
	}
}

func TestMediaTimescaleMissingMdhdRejected(t *testing.T) {
	stts := &Stts{Entries: []SttsEntry{{Count: 1, Delta: 10}}}
	stsc := &Stsc{Entries: []StscEntry{{FirstChunk: 1, SamplesPerChunk: 1, DescriptionIdx: 1}}}
	stsz := &Stsz{SampleSize: 4, SampleCount: 1}
	stco := &Stco{Offsets: []uint32{0}}
	stbl := &Stbl{Children: []Box{stts, stsc, stsz, stco}}
	mdia := &Mdia{Children: []Box{&Hdlr{HandlerType: FourCCOf("pict")}, &Minf{Children: []Box{stbl}}}}
	moov := &Moov{Children: []Box{&Mvhd{Timescale: 1000}, &Trak{Children: []Box{mdia}}}}
	if ts, err := moov.MediaTimescale(); err == nil {
		t.Fatalf("MediaTimescale = %d, want error when image track has no mdhd", ts)
	}
}

func TestMediaTimescaleTruncatedRawMdhdRejected(t *testing.T) {
	// Simulates a hand-assembled moov where mdhd is still a RawBox
	// and its payload is short.
	stts := &Stts{Entries: []SttsEntry{{Count: 1, Delta: 10}}}
	stsc := &Stsc{Entries: []StscEntry{{FirstChunk: 1, SamplesPerChunk: 1, DescriptionIdx: 1}}}
	stsz := &Stsz{SampleSize: 4, SampleCount: 1}
	stco := &Stco{Offsets: []uint32{0}}
	stbl := &Stbl{Children: []Box{stts, stsc, stsz, stco}}
	mdia := &Mdia{Children: []Box{
		&RawBox{Type: TypeMdhd, Payload: []byte{0, 0, 0, 0, 0, 0}},
		&Hdlr{HandlerType: FourCCOf("pict")},
		&Minf{Children: []Box{stbl}},
	}}
	moov := &Moov{Children: []Box{&Mvhd{Timescale: 1000}, &Trak{Children: []Box{mdia}}}}
	if ts, err := moov.MediaTimescale(); err == nil {
		t.Fatalf("MediaTimescale = %d, want error for truncated mdhd", ts)
	}
}

func TestSampleTableRejectsCountMismatch(t *testing.T) {
	// stts covers 1 sample but stsz declares 2: one frame would get a
	// silent zero duration, so the table must be rejected.
	stts := &Stts{Entries: []SttsEntry{{Count: 1, Delta: 10}}}
	stsc := &Stsc{Entries: []StscEntry{{FirstChunk: 1, SamplesPerChunk: 2, DescriptionIdx: 1}}}
	stsz := &Stsz{SampleSize: 4, SampleCount: 2}
	stco := &Stco{Offsets: []uint32{0}}
	stbl := &Stbl{Children: []Box{stts, stsc, stsz, stco}}
	if _, err := stbl.SampleTable(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid, got %v", err)
	}
}

func TestSampleTableRejectsStszMismatch(t *testing.T) {
	stts := &Stts{Entries: []SttsEntry{{Count: 2, Delta: 10}}}
	stsc := &Stsc{Entries: []StscEntry{{FirstChunk: 1, SamplesPerChunk: 2, DescriptionIdx: 1}}}
	stsz := &Stsz{SampleSize: 4, SampleCount: 3}
	stco := &Stco{Offsets: []uint32{0}}
	stbl := &Stbl{Children: []Box{stts, stsc, stsz, stco}}
	if _, err := stbl.SampleTable(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected ErrInvalid, got %v", err)
	}
}
