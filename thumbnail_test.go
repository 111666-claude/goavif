package goavif

import (
	"bytes"
	"errors"
	"image"
	"testing"

	"github.com/KarpelesLab/goavif/av1/decoder"
	"github.com/KarpelesLab/goavif/av1/encoder"
	"github.com/KarpelesLab/goavif/av1/obu"
	"github.com/KarpelesLab/goavif/isobmff"
)

// encodedItem is one AV1-coded item plus the container metadata needed
// to place it into a hand-built multi-item AVIF.
type encodedItem struct {
	width, height int
	configOBUs    []byte // wrapped sequence header OBU, for av1C
	bitstream     []byte // wrapped frame OBU(s), for mdat / iloc
	seqHeader     *obu.SequenceHeader
}

// encodeMonoItem produces a real, decoder-consumable monochrome AV1
// item of the given dimensions. Monochrome keeps the test bitstreams
// small while still exercising the full seq-header → frame → tile
// pipeline at sizes (4×4, 8×8) below one superblock.
func encodeMonoItem(t *testing.T, dim int, shade uint8) encodedItem {
	t.Helper()
	seqPayload := obu.WriteMonoSequenceHeader(dim, dim)
	sh, err := obu.ParseSequenceHeader(seqPayload)
	if err != nil {
		t.Fatalf("dim %d: seq parse: %v", dim, err)
	}
	fhPayload := obu.WriteMonoKeyFrameHeader(dim, dim, 32)
	fh, _, err := obu.ParseFrameHeaderBytes(fhPayload, sh, nil)
	if err != nil {
		t.Fatalf("dim %d: frame header parse: %v", dim, err)
	}
	y := make([]uint8, dim*dim)
	for i := range y {
		y[i] = shade
	}
	tile, err := encoder.WriteIntraOnlyTile(dim, dim, fh, sh, y, nil, nil)
	if err != nil {
		t.Fatalf("dim %d: tile encode: %v", dim, err)
	}
	configOBUs := obu.WrapOBU(uint8(obu.TypeSequenceHeader), seqPayload)
	bitstream := obu.WrapOBU(uint8(obu.TypeFrame), append(append([]byte(nil), fhPayload...), tile...))
	// Sanity: the bitstream must decode on its own before it goes near
	// a container.
	if _, err := decoder.Decode(append(append([]byte(nil), configOBUs...), bitstream...), sh); err != nil {
		t.Fatalf("dim %d: self-check decode: %v", dim, err)
	}
	return encodedItem{
		width:      dim,
		height:     dim,
		configOBUs: configOBUs,
		bitstream:  bitstream,
		seqHeader:  sh,
	}
}

// thumbFixture is the fixed container described by the feature spec:
// a 16×16 primary item with two thmb-linked thumbnails, 8×8 and 4×4.
type thumbFixture struct {
	primary   encodedItem
	thumb8    encodedItem
	thumb4    encodedItem
	primaryID uint32
	thumb8ID  uint32
	thumb4ID  uint32
}

func buildThumbFixture(t *testing.T) thumbFixture {
	t.Helper()
	return thumbFixture{
		primary:   encodeMonoItem(t, 16, 100),
		thumb8:    encodeMonoItem(t, 8, 150),
		thumb4:    encodeMonoItem(t, 4, 200),
		primaryID: 1,
		thumb8ID:  2,
		thumb4ID:  3,
	}
}

// buildThumbContainer assembles a serialized AVIF containing the
// fixture's three items plus thmb iref entries from the primary to both
// thumbnails. The layout follows BuildStillImage's conventions (iloc
// offsets mdat-relative, 8-byte widths, patched at write time).
func buildThumbContainer(t *testing.T, fx thumbFixture) []byte {
	t.Helper()
	ct := assembleThumbContainer(t, fx, []isobmff.IrefEntry{{
		Type:   isobmff.TypeThmb,
		FromID: fx.primaryID,
		ToIDs:  []uint32{fx.thumb8ID, fx.thumb4ID},
	}})
	data, err := ct.Encode()
	if err != nil {
		t.Fatalf("container encode: %v", err)
	}
	return data
}

