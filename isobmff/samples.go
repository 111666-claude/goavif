package isobmff

import "fmt"

// Sample describes one encoded image frame within an AVIF image
// sequence. Offset is absolute within the source file; Size is the
// frame's byte length; Duration is its presentation time delta in
// the image track's media timescale (see Moov.MediaTimescale, i.e.
// mdhd, not mvhd); IsSync marks sync samples (keyframes that can be
// decoded standalone). When stss is absent every sample is a sync
// sample.
type Sample struct {
	Offset   uint64
	Size     uint32
	Duration uint32
	IsSync   bool
}

// SampleTable walks the stts / stsc / stsz / stco+co64 trio under an
// Stbl and returns a flat list of per-sample (offset, size, duration)
// records. Only one track's worth of samples is resolved — AVIF
// sequences contain a single image track.
//
// Returns an error when the expected boxes are missing or malformed.
func (s *Stbl) SampleTable() ([]Sample, error) {
	var (
		stts *Stts
		stsc *Stsc
		stsz *Stsz
		stco *Stco
		co64 *Co64
		stss *Stss
	)
	for _, ch := range s.Children {
		switch b := ch.(type) {
		case *Stts:
			stts = b
		case *Stsc:
			stsc = b
		case *Stsz:
			stsz = b
		case *Stco:
			stco = b
		case *Co64:
			co64 = b
		case *Stss:
			stss = b
		}
	}
	if stts == nil {
		return nil, fmt.Errorf("%w: stbl missing stts", ErrInvalid)
	}
	if stsc == nil {
		return nil, fmt.Errorf("%w: stbl missing stsc", ErrInvalid)
	}
	if stsz == nil {
		return nil, fmt.Errorf("%w: stbl missing stsz", ErrInvalid)
	}
	chunkCount := 0
	chunkOffset := func(i int) uint64 {
		if stco != nil {
			return uint64(stco.Offsets[i])
		}
		return co64.Offsets[i]
	}
	switch {
	case stco != nil:
		chunkCount = len(stco.Offsets)
	case co64 != nil:
		chunkCount = len(co64.Offsets)
	default:
		return nil, fmt.Errorf("%w: stbl missing stco/co64", ErrInvalid)
	}

	// Expand stsc into a per-chunk samples-per-chunk slice.
	perChunk := make([]uint32, chunkCount)
	descIdx := make([]uint32, chunkCount)
	for i, e := range stsc.Entries {
		start := int(e.FirstChunk) - 1 // 1-based in the box, 0-based here
		end := chunkCount
		if i+1 < len(stsc.Entries) {
			end = int(stsc.Entries[i+1].FirstChunk) - 1
		}
		if start < 0 || end > chunkCount || start > end {
			return nil, fmt.Errorf("%w: stsc entry %d out of range", ErrInvalid, i)
		}
		for c := start; c < end; c++ {
			perChunk[c] = e.SamplesPerChunk
			descIdx[c] = e.DescriptionIdx
		}
	}

	deltas, err := stts.SampleDeltas()
	if err != nil {
		return nil, err
	}
	sampleCount := uint64(0)
	for _, n := range perChunk {
		sampleCount += uint64(n)
	}
	// The three tables must agree on the sample count. A mismatch
	// would otherwise leave samples with a zero (stts shorter) or
	// truncated (stts longer) duration, silently producing wrong
	// presentation timing.
	if uint64(stsz.SampleCount) != sampleCount {
		return nil, fmt.Errorf("%w: stsz sample count %d != %d samples from stsc",
			ErrInvalid, stsz.SampleCount, sampleCount)
	}
	if uint64(len(deltas)) != sampleCount {
		return nil, fmt.Errorf("%w: stts covers %d samples but %d present",
			ErrInvalid, len(deltas), sampleCount)
	}
	var out []Sample
	sampleIdx := uint32(0) // 0-based
	for c := 0; c < chunkCount; c++ {
		off := chunkOffset(c)
		for i := uint32(0); i < perChunk[c]; i++ {
			size := stsz.SizeOf(sampleIdx + 1)
			out = append(out, Sample{
				Offset:   off,
				Size:     size,
				Duration: deltas[sampleIdx],
				IsSync:   stss.IsSync(sampleIdx + 1),
			})
			off += uint64(size)
			sampleIdx++
		}
	}
	return out, nil
}

