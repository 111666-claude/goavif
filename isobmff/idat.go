package isobmff

// Idat is the Item Data Box (ISO/IEC 14496-12 §8.11.11). It is a child of
// meta and carries raw item bytes referenced by iloc extents whose
// construction_method is 1 ([ConstructionIdat]). An iloc extent targeting
// idat is resolved at BaseOffset + extent_offset within the idat payload;
// the offset space is local to the idat box and independent of file
// offsets.
type Idat struct {
	Data []byte
}

// BoxType implements [Box].
func (*Idat) BoxType() FourCC { return TypeIdat }

// MarshalPayload implements [Box].
func (d *Idat) MarshalPayload() ([]byte, error) { return d.Data, nil }

// ParseIdat wraps the raw payload in an [Idat]. The returned slice aliases
// payload; callers that want independence should copy.
func ParseIdat(payload []byte) (*Idat, error) { return &Idat{Data: payload}, nil }
