package isobmff

import "testing"

// thumbTestContainer builds a minimal meta with the given iinf entries,
// iref entries and one ispe property per (id → w×h) mapping.
func thumbTestContainer(entries []*Infe, irefEntries []IrefEntry, dims map[uint32][2]uint32) *Container {
	var props []Box
	ipmaEntries := make([]IpmaEntry, 0, len(dims))
	idx := uint16(1)
	// Stable order: iterate the iinf entries so property indices are
	// deterministic regardless of map iteration.
	for _, inf := range entries {
		d, ok := dims[inf.ItemID]
		if !ok {
			ipmaEntries = append(ipmaEntries, IpmaEntry{ItemID: inf.ItemID})
			continue
		}
		props = append(props, &Ispe{Width: d[0], Height: d[1]})
		ipmaEntries = append(ipmaEntries, IpmaEntry{
			ItemID:       inf.ItemID,
			Associations: []IpmaAssoc{{PropertyIndex: idx}},
		})
		idx++
	}
	children := []Box{
		&Iinf{Entries: entries},
		&Iprp{
			Ipco: &Ipco{Properties: props},
			Ipma: []*Ipma{{Entries: ipmaEntries}},
		},
	}
	if len(irefEntries) > 0 {
		children = append(children, &Iref{Entries: irefEntries})
	}
	return &Container{Meta: &Meta{Children: children}}
}

func TestFindThumbnailItemIDsOnlyThmbFromPrimary(t *testing.T) {
	entries := []*Infe{
		{ItemID: 1, ItemType: FourCCOf("av01")},
		{ItemID: 2, ItemType: FourCCOf("av01")},
		{ItemID: 3, ItemType: FourCCOf("av01")},
		{ItemID: 4, ItemType: FourCCOf("av01")},
	}
	ct := thumbTestContainer(entries, []IrefEntry{
		// Valid thumbnail edges from primary 1.
		{Type: TypeThmb, FromID: 1, ToIDs: []uint32{3, 2}},
		// Wrong kind: auxl / dimg / cdsc must be ignored.
		{Type: TypeAuxl, FromID: 4, ToIDs: []uint32{1}},
		{Type: TypeDimg, FromID: 1, ToIDs: []uint32{4}},
		{Type: TypeCdsc, FromID: 1, ToIDs: []uint32{2}},
		// thmb on a different source item must not leak in.
		{Type: TypeThmb, FromID: 2, ToIDs: []uint32{4}},
	}, nil)

	got := ct.FindThumbnailItemIDs(1)
	// Sorted ascending and deduplicated: 2 then 3.
	want := []uint32{2, 3}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestFindThumbnailItemIDsDropsInvalidTargets(t *testing.T) {
	entries := []*Infe{
		{ItemID: 1, ItemType: FourCCOf("av01")},
		{ItemID: 2, ItemType: FourCCOf("av01")},
	}
	ct := thumbTestContainer(entries, []IrefEntry{
		// 7 is unknown to iinf (dangling), 0 is invalid, 1 is a
		// self-loop; only 2 survives.
		{Type: TypeThmb, FromID: 1, ToIDs: []uint32{7, 0, 1, 2, 2}},
	}, nil)
	got := ct.FindThumbnailItemIDs(1)
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("got %v, want [2]", got)
	}
}

func TestFindThumbnailItemIDsNoReference(t *testing.T) {
	entries := []*Infe{{ItemID: 1, ItemType: FourCCOf("av01")}}
	ct := thumbTestContainer(entries, nil, nil)
	if got := ct.FindThumbnailItemIDs(1); got != nil {
		t.Fatalf("want nil without iref, got %v", got)
	}
	// Unknown primary also yields nil.
	if got := ct.FindThumbnailItemIDs(99); got != nil {
		t.Fatalf("want nil for unknown primary, got %v", got)
	}
}

func TestItemSpatialExtents(t *testing.T) {
	entries := []*Infe{
		{ItemID: 1, ItemType: FourCCOf("av01")},
		{ItemID: 2, ItemType: FourCCOf("av01")},
	}
	ct := thumbTestContainer(entries, nil, map[uint32][2]uint32{
		1: {16, 16},
		2: {8, 4},
	})
	w, h, ok := ct.ItemSpatialExtents(1)
	if !ok || w != 16 || h != 16 {
		t.Fatalf("item 1 = %dx%d ok=%v, want 16x16", w, h, ok)
	}
	w, h, ok = ct.ItemSpatialExtents(2)
	if !ok || w != 8 || h != 4 {
		t.Fatalf("item 2 = %dx%d ok=%v, want 8x4", w, h, ok)
	}
	// Item absent from ipma → ok=false rather than a zero dimension
	// that callers might mistake for a real thumbnail.
	if _, _, ok := ct.ItemSpatialExtents(42); ok {
		t.Fatal("unknown item must report ok=false")
	}
}

func TestItemSpatialExtentsIgnoresOutOfRangeIndex(t *testing.T) {
	// ipma points at a property index beyond ipco; the helper must skip
	// it instead of panicking.
	ct := &Container{Meta: &Meta{Children: []Box{
		&Iprp{
			Ipco: &Ipco{Properties: []Box{&Ispe{Width: 4, Height: 4}}},
			Ipma: []*Ipma{{Entries: []IpmaEntry{{
				ItemID:       1,
				Associations: []IpmaAssoc{{PropertyIndex: 9}},
			}}}},
		},
	}}}
	if _, _, ok := ct.ItemSpatialExtents(1); ok {
		t.Fatal("out-of-range property index must yield ok=false")
	}
}