// ImageTrackStbl returns the Stbl of the first video/image track in
// the Moov, or nil if not present. The chosen track is the same one
// MediaTimescale uses, so the sample durations and the timescale that
// interprets them always come from one track.
func (m *Moov) ImageTrackStbl() *Stbl {
	trak := m.ImageTrack()
	if trak == nil {
		return nil
	}
	md := trak.Mdia()
	if md == nil {
		return nil
	}
	mf := md.Minf()
	if mf == nil {
		return nil
	}
	return mf.Stbl()
}

// ImageTrack returns the image (video or picture) track of the Moov,
// or nil when no suitable track exists. A track qualifies when its
// mdia/hdlr handler type is "pict" or "vide". Tracks without an hdlr
// are accepted as a fallback for files produced without one, but only
// after every handler-tagged candidate has been considered.
func (m *Moov) ImageTrack() *Trak {
	if m == nil {
		return nil
	}
	var untagged *Trak
	for _, ch := range m.Children {
		trak, ok := ch.(*Trak)
		if !ok {
			continue
		}
		md := trak.Mdia()
		if md == nil || md.Minf() == nil || md.Minf().Stbl() == nil {
			continue
		}
		if h := md.Hdlr(); h != nil {
			if h.HandlerType.Equal("pict") || h.HandlerType.Equal("vide") {
				return trak
			}
			continue
		}
		if untagged == nil {
			untagged = trak
		}
	}
	return untagged
}

// MediaTimescale returns the timescale that the image track's stts
// sample deltas are expressed in: the Timescale field of the image
// track's mdhd box. The movie header's timescale is deliberately not
// used — external muxers may write an mvhd timescale unrelated to the
// media timescale, and using it would make animation speeds wrong.
//
// A missing mdhd, a zero timescale, or a truncated/malformed mdhd is
// reported as an error rather than replaced by a guessed value.
func (m *Moov) MediaTimescale() (uint32, error) {
	return m.imageTrackTimescale()
}

func (m *Moov) imageTrackTimescale() (uint32, error) {
	if m == nil {
		return 0, fmt.Errorf("%w: no moov", ErrInvalid)
	}
	trak := m.ImageTrack()
	if trak == nil {
		return 0, fmt.Errorf("%w: no image track", ErrInvalid)
	}
	if mdhd := trak.Mdhd(); mdhd != nil {
		if mdhd.Timescale == 0 {
			return 0, fmt.Errorf("%w: image track mdhd has zero timescale", ErrInvalid)
		}
		return mdhd.Timescale, nil
	}
	// The moov may have been assembled by hand without going through
	// ParseMoov, leaving mdhd as a RawBox. Parse it if present.
	if ts, ok, err := rawMdhdTimescale(trak); err != nil {
		return 0, err
	} else if ok {
		return ts, nil
	}
	return 0, fmt.Errorf("%w: image track missing mdhd", ErrInvalid)
}

// rawMdhdTimescale parses an mdhd still represented as a RawBox (e.g.
// when the Moov was assembled by hand rather than via ParseMoov).
func rawMdhdTimescale(trak *Trak) (uint32, bool, error) {
	md := trak.Mdia()
	if md == nil {
		return 0, false, nil
	}
	for _, ch := range md.Children {
		rb, ok := ch.(*RawBox)
		if !ok || rb.Type != TypeMdhd {
			continue
		}
		mdhd, err := ParseMdhd(rb.Payload)
		if err != nil {
			return 0, false, err
		}
		if mdhd.Timescale == 0 {
			return 0, false, fmt.Errorf("%w: image track mdhd has zero timescale", ErrInvalid)
		}
		return mdhd.Timescale, true, nil
	}
	return 0, false, nil
}
