package isobmff

import (
	"bytes"
	"errors"
	"testing"
)

// idatTestContainer builds a container with no mdat: a single item whose
// iloc extents (iloc v1, construction_method 1) point into a meta idat
// box. Callers customize base offset and extents.
func idatTestContainer(t *testing.T, idatPayload []byte, base uint64, extents []IlocExtent) *Container {
	t.Helper()
	iloc := &Iloc{
		FullBoxHeader:  FullBoxHeader{Version: 1},
		OffsetSize:     4,
		LengthSize:     4,
		BaseOffsetSize: 4,
		Items: []IlocItem{{
			ItemID:             1,
			ConstructionMethod: ConstructionIdat,
			DataReferenceIndex: 0,
			BaseOffset:         base,
			Extents:            extents,
		}},
	}
	meta := &Meta{
		FullBoxHeader: FullBoxHeader{Version: 0},
		Children: []Box{
			&Hdlr{HandlerType: FourCCOf("pict")},
			&Pitm{FullBoxHeader: FullBoxHeader{Version: 0}, ItemID: 1},
			iloc,
			&Idat{Data: idatPayload},
		},
	}
	return &Container{
		Ftyp: &Ftyp{
			MajorBrand:       FourCCOf("avif"),
			CompatibleBrands: []FourCC{FourCCOf("avif"), FourCCOf("mif1")},
		},
		Meta: meta,
	}
}

// TestItemDataFromIdatTwoExtents uses a five-byte idat and two extents;
// the resolved item must be [20, 30, 50], read through BaseOffset +
// extent_offset in extent order.
func TestItemDataFromIdatTwoExtents(t *testing.T) {
	idatPayload := []byte{10, 20, 30, 40, 50}
	ct := idatTestContainer(t, idatPayload, 1, []IlocExtent{
		{Offset: 0, Length: 2}, // base 1 -> idat[1:3] = 20, 30
		{Offset: 3, Length: 1}, // base 1 -> idat[4:5] = 50
	})

	got, err := ct.ItemData(1)
	if err != nil {
		t.Fatalf("ItemData: %v", err)
	}
	want := []byte{20, 30, 50}
	if !bytes.Equal(got, want) {
		t.Fatalf("ItemData = %v, want %v", got, want)
	}
}

// TestIdatRoundtripNoMdat verifies a legal container with only an idat and
// no mdat can be serialized and re-parsed, with item bytes preserved and
// no mdat box appearing in the output.
func TestIdatRoundtripNoMdat(t *testing.T) {
	idatPayload := []byte{10, 20, 30, 40, 50}
	ct := idatTestContainer(t, idatPayload, 1, []IlocExtent{
		{Offset: 0, Length: 2},
		{Offset: 3, Length: 1},
	})
	want, err := ct.ItemData(1)
	if err != nil {
		t.Fatalf("ItemData before write: %v", err)
	}

	encoded, err := ct.Encode()
	if err != nil {
		t.Fatalf("Encode without mdat: %v", err)
	}
	if bytes.Contains(encoded, TypeMdat[:]) {
		t.Fatal("output unexpectedly contains an mdat box")
	}
	if !bytes.Contains(encoded, TypeIdat[:]) {
		t.Fatal("output missing idat box")
	}

	parsed, err := ParseContainer(encoded)
	if err != nil {
		t.Fatalf("ParseContainer: %v", err)
	}
	if parsed.Mdat != nil {
		t.Fatal("parsed container unexpectedly has mdat")
	}
	if parsed.findIdat() == nil {
		t.Fatal("parsed meta has no idat box")
	}
	il := parsed.findIloc()
	if il == nil || len(il.Items) != 1 ||
		il.Items[0].ConstructionMethod != ConstructionIdat {
		t.Fatalf("iloc did not preserve idat construction: %+v", il)
	}
	got, err := parsed.ItemData(1)
	if err != nil {
		t.Fatalf("ItemData after roundtrip: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("roundtrip item = %v, want %v", got, want)
	}

	// A second serialization of the re-parsed container must stay stable
	// (idat offsets are local and must not be patched like mdat offsets).
	reEncoded, err := parsed.Encode()
	if err != nil {
		t.Fatalf("second Encode: %v", err)
	}
	reParsed, err := ParseContainer(reEncoded)
	if err != nil {
		t.Fatalf("second ParseContainer: %v", err)
	}
	got2, err := reParsed.ItemData(1)
	if err != nil {
		t.Fatalf("ItemData after second roundtrip: %v", err)
	}
	if !bytes.Equal(got2, want) {
		t.Fatalf("second roundtrip item = %v, want %v", got2, want)
	}
}

// TestIdatErrors covers every required failure mode: missing idat,
// out-of-range/truncated extents, offset wraparound and bad references.
// Each case must fail and must not return partial item bytes.
func TestIdatErrors(t *testing.T) {
	payload := []byte{10, 20, 30, 40, 50}

	tests := []struct {
		name    string
		modify  func(*Container)
		itemID  uint32
		wantErr error
	}{
		{
			name: "missing idat",
			modify: func(c *Container) {
				var kept []Box
				for _, ch := range c.Meta.Children {
					if _, ok := ch.(*Idat); !ok {
						kept = append(kept, ch)
					}
				}
				c.Meta.Children = kept
			},
			itemID:  1,
			wantErr: ErrInvalid,
		},
		{
			name: "extent runs past idat",
			modify: func(c *Container) {
				setIdatExtents(c, []IlocExtent{{Offset: 0, Length: 6}})
			},
			itemID:  1,
			wantErr: ErrInvalid,
		},
		{
			name: "second extent truncated",
			modify: func(c *Container) {
				setIdatExtents(c, []IlocExtent{
					{Offset: 0, Length: 2},
					{Offset: 4, Length: 5},
				})
			},
			itemID:  1,
			wantErr: ErrInvalid,
		},
		{
			name: "base offset plus extent offset wraps",
			modify: func(c *Container) {
				setIdatBase(c, ^uint64(0)-1)
				setIdatExtents(c, []IlocExtent{{Offset: 5, Length: 1}})
			},
			itemID:  1,
			wantErr: ErrInvalid,
		},
		{
			name: "extent end wraps",
			modify: func(c *Container) {
				setIdatBase(c, 0)
				setIdatExtents(c, []IlocExtent{{Offset: 0, Length: ^uint64(0)}})
			},
			itemID:  1,
			wantErr: ErrInvalid,
		},
		{
			name:    "item not referenced by iloc",
			modify:  func(c *Container) {},
			itemID:  99,
			wantErr: ErrInvalid,
		},
		{
			name: "nonzero data reference index",
			modify: func(c *Container) {
				il := c.findIloc()
				il.Items[0].DataReferenceIndex = 1
			},
			itemID:  1,
			wantErr: ErrInvalid,
		},
		{
			name: "item-relative construction unsupported",
			modify: func(c *Container) {
				il := c.findIloc()
				il.Items[0].ConstructionMethod = ConstructionItem
			},
			itemID:  1,
			wantErr: ErrUnsupportedConstruction,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ct := idatTestContainer(t, payload, 1, []IlocExtent{
				{Offset: 0, Length: 2},
				{Offset: 3, Length: 1},
			})
			tc.modify(ct)
			got, err := ct.ItemData(tc.itemID)
			if err == nil {
				t.Fatalf("expected error, got item %v", got)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want wrapping %v", err, tc.wantErr)
			}
			if got != nil {
				t.Fatalf("error case returned partial data: %v", got)
			}
		})
	}
}