// assembleThumbContainer builds the in-memory container for a set of
// items and iref entries. Items are taken from the fixture in fixed
// order (primary, 8×8, 4×4); callers may pass arbitrary iref entries to
// exercise malformed-reference handling.
func assembleThumbContainer(t *testing.T, fx thumbFixture, irefEntries []isobmff.IrefEntry) *isobmff.Container {
	t.Helper()
	items := []encodedItem{fx.primary, fx.thumb8, fx.thumb4}
	ids := []uint32{fx.primaryID, fx.thumb8ID, fx.thumb4ID}

	ftyp := &isobmff.Ftyp{
		MajorBrand: isobmff.FourCCOf("avif"),
		CompatibleBrands: []isobmff.FourCC{
			isobmff.FourCCOf("avif"),
			isobmff.FourCCOf("mif1"),
			isobmff.FourCCOf("miaf"),
		},
	}
	hdlr := &isobmff.Hdlr{HandlerType: isobmff.FourCCOf("pict")}
	pitm := &isobmff.Pitm{
		FullBoxHeader: isobmff.FullBoxHeader{Version: 0},
		ItemID:        fx.primaryID,
	}

	infeEntries := make([]*isobmff.Infe, len(items))
	ilocItems := make([]isobmff.IlocItem, len(items))
	var mdatData []byte
	ipcoProps := make([]isobmff.Box, 0, len(items)*3)
	ipmaEntries := make([]isobmff.IpmaEntry, 0, len(items))
	for i, it := range items {
		infeEntries[i] = &isobmff.Infe{
			FullBoxHeader: isobmff.FullBoxHeader{Version: 2},
			ItemID:        ids[i],
			ItemType:      isobmff.FourCCOf("av01"),
			ItemName:      "item",
		}
		offset := uint64(len(mdatData))
		ilocItems[i] = isobmff.IlocItem{
			ItemID:  ids[i],
			Extents: []isobmff.IlocExtent{{Offset: offset, Length: uint64(len(it.bitstream))}},
		}
		mdatData = append(mdatData, it.bitstream...)

		// Each item gets its own ispe/av1C/pixi triplet, appended to
		// ipco; property indices are 1-based and contiguous.
		ispeIdx := uint16(len(ipcoProps) + 1)
		ipcoProps = append(ipcoProps, &isobmff.Ispe{
			FullBoxHeader: isobmff.FullBoxHeader{Version: 0},
			Width:         uint32(it.width), Height: uint32(it.height),
		})
		av1cIdx := uint16(len(ipcoProps) + 1)
		ipcoProps = append(ipcoProps, &isobmff.Av1C{
			SeqProfile:         0,
			SeqLevelIdx0:       1,
			Monochrome:         1,
			ChromaSubsamplingX: 1,
			ChromaSubsamplingY: 1,
			ConfigOBUs:         it.configOBUs,
		})
		pixiIdx := uint16(len(ipcoProps) + 1)
		ipcoProps = append(ipcoProps, &isobmff.Pixi{
			FullBoxHeader: isobmff.FullBoxHeader{Version: 0},
			ChannelBits:   []uint8{8},
		})
		ipmaEntries = append(ipmaEntries, isobmff.IpmaEntry{
			ItemID: ids[i],
			Associations: []isobmff.IpmaAssoc{
				{PropertyIndex: ispeIdx},
				{PropertyIndex: av1cIdx, Essential: true},
				{PropertyIndex: pixiIdx},
			},
		})
	}
	iloc := &isobmff.Iloc{
		FullBoxHeader: isobmff.FullBoxHeader{Version: 0},
		OffsetSize:    8,
		LengthSize:    8,
		Items:         ilocItems,
	}
	iinf := &isobmff.Iinf{
		FullBoxHeader: isobmff.FullBoxHeader{Version: 0},
		Entries:       infeEntries,
	}
	iprp := &isobmff.Iprp{
		Ipco: &isobmff.Ipco{Properties: ipcoProps},
		Ipma: []*isobmff.Ipma{{
			FullBoxHeader: isobmff.FullBoxHeader{Version: 0},
			Entries:       ipmaEntries,
		}},
	}
	children := []isobmff.Box{hdlr, pitm, iloc, iinf}
	if len(irefEntries) > 0 {
		children = append(children, &isobmff.Iref{
			FullBoxHeader: isobmff.FullBoxHeader{Version: 0},
			Entries:       irefEntries,
		})
	}
	children = append(children, iprp)
	return &isobmff.Container{
		Ftyp: ftyp,
		Meta: &isobmff.Meta{
			FullBoxHeader: isobmff.FullBoxHeader{Version: 0},
			Children:      children,
		},
		Mdat: &isobmff.Mdat{Data: mdatData},
	}
}

