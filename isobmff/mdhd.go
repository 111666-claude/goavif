package isobmff

import "fmt"

// Mdhd is the media header box (§8.4.2). Its Timescale defines the
// units used by the stts sample deltas in the same track's sample
// table. It is unrelated to Mvhd.Timescale, which only applies to
// movie-level (mvhd/tkhd) durations.
type Mdhd struct {
	FullBoxHeader
	CreationTime     uint64
	ModificationTime uint64
	Timescale        uint32
	Duration         uint64
	// Language is the ISO-639-2/T packed 15-bit code.
	Language uint16
	// PreDefined is the post-language padding field.
	PreDefined uint16
}

func (*Mdhd) BoxType() FourCC { return TypeMdhd }

// ParseMdhd decodes an mdhd payload. Version 0 (32-bit creation /
// modification / duration) and version 1 (64-bit) are supported.
// Truncated payloads and unknown versions are reported as errors.
//
// A zero Timescale is preserved rather than rejected here: consumers
// that convert stts deltas must reject it themselves (every delta
// would otherwise be meaningless), but a still-image file carrying an
// unrelated moov should not fail to parse because of it.
func ParseMdhd(payload []byte) (*Mdhd, error) {
	fbh, rest, err := readFullBoxHeader(payload)
	if err != nil {
		return nil, err
	}
	c := newCursor(rest)
	m := &Mdhd{FullBoxHeader: fbh}
	switch fbh.Version {
	case 0:
		m.CreationTime = uint64(c.readU32())
		m.ModificationTime = uint64(c.readU32())
		m.Timescale = c.readU32()
		m.Duration = uint64(c.readU32())
	case 1:
		m.CreationTime = c.readU64()
		m.ModificationTime = c.readU64()
		m.Timescale = c.readU32()
		m.Duration = c.readU64()
	default:
		return nil, fmt.Errorf("%w: unsupported mdhd version %d", ErrInvalid, fbh.Version)
	}
	m.Language = c.readU16()
	m.PreDefined = c.readU16()
	if c.err != nil {
		return nil, c.err
	}
	return m, nil
}

func (m *Mdhd) MarshalPayload() ([]byte, error) {
	fbh := m.FullBoxHeader
	// Prefer version 0 unless the caller explicitly asked for version 1
	// or a field does not fit in 32 bits.
	if fbh.Version != 1 {
		if m.CreationTime > 0xffffffff || m.ModificationTime > 0xffffffff || m.Duration > 0xffffffff {
			fbh.Version = 1
		} else {
			fbh.Version = 0
		}
	}

	b := newBuilder()
	b.buf = appendFullBoxHeader(b.buf, fbh)
	if fbh.Version == 1 {
		b.writeU64(m.CreationTime)
		b.writeU64(m.ModificationTime)
		b.writeU32(m.Timescale)
		b.writeU64(m.Duration)
	} else {
		b.writeU32(uint32(m.CreationTime))
		b.writeU32(uint32(m.ModificationTime))
		b.writeU32(m.Timescale)
		b.writeU32(uint32(m.Duration))
	}
	b.writeU16(m.Language)
	b.writeU16(m.PreDefined)
	return b.bytes(), nil
}