// TestWriteToFailsWhenMdatMissingForFileOffsetItem ensures an idat-less
// container cannot be written when an item still uses method 0.
func TestWriteToFailsWhenMdatMissingForFileOffsetItem(t *testing.T) {
	ct := idatTestContainer(t, []byte{1, 2, 3}, 0, []IlocExtent{{Offset: 0, Length: 3}})
	il := ct.findIloc()
	il.Items[0].ConstructionMethod = ConstructionFileOffset
	var buf bytes.Buffer
	if _, err := ct.WriteTo(&buf); !errors.Is(err, ErrInvalid) {
		t.Fatalf("WriteTo error = %v, want ErrInvalid", err)
	}
}

// TestMixedContainerIdatAndMdat verifies method 0 extents keep using the
// mdat while method 1 extents resolve against idat in one container.
func TestMixedContainerIdatAndMdat(t *testing.T) {
	mdatPayload := []byte{0xDE, 0xAD, 0xBE, 0xEF}
	idatPayload := []byte{10, 20, 30, 40, 50}
	iloc := &Iloc{
		FullBoxHeader:  FullBoxHeader{Version: 1},
		OffsetSize:     4,
		LengthSize:     4,
		BaseOffsetSize: 0,
		Items: []IlocItem{
			{
				ItemID:             1,
				ConstructionMethod: ConstructionIdat,
				Extents: []IlocExtent{
					{Offset: 1, Length: 2}, // idat[1:3] = 20, 30
					{Offset: 4, Length: 1}, // idat[4:5] = 50
				},
			},
			{
				ItemID:             2,
				ConstructionMethod: ConstructionFileOffset,
				// Placeholder mdat-relative offset; WriteTo patches it.
				Extents: []IlocExtent{{Offset: 0, Length: uint64(len(mdatPayload))}},
			},
		},
	}
	ct := &Container{
		Ftyp: &Ftyp{MajorBrand: FourCCOf("avif"), CompatibleBrands: []FourCC{FourCCOf("avif")}},
		Meta: &Meta{
			FullBoxHeader: FullBoxHeader{Version: 0},
			Children:      []Box{iloc, &Idat{Data: idatPayload}},
		},
		Mdat: &Mdat{Data: mdatPayload},
	}

	encoded, err := ct.Encode()
	if err != nil {
		t.Fatalf("Encode mixed container: %v", err)
	}
	parsed, err := ParseContainer(encoded)
	if err != nil {
		t.Fatalf("ParseContainer: %v", err)
	}
	idatItem, err := parsed.ItemData(1)
	if err != nil {
		t.Fatalf("idat ItemData: %v", err)
	}
	if !bytes.Equal(idatItem, []byte{20, 30, 50}) {
		t.Fatalf("idat item = %v, want [20 30 50]", idatItem)
	}
	mdatItem, err := parsed.ItemData(2)
	if err != nil {
		t.Fatalf("mdat ItemData: %v", err)
	}
	if !bytes.Equal(mdatItem, mdatPayload) {
		t.Fatalf("mdat item = %x, want %x", mdatItem, mdatPayload)
	}
}

func setIdatExtents(c *Container, extents []IlocExtent) {
	il := c.findIloc()
	il.Items[0].Extents = extents
}

func setIdatBase(c *Container, base uint64) {
	il := c.findIloc()
	il.Items[0].BaseOffset = base
}