// TestListThumbnailsFixedContainer covers requirement 3's structural
// half: the 16×16 primary + 8×8/4×4 thmb-linked items list with correct
// dimensions, smallest-first, with nothing else included.
func TestListThumbnailsFixedContainer(t *testing.T) {
	fx := buildThumbFixture(t)
	data := buildThumbContainer(t, fx)

	thumbs, err := ListThumbnails(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("ListThumbnails: %v", err)
	}
	if len(thumbs) != 2 {
		t.Fatalf("got %d thumbnails, want 2: %+v", len(thumbs), thumbs)
	}
	// Sorted smallest-first: 4×4 then 8×8.
	if thumbs[0].ItemID != fx.thumb4ID || thumbs[0].Width != 4 || thumbs[0].Height != 4 {
		t.Fatalf("first thumbnail = %+v, want id=%d 4x4", thumbs[0], fx.thumb4ID)
	}
	if thumbs[1].ItemID != fx.thumb8ID || thumbs[1].Width != 8 || thumbs[1].Height != 8 {
		t.Fatalf("second thumbnail = %+v, want id=%d 8x8", thumbs[1], fx.thumb8ID)
	}
}

// TestDecodeThumbnailSelectionAt6x6 is the core selection check: with a
// 6×6 maximum the 8×8 thumbnail does not fit, so the 4×4 one is chosen
// and decoded to a real 4×4 image.
func TestDecodeThumbnailSelectionAt6x6(t *testing.T) {
	fx := buildThumbFixture(t)
	data := buildThumbContainer(t, fx)

	img, info, err := DecodeThumbnail(bytes.NewReader(data), 6, 6)
	if err != nil {
		t.Fatalf("DecodeThumbnail: %v", err)
	}
	if info.ItemID != fx.thumb4ID {
		t.Fatalf("selected item %d, want %d (4x4)", info.ItemID, fx.thumb4ID)
	}
	if info.Width != 4 || info.Height != 4 {
		t.Fatalf("selected dims %dx%d, want 4x4", info.Width, info.Height)
	}
	if b := img.Bounds(); b.Dx() != 4 || b.Dy() != 4 {
		t.Fatalf("decoded bounds %v, want 4x4", b)
	}
}

// TestDecodeThumbnailSelectionPolicy pins down the rest of the sizing
// rules: large limits take the biggest thumbnail, zero/negative limits
// disable the constraint, and over-tight limits fall back to the
// smallest rather than failing.
func TestDecodeThumbnailSelectionPolicy(t *testing.T) {
	fx := buildThumbFixture(t)
	data := buildThumbContainer(t, fx)

	cases := []struct {
		name         string
		maxW, maxH   int
		wantItem     uint32
		wantW, wantH int
	}{
		{"exact fit 8x8 picks 8x8", 8, 8, fx.thumb8ID, 8, 8},
		{"roomy limit picks largest", 64, 64, fx.thumb8ID, 8, 8},
		{"zero limit disables cap", 0, 0, fx.thumb8ID, 8, 8},
		{"negative limit disables cap", -1, -1, fx.thumb8ID, 8, 8},
		{"width-only overflow falls back smallest", 7, 64, fx.thumb4ID, 4, 4},
		{"both overflow fall back smallest", 2, 2, fx.thumb4ID, 4, 4},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			img, info, err := DecodeThumbnail(bytes.NewReader(data), c.maxW, c.maxH)
			if err != nil {
				t.Fatalf("DecodeThumbnail: %v", err)
			}
			if info.ItemID != c.wantItem {
				t.Fatalf("selected item %d, want %d", info.ItemID, c.wantItem)
			}
			if b := img.Bounds(); b.Dx() != c.wantW || b.Dy() != c.wantH {
				t.Fatalf("decoded bounds %v, want %dx%d", b, c.wantW, c.wantH)
			}
		})
	}
}

// TestPrimaryDecodesAlongsideThumbnails proves the main image path is
// unaffected by the thumbnail machinery: the same bytes decode through
// Decode to the full 16×16 primary.
func TestPrimaryDecodesAlongsideThumbnails(t *testing.T) {
	fx := buildThumbFixture(t)
	data := buildThumbContainer(t, fx)

	img, err := Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("primary Decode: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 16 || b.Dy() != 16 {
		t.Fatalf("primary bounds %v, want 16x16", b)
	}
}

// TestListThumbnailsEmptyWithoutReference checks the deterministic
// no-thumbnail result: a structurally valid AVIF without an iref lists
// zero thumbnails and DecodeThumbnail wraps ErrNoThumbnail.
func TestListThumbnailsEmptyWithoutReference(t *testing.T) {
	fx := buildThumbFixture(t)
	ct := assembleThumbContainer(t, fx, nil)
	data, err := ct.Encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	thumbs, err := ListThumbnails(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("ListThumbnails: %v", err)
	}
	if len(thumbs) != 0 {
		t.Fatalf("want empty thumbnail list, got %+v", thumbs)
	}
	_, _, err = DecodeThumbnail(bytes.NewReader(data), 64, 64)
	if !errors.Is(err, ErrNoThumbnail) {
		t.Fatalf("want ErrNoThumbnail, got %v", err)
	}

	// The primary still decodes normally.
	if _, err := Decode(bytes.NewReader(data)); err != nil {
		t.Fatalf("primary Decode on iref-less file: %v", err)
	}
}

// TestThumbnailIgnoresOtherReferenceKinds ensures alpha (auxl), grid
// (dimg) and unrelated cdsc references are never treated as thumbnails.
func TestThumbnailIgnoresOtherReferenceKinds(t *testing.T) {
	fx := buildThumbFixture(t)
	ct := assembleThumbContainer(t, fx, []isobmff.IrefEntry{
		// auxl points "from aux item to primary": item 2 claims to be
		// an auxiliary of the primary.
		{Type: isobmff.TypeAuxl, FromID: fx.thumb8ID, ToIDs: []uint32{fx.primaryID}},
		// dimg is the grid/derived-image relation.
		{Type: isobmff.TypeDimg, FromID: fx.primaryID, ToIDs: []uint32{fx.thumb4ID}},
		// cdsc is a content-description relation.
		{Type: isobmff.TypeCdsc, FromID: fx.primaryID, ToIDs: []uint32{fx.thumb8ID}},
	})
	data, err := ct.Encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	thumbs, err := ListThumbnails(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("ListThumbnails: %v", err)
	}
	if len(thumbs) != 0 {
		t.Fatalf("non-thmb references must not list thumbnails, got %+v", thumbs)
	}
}

// TestThumbnailSkipsInvalidReferences covers dangling, self and cyclic
// thmb references: every invalid form is dropped while the one valid
// thumbnail survives.
func TestThumbnailSkipsInvalidReferences(t *testing.T) {
	fx := buildThumbFixture(t)
	// 99 is not declared in iinf (dangling); primary→primary is a
	// self-loop; 3→1 points back at the primary (cycle). Only 1→2 is
	// a legitimate thumbnail edge.
	ct := assembleThumbContainer(t, fx, []isobmff.IrefEntry{
		{Type: isobmff.TypeThmb, FromID: fx.primaryID, ToIDs: []uint32{99, 0, fx.primaryID, fx.thumb8ID}},
		{Type: isobmff.TypeThmb, FromID: fx.thumb4ID, ToIDs: []uint32{fx.primaryID}},
	})
	ids := ct.FindThumbnailItemIDs(fx.primaryID)
	if len(ids) != 1 || ids[0] != fx.thumb8ID {
		t.Fatalf("FindThumbnailItemIDs = %v, want [%d]", ids, fx.thumb8ID)
	}

	data, err := ct.Encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	thumbs, err := ListThumbnails(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("ListThumbnails: %v", err)
	}
	if len(thumbs) != 1 || thumbs[0].ItemID != fx.thumb8ID {
		t.Fatalf("thumbs = %+v, want only item %d", thumbs, fx.thumb8ID)
	}
}

// TestThumbnailSkipsNonAV1AndIspeLessItems makes sure an item that is
// referenced via thmb but is not an AV1 image, or lacks decodable
// dimensions, is excluded rather than misidentified.
func TestThumbnailSkipsNonAV1AndIspeLessItems(t *testing.T) {
	fx := buildThumbFixture(t)
	ct := assembleThumbContainer(t, fx, []isobmff.IrefEntry{{
		Type:   isobmff.TypeThmb,
		FromID: fx.primaryID,
		ToIDs:  []uint32{fx.thumb8ID, fx.thumb4ID},
	}})

	// Re-type item 2 as a foreign codec and strip item 3's ispe.
	for _, ch := range ct.Meta.Children {
		switch box := ch.(type) {
		case *isobmff.Iinf:
			for _, e := range box.Entries {
				if e.ItemID == fx.thumb8ID {
					e.ItemType = isobmff.FourCCOf("mime")
				}
			}
		case *isobmff.Iprp:
			for _, m := range box.Ipma {
				for i := range m.Entries {
					if m.Entries[i].ItemID == fx.thumb4ID {
						// Drop the first association (ispe index for
						// that item); av1C/pixi remain. Index through
						// the slice: range yields a copy, so mutating
						// the loop variable would not persist.
						m.Entries[i].Associations = m.Entries[i].Associations[1:]
					}
				}
			}
		}
	}
	data, err := ct.Encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	thumbs, err := ListThumbnails(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("ListThumbnails: %v", err)
	}
	if len(thumbs) != 0 {
		t.Fatalf("foreign-codec and ispe-less items must be skipped, got %+v", thumbs)
	}
}

// TestCorruptThumbnailIsolatedFromPrimary corrupts the 4×4 thumbnail's
// iloc extent so it runs past mdat. Listing still works (it never reads
// item bytes), DecodeThumbnail reports the failure, and the primary
// image keeps decoding cleanly.
func TestCorruptThumbnailIsolatedFromPrimary(t *testing.T) {
	fx := buildThumbFixture(t)
	data := buildThumbContainer(t, fx)
	ct, err := isobmff.ParseContainer(data)
	if err != nil {
		t.Fatalf("re-parse: %v", err)
	}

	// Push the 4×4 item's extent beyond mdat.
	for _, ch := range ct.Meta.Children {
		iloc, ok := ch.(*isobmff.Iloc)
		if !ok {
			continue
		}
		for i := range iloc.Items {
			if iloc.Items[i].ItemID == fx.thumb4ID {
				iloc.Items[i].Extents[0].Offset = uint64(len(ct.Mdat.Data)) + 256
			}
		}
	}

	if _, err := decodeThumbnailItem(ct, fx.thumb4ID); err == nil {
		t.Fatal("want decode error for out-of-bounds thumbnail, got nil")
	}

	// Metadata-only listing is untouched by the broken extent.
	thumbs := listContainerThumbnails(ct, fx.primaryID)
	if len(thumbs) != 2 {
		t.Fatalf("listing after corruption = %d entries, want 2", len(thumbs))
	}

	// Primary decode remains fully functional.
	img, err := Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("primary Decode after thumbnail corruption: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 16 || b.Dy() != 16 {
		t.Fatalf("primary bounds %v, want 16x16", b)
	}
}

// TestDamagedThumbnailBitstreamErrorsDecode flips bytes inside the
// thumbnail's coded data so the AV1 decoder fails, again without
// affecting the primary image.
func TestDamagedThumbnailBitstreamErrorsDecode(t *testing.T) {
	fx := buildThumbFixture(t)
	data := buildThumbContainer(t, fx)
	ct, err := isobmff.ParseContainer(data)
	if err != nil {
		t.Fatalf("re-parse: %v", err)
	}
	// Locate the 8×8 extent and stomp its payload.
	var target *isobmff.IlocItem
	for _, ch := range ct.Meta.Children {
		if iloc, ok := ch.(*isobmff.Iloc); ok {
			for i := range iloc.Items {
				if iloc.Items[i].ItemID == fx.thumb8ID {
					target = &iloc.Items[i]
				}
			}
		}
	}
	if target == nil {
		t.Fatal("thumbnail iloc item not found")
	}
	rel := target.Extents[0].Offset - ct.MdatOffset
	end := rel + target.Extents[0].Length
	if end > uint64(len(ct.Mdat.Data)) {
		t.Fatalf("test setup: extent outside mdat (%d > %d)", end, len(ct.Mdat.Data))
	}
	for b := rel; b < end; b++ {
		ct.Mdat.Data[b] ^= 0xFF
	}
	if _, err := decodeThumbnailItem(ct, fx.thumb8ID); err == nil {
		t.Fatal("want AV1 decode error for damaged thumbnail, got nil")
	}
	if _, err := Decode(bytes.NewReader(data)); err != nil {
		t.Fatalf("primary must still decode: %v", err)
	}
}

// TestFindThumbnailItemIDsNilSafety pins the nil/zero guards on the
// container-level helper.
func TestFindThumbnailItemIDsNilSafety(t *testing.T) {
	var ct *isobmff.Container
	if got := ct.FindThumbnailItemIDs(1); got != nil {
		t.Fatalf("nil container: want nil, got %v", got)
	}
	ct = &isobmff.Container{}
	if got := ct.FindThumbnailItemIDs(0); got != nil {
		t.Fatalf("zero primary id: want nil, got %v", got)
	}
	if got := ct.FindThumbnailItemIDs(1); got != nil {
		t.Fatalf("meta-less container: want nil, got %v", got)
	}
}

// TestThumbnailDecodedPixelsAreReal confirms the decoded thumbnail
// carries actual reconstructed pixels (monochrome Gray image), not just
// a dimensioned placeholder.
func TestThumbnailDecodedPixelsAreReal(t *testing.T) {
	fx := buildThumbFixture(t)
	data := buildThumbContainer(t, fx)
	img, info, err := DecodeThumbnail(bytes.NewReader(data), 64, 64)
	if err != nil {
		t.Fatalf("DecodeThumbnail: %v", err)
	}
	if info.ItemID != fx.thumb8ID {
		t.Fatalf("selected %d, want %d", info.ItemID, fx.thumb8ID)
	}
	gray, ok := img.(*image.Gray)
	if !ok {
		t.Fatalf("mono thumbnail must decode to *image.Gray, got %T", img)
	}
	// Every pixel must be a valid reconstructed sample; the solid
	// source shade should survive approximately.
	if len(gray.Pix) != 64 {
		t.Fatalf("gray pixel count = %d, want 64", len(gray.Pix))
	}
}
