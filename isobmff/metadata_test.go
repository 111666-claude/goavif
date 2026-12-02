package isobmff

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
)

// Fixed short payloads used throughout the metadata tests. They are
// deliberately tiny while remaining structurally valid so failures point
// at the box plumbing, not at a TIFF/XML parser.

// makeTiffBlock builds a minimal but valid little-endian TIFF block:
// "II" + 42 + IFD0 offset 8 + an empty IFD (entry count 0 + next-IFD 0).
func makeTiffBlock() []byte {
	var b bytes.Buffer
	b.WriteString("II")
	binary.Write(&b, binary.LittleEndian, uint16(42))
	binary.Write(&b, binary.LittleEndian, uint32(8)) // IFD0 immediately follows
	binary.Write(&b, binary.LittleEndian, uint16(0)) // zero IFD entries
	binary.Write(&b, binary.LittleEndian, uint32(0)) // no next IFD
	return b.Bytes()
}

// makeExifBlock wraps a TIFF block the way HEIF §B.2.1 stores it on the
// wire: 4-byte big-endian TIFF header offset (4) + TIFF block.
func makeExifBlock(tiff []byte) []byte {
	out := make([]byte, 0, 4+len(tiff))
	out = binary.BigEndian.AppendUint32(out, 4)
	return append(out, tiff...)
}

const testXMP = `<?xpacket begin="?"?><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"><rdf:Description/></rdf:RDF><?xpacket end="w"?>`

// metaContainerBuilder accumulates items (id -> payload), infe entries and
// cdsc targets over a still-image container so individual tests can
// exercise malformed configurations.
type metaContainerBuilder struct {
	t       *testing.T
	items   map[uint32][]byte
	infe    []*Infe
	cdscTo  []uint32
	iref    []IrefEntry // extra non-cdsc references
	nextID  uint32
	primary uint32
}

func newMetaContainerBuilder(t *testing.T) *metaContainerBuilder {
	t.Helper()
	return &metaContainerBuilder{
		t:       t,
		items:   map[uint32][]byte{},
		nextID:  1,
		primary: 1,
	}
}

// addAV01 registers the primary AV1-like item with an opaque payload.
func (b *metaContainerBuilder) addAV01(payload []byte) uint32 {
	id := b.nextID
	b.nextID++
	b.items[id] = payload
	b.infe = append(b.infe, &Infe{
		FullBoxHeader: FullBoxHeader{Version: 2},
		ItemID:        id,
		ItemType:      FourCCOf("av01"),
	})
	return id
}

// addMime registers a mime item (Exif/XMP/other) and, when link is true,
// cdsc-links it to the primary.
func (b *metaContainerBuilder) addMime(id uint32, mime string, payload []byte, link bool) {
	if id == 0 {
		id = b.nextID
		b.nextID++
	}
	if id >= b.nextID {
		b.nextID = id + 1
	}
	b.items[id] = payload
	b.infe = append(b.infe, &Infe{
		FullBoxHeader: FullBoxHeader{Version: 2},
		ItemID:        id,
		ItemType:      FourCCOf("mime"),
		ItemName:      mime,
		ContentType:   mime,
	})
	if link {
		b.cdscTo = append(b.cdscTo, id)
	}
}

// addRawInfe adds an infe entry of an arbitrary item type (for wrong-type
// and unknown-item tests) without payload.
func (b *metaContainerBuilder) addRawInfe(id uint32, typ FourCC, mime string, payload []byte, link bool) {
	if id >= b.nextID {
		b.nextID = id + 1
	}
	if payload != nil {
		b.items[id] = payload
	}
	e := &Infe{
		FullBoxHeader: FullBoxHeader{Version: 2},
		ItemID:        id,
		ItemType:      typ,
	}
	if typ.Equal("mime") {
		e.ItemName = mime
		e.ContentType = mime
	}
	b.infe = append(b.infe, e)
	if link {
		b.cdscTo = append(b.cdscTo, id)
	}
}

// linkUnknown appends a cdsc target with no infe/iloc backing.
func (b *metaContainerBuilder) linkUnknown(id uint32) {
	b.cdscTo = append(b.cdscTo, id)
	if id >= b.nextID {
		b.nextID = id + 1
	}
}

// addIrefEntry registers an extra iref entry (e.g. auxl) to prove
// unrelated references survive.
func (b *metaContainerBuilder) addIrefEntry(e IrefEntry) { b.iref = append(b.iref, e) }

// build serializes the container.
func (b *metaContainerBuilder) build() *Container {
	b.t.Helper()
	// mdat in item-ID order; iloc offsets mdat-relative.
	ids := make([]uint32, 0, len(b.items))
	for id := range b.items {
		ids = append(ids, id)
	}
	sortIDs(ids)
	var mdat bytes.Buffer
	ilocItems := make([]IlocItem, 0, len(ids))
	for _, id := range ids {
		payload := b.items[id]
		off := uint64(mdat.Len())
		mdat.Write(payload)
		ilocItems = append(ilocItems, IlocItem{
			ItemID:  id,
			Extents: []IlocExtent{{Offset: off, Length: uint64(len(payload))}},
		})
	}
	iloc := &Iloc{
		FullBoxHeader:  FullBoxHeader{Version: 0},
		Items:          ilocItems,
		OffsetSize:     8,
		LengthSize:     8,
		BaseOffsetSize: 0,
	}
	hdlr := &Hdlr{HandlerType: FourCCOf("pict")}
	pitm := &Pitm{FullBoxHeader: FullBoxHeader{Version: 0}, ItemID: b.primary}
	iinf := &Iinf{FullBoxHeader: FullBoxHeader{Version: 0}, Entries: b.infe}
	children := []Box{hdlr, pitm, iloc, iinf}
	var entries []IrefEntry
	if len(b.cdscTo) > 0 {
		entries = append(entries, IrefEntry{Type: TypeCdsc, FromID: b.primary, ToIDs: append([]uint32(nil), b.cdscTo...)})
	}
	entries = append(entries, b.iref...)
	if len(entries) > 0 {
		children = append(children, &Iref{FullBoxHeader: FullBoxHeader{Version: 0}, Entries: entries})
	}
	children = append(children, &Iprp{Ipco: &Ipco{}}) // minimal; metadata API does not touch iprp
	meta := &Meta{FullBoxHeader: FullBoxHeader{Version: 0}, Children: children}
	return &Container{
		Ftyp: &Ftyp{
			MajorBrand:       FourCCOf("avif"),
			CompatibleBrands: []FourCC{FourCCOf("avif"), FourCCOf("mif1")},
		},
		Meta: meta,
		Mdat: &Mdat{Data: mdat.Bytes()},
	}
}

// roundtrip encodes ct and parses it back, failing the test on error.
func roundtrip(t *testing.T, ct *Container) *Container {
	t.Helper()
	encoded, err := ct.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	parsed, err := ParseContainer(encoded)
	if err != nil {
		t.Fatalf("ParseContainer: %v", err)
	}
	return parsed
}

func sortIDs(ids []uint32) {
	for i := 1; i < len(ids); i++ {
		for j := i; j > 0 && ids[j-1] > ids[j]; j-- {
			ids[j-1], ids[j] = ids[j], ids[j-1]
		}
	}
}

// ---- Reads ----------------------------------------------------------------

func TestMetadataReadExifAndXMP(t *testing.T) {
	tiff := makeTiffBlock()
	exifBlock := makeExifBlock(tiff)
	b := newMetaContainerBuilder(t)
	av1 := []byte("AV1-PRIMARY-PAYLOAD")
	b.addAV01(av1)
	b.addMime(0, MimeExif, exifBlock, true)
	b.addMime(0, MimeXMP, []byte(testXMP), true)
	ct := b.build()

	pm, err := ct.PrimaryMetadata()
	if err != nil {
		t.Fatalf("PrimaryMetadata: %v", err)
	}
	if len(pm.Problems) != 0 {
		t.Fatalf("unexpected problems: %+v", pm.Problems)
	}
	if pm.Exif == nil || pm.XMP == nil {
		t.Fatalf("missing items: exif=%v xmp=%v", pm.Exif, pm.XMP)
	}
	if !bytes.Equal(pm.Exif.ExifBlock, exifBlock) {
		t.Errorf("Exif block mismatch")
	}
	if pm.Exif.TiffHeaderOffset != 4 {
		t.Errorf("TIFF offset = %d, want 4", pm.Exif.TiffHeaderOffset)
	}
	if !bytes.Equal(pm.Exif.Payload()[4:], tiff) {
		t.Errorf("TIFF block not recoverable after prefix")
	}
	if !bytes.Equal(pm.XMP.XMPData, []byte(testXMP)) {
		t.Errorf("XMP payload mismatch")
	}

	// Container re-read must yield identical metadata and primary bytes.
	re := roundtrip(t, ct)
	pm2, err := re.PrimaryMetadata()
	if err != nil {
		t.Fatalf("re-read PrimaryMetadata: %v", err)
	}
	if !bytes.Equal(pm2.Exif.ExifBlock, exifBlock) || !bytes.Equal(pm2.XMP.XMPData, []byte(testXMP)) {
		t.Errorf("metadata changed across round-trip")
	}
	primary, err := re.ItemData(re.PrimaryItemID())
	if err != nil {
		t.Fatalf("ItemData primary: %v", err)
	}
	if !bytes.Equal(primary, av1) {
		t.Errorf("primary payload changed across round-trip")
	}
}

func TestMetadataReadAbsent(t *testing.T) {
	b := newMetaContainerBuilder(t)
	b.addAV01([]byte("only-image"))
	ct := b.build()
	pm, err := ct.PrimaryMetadata()
	if err != nil {
		t.Fatalf("PrimaryMetadata: %v", err)
	}
	if pm.Exif != nil || pm.XMP != nil || len(pm.Problems) != 0 {
		t.Fatalf("unexpected metadata: %+v", pm)
	}
}

func TestMetadataReadDuplicatesAndIrrelevant(t *testing.T) {
	tiff := makeTiffBlock()
	exifBlock := makeExifBlock(tiff)
	b := newMetaContainerBuilder(t)
	b.addAV01([]byte("img"))
	b.addMime(0, MimeExif, exifBlock, true)                         // canonical Exif, id 2
	b.addMime(0, MimeExif, exifBlock, true)                         // duplicate Exif, id 3
	b.addMime(0, "application/json", []byte("{}"), true)            // wrong MIME
	b.addRawInfe(99, FourCCOf("av01"), "", []byte("aux-ish"), true) // non-mime cdsc item
	b.linkUnknown(1234)                                             // illegal reference

	ct := b.build()
	pm, err := ct.PrimaryMetadata()
	if err != nil {
		t.Fatalf("PrimaryMetadata: %v", err)
	}
	if pm.Exif == nil {
		t.Fatal("canonical Exif lost")
	}
	if pm.Exif.ItemID != 2 {
		t.Errorf("canonical Exif id = %d, want 2 (first in order)", pm.Exif.ItemID)
	}
	if len(pm.Problems) != 4 {
		t.Fatalf("problems = %d, want 4 (duplicate, wrong MIME, non-mime, unknown ref): %+v",
			len(pm.Problems), pm.Problems)
	}
	kinds := map[string]bool{}
	for _, p := range pm.Problems {
		kinds[p.MIME+"#"+errText(p.Err)] = true
		if !errors.Is(p.Err, ErrMetadataInvalid) {
			t.Errorf("problem %v does not wrap ErrMetadataInvalid", p)
		}
	}
	// All offending items must still exist verbatim after round-trip.
	re := roundtrip(t, ct)
	for _, id := range []uint32{2, 3, 4, 99} {
		got, err := re.ItemData(id)
		if err != nil {
			t.Errorf("item %d not preserved: %v", id, err)
		}
		orig, err := ct.ItemData(id)
		if err != nil {
			t.Fatalf("source item %d: %v", id, err)
		}
		if !bytes.Equal(got, orig) {
			t.Errorf("item %d bytes changed across round-trip", id)
		}
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// ---- Exif validation ------------------------------------------------------

func TestMetadataExifValidation(t *testing.T) {
	tiff := makeTiffBlock()
	cases := []struct {
		name  string
		block []byte
	}{
		{"truncated below minimum", []byte{0, 0, 0, 4, 'I', 'I'}},
		{"offset prefix out of range", append(binary.BigEndian.AppendUint32(nil, 100), tiff...)},
		{"bad byte-order mark", makeExifBlock(append([]byte("XX"), tiff[2:]...))},
		{"bad magic 42", func() []byte {
			bad := append([]byte(nil), tiff...)
			binary.LittleEndian.PutUint16(bad[2:4], 43)
			return makeExifBlock(bad)
		}()},
		{"IFD0 offset out of range", func() []byte {
			bad := append([]byte(nil), tiff...)
			binary.LittleEndian.PutUint32(bad[4:8], 9999)
			return makeExifBlock(bad)
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var off uint32
			if err := validateExifBlock(tc.block, &off); !errors.Is(err, ErrMetadataInvalid) {
				t.Fatalf("validateExifBlock err = %v, want ErrMetadataInvalid", err)
			}
			// Same rejection must surface as a read problem, not a hard error.
			b := newMetaContainerBuilder(t)
			b.addAV01([]byte("img"))
			b.addMime(0, MimeExif, tc.block, true)
			ct := b.build()
			pm, err := ct.PrimaryMetadata()
			if err != nil {
				t.Fatalf("PrimaryMetadata hard error: %v", err)
			}
			if pm.Exif != nil || len(pm.Problems) != 1 {
				t.Fatalf("want 1 problem and no Exif, got exif=%v problems=%+v", pm.Exif, pm.Problems)
			}
		})
	}
}

func TestMetadataXMPValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"invalid utf8", []byte{0xff, 0xfe, '<', 'r'}},
		{"no rdf root", []byte("<notxmp/>")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateXMP(tc.data); !errors.Is(err, ErrMetadataInvalid) {
				t.Fatalf("validateXMP err = %v, want ErrMetadataInvalid", err)
			}
		})
	}
}

// ---- Illegality: extents --------------------------------------------------

func TestMetadataReadIllegalExtent(t *testing.T) {
	tiff := makeTiffBlock()
	exifBlock := makeExifBlock(tiff)
	b := newMetaContainerBuilder(t)
	b.addAV01([]byte("img"))
	b.addMime(0, MimeExif, exifBlock, true)
	ct := b.build()
	// Corrupt the Exif extent length to run past mdat.
	iloc := ct.findIloc()
	for i := range iloc.Items {
		if iloc.Items[i].ItemID == 2 {
			iloc.Items[i].Extents[0].Length += 50
		}
	}
	// Re-encode is not possible with a broken extent; PrimaryMetadata
	// reads the in-memory container directly and must report a problem.
	pm, err := ct.PrimaryMetadata()
	if err != nil {
		t.Fatalf("hard error: %v", err)
	}
	if pm.Exif != nil || len(pm.Problems) != 1 {
		t.Fatalf("want 1 problem, got %+v", pm.Problems)
	}
	if !errors.Is(pm.Problems[0].Err, ErrMetadataInvalid) {
		t.Errorf("problem does not wrap ErrMetadataInvalid: %v", pm.Problems[0])
	}
}

// ---- Replace --------------------------------------------------------------

func TestMetadataReplaceExif(t *testing.T) {
	tiff1 := makeTiffBlock()
	block1 := makeExifBlock(tiff1)
	b := newMetaContainerBuilder(t)
	av1 := []byte("PRIMARY")
	unknown := []byte("UNKNOWN-ITEM-PAYLOAD")
	b.addAV01(av1)
	b.addMime(0, MimeExif, block1, true)
	b.addMime(0, MimeXMP, []byte(testXMP), true)
	// A plain unknown mime item, not cdsc-linked, must survive untouched.
	b.addMime(0, "application/octet-stream", unknown, false)
	ct := b.build()

	// New TIFF block with different contents (IFD0 pointing at 8, plus a
	// distinctive byte in the empty-IFD padding region).
	tiff2 := makeTiffBlock()
	tiff2 = append(tiff2, 0xAB, 0xCD)
	if err := ct.ReplaceExifMetadata(tiff2); err != nil {
		t.Fatalf("ReplaceExifMetadata: %v", err)
	}
	re := roundtrip(t, ct)
	pm, err := re.PrimaryMetadata()
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	wantBlock := makeExifBlock(tiff2)
	if !bytes.Equal(pm.Exif.ExifBlock, wantBlock) {
		t.Errorf("Exif not replaced: got %x want %x", pm.Exif.ExifBlock, wantBlock)
	}
	// XMP, primary pixels and the unknown item are unchanged.
	if !bytes.Equal(pm.XMP.XMPData, []byte(testXMP)) {
		t.Errorf("XMP changed during Exif replace")
	}
	primary, _ := re.ItemData(re.PrimaryItemID())
	if !bytes.Equal(primary, av1) {
		t.Errorf("primary payload changed")
	}
	got, err := re.ItemData(4)
	if err != nil || !bytes.Equal(got, unknown) {
		t.Errorf("unknown item changed/missing: %v", err)
	}
}

func TestMetadataReplaceXMP(t *testing.T) {
	b := newMetaContainerBuilder(t)
	b.addAV01([]byte("PRIMARY"))
	b.addMime(0, MimeExif, makeExifBlock(makeTiffBlock()), true)
	b.addMime(0, MimeXMP, []byte(testXMP), true)
	ct := b.build()

	newXMP := `<?xpacket begin="?"?><rdf:RDF xmlns:rdf="urn:rdf"><rdf:Description rdf:about="x"/></rdf:RDF>`
	if err := ct.ReplaceXMPMetadata([]byte(newXMP)); err != nil {
		t.Fatalf("ReplaceXMPMetadata: %v", err)
	}
	re := roundtrip(t, ct)
	pm, _ := re.PrimaryMetadata()
	if !bytes.Equal(pm.XMP.XMPData, []byte(newXMP)) {
		t.Errorf("XMP not replaced")
	}
	if pm.Exif == nil {
		t.Errorf("Exif lost during XMP replace")
	}
}

func TestMetadataReplaceNotFound(t *testing.T) {
	b := newMetaContainerBuilder(t)
	b.addAV01([]byte("img"))
	ct := b.build()
	if err := ct.ReplaceExifMetadata(makeTiffBlock()); !errors.Is(err, ErrMetadataNotFound) {
		t.Fatalf("err = %v, want ErrMetadataNotFound", err)
	}
	if err := ct.ReplaceXMPMetadata([]byte(testXMP)); !errors.Is(err, ErrMetadataNotFound) {
		t.Fatalf("err = %v, want ErrMetadataNotFound", err)
	}
}

func TestMetadataReplaceRejectsInvalidExif(t *testing.T) {
	b := newMetaContainerBuilder(t)
	b.addAV01([]byte("img"))
	b.addMime(0, MimeExif, makeExifBlock(makeTiffBlock()), true)
	ct := b.build()
	original, _ := ct.Encode()

	if err := ct.ReplaceExifMetadata([]byte("not-a-tiff")); !errors.Is(err, ErrMetadataInvalid) {
		t.Fatalf("err = %v, want ErrMetadataInvalid", err)
	}
	// The first Encode patched iloc offsets in place (documented
	// WriteTo behavior); undo that before re-encoding so the
	// comparison measures only the rejected mutation.
	ct.ResetIlocOffsets()
	// Container must be byte-identical after the failed mutation.
	after, err := ct.Encode()
	if err != nil {
		t.Fatalf("Encode after failed mutation: %v", err)
	}
	if !bytes.Equal(original, after) {
		t.Fatal("failed mutation left the container modified")
	}
}

// ---- Remove ---------------------------------------------------------------

func TestMetadataRemoveExifAndXMP(t *testing.T) {
	b := newMetaContainerBuilder(t)
	av1 := []byte("PRIMARY")
	alpha := []byte("ALPHA-AUX")
	b.addAV01(av1)
	b.addMime(0, MimeExif, makeExifBlock(makeTiffBlock()), true)
	exifID := uint32(2)
	b.addMime(0, MimeXMP, []byte(testXMP), true)
	xmpID := uint32(3)
	// An auxl reference (alpha) must survive metadata removal.
	alphaID := b.nextID
	b.addRawInfe(alphaID, FourCCOf("av01"), "", alpha, false)
	b.addIrefEntry(IrefEntry{Type: TypeAuxl, FromID: alphaID, ToIDs: []uint32{1}})
	ct := b.build()

	if err := ct.RemoveExifMetadata(); err != nil {
		t.Fatalf("RemoveExifMetadata: %v", err)
	}
	re := roundtrip(t, ct)
	pm, err := re.PrimaryMetadata()
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if pm.Exif != nil {
		t.Errorf("Exif still present")
	}
	if pm.XMP == nil {
		t.Errorf("XMP should remain")
	}
	// Item IDs and payloads gone from iloc/iinf.
	if _, err := re.ItemData(exifID); err == nil {
		t.Errorf("Exif item %d still resolvable", exifID)
	}
	if _, err := re.ItemData(xmpID); err != nil {
		t.Errorf("XMP item %d should be retained: %v", xmpID, err)
	}
	// auxl reference and alpha payload preserved.
	var sawAuxl bool
	for _, ch := range re.Meta.Children {
		if iref, ok := ch.(*Iref); ok {
			for _, e := range iref.Entries {
				if e.Type == TypeAuxl && e.FromID == alphaID {
					sawAuxl = true
				}
				for _, to := range e.ToIDs {
					if to == exifID {
						t.Errorf("removed Exif id still referenced in %s", e.Type)
					}
				}
			}
		}
	}
	if !sawAuxl {
		t.Errorf("auxl reference lost")
	}
	got, err := re.ItemData(alphaID)
	if err != nil || !bytes.Equal(got, alpha) {
		t.Errorf("alpha payload changed: %v", err)
	}
	primary, _ := re.ItemData(re.PrimaryItemID())
	if !bytes.Equal(primary, av1) {
		t.Errorf("primary payload changed")
	}

	// Remove XMP too; the cdsc entry should disappear entirely.
	if err := ct.RemoveXMPMetadata(); err != nil {
		t.Fatalf("RemoveXMPMetadata: %v", err)
	}
	re2 := roundtrip(t, ct)
	pm2, _ := re2.PrimaryMetadata()
	if pm2.Exif != nil || pm2.XMP != nil {
		t.Errorf("metadata not fully removed: %+v", pm2)
	}
	for _, ch := range re2.Meta.Children {
		if _, ok := ch.(*Iref); ok {
			// auxl still exists, but no cdsc entry may remain.
			iref := ch.(*Iref)
			for _, e := range iref.Entries {
				if e.Type == TypeCdsc {
					t.Errorf("cdsc entry survived: %+v", e)
				}
			}
		}
	}
}

func TestMetadataRemoveNotFound(t *testing.T) {
	b := newMetaContainerBuilder(t)
	b.addAV01([]byte("img"))
	ct := b.build()
	if err := ct.RemoveExifMetadata(); !errors.Is(err, ErrMetadataNotFound) {
		t.Fatalf("err = %v, want ErrMetadataNotFound", err)
	}
}

func TestMetadataRemoveDuplicatesAll(t *testing.T) {
	block := makeExifBlock(makeTiffBlock())
	b := newMetaContainerBuilder(t)
	b.addAV01([]byte("img"))
	b.addMime(0, MimeExif, block, true)
	b.addMime(0, MimeExif, block, true)
	ct := b.build()
	if err := ct.RemoveExifMetadata(); err != nil {
		t.Fatalf("RemoveExifMetadata: %v", err)
	}
	re := roundtrip(t, ct)
	pm, _ := re.PrimaryMetadata()
	if pm.Exif != nil {
		t.Fatalf("duplicate Exif survived")
	}
	for _, p := range pm.Problems {
		t.Errorf("unexpected problem after full removal: %v", p)
	}
}

// ---- Add ------------------------------------------------------------------

func TestMetadataAddExifAndXMP(t *testing.T) {
	b := newMetaContainerBuilder(t)
	av1 := []byte("PRIMARY")
	b.addAV01(av1)
	ct := b.build()

	if err := ct.AddExifMetadata(makeTiffBlock()); err != nil {
		t.Fatalf("AddExifMetadata: %v", err)
	}
	if err := ct.AddXMPMetadata([]byte(testXMP)); err != nil {
		t.Fatalf("AddXMPMetadata: %v", err)
	}
	if err := ct.AddExifMetadata(makeTiffBlock()); !errors.Is(err, ErrMetadataExists) {
		t.Fatalf("second add err = %v, want ErrMetadataExists", err)
	}
	re := roundtrip(t, ct)
	pm, err := re.PrimaryMetadata()
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if pm.Exif == nil || pm.XMP == nil || len(pm.Problems) != 0 {
		t.Fatalf("unexpected read-back: %+v", pm)
	}
	if pm.Exif.TiffHeaderOffset != 4 {
		t.Errorf("new Exif TIFF offset = %d, want 4", pm.Exif.TiffHeaderOffset)
	}
	primary, _ := re.ItemData(re.PrimaryItemID())
	if !bytes.Equal(primary, av1) {
		t.Errorf("primary payload changed")
	}
	// New cdsc reference points from primary to both new items.
	var targets []uint32
	for _, ch := range re.Meta.Children {
		if iref, ok := ch.(*Iref); ok {
			for _, e := range iref.Entries {
				if e.Type == TypeCdsc && e.FromID == re.PrimaryItemID() {
					targets = append(targets, e.ToIDs...)
				}
			}
		}
	}
	if len(targets) != 2 {
		t.Fatalf("cdsc targets = %v, want 2", targets)
	}
}

// ---- Layout safety --------------------------------------------------------

// TestMetadataAddIDCeiling proves an add that would overflow 16-bit item
// IDs fails before touching the container.
func TestMetadataAddIDCeiling(t *testing.T) {
	b := newMetaContainerBuilder(t)
	b.addAV01([]byte("PRIMARY"))
	ct := b.build()
	// Register a high ID in iinf only: the mdat still tiles, so the
	// mutation plan builds, but the next generated ID exceeds the
	// 16-bit range every v0 box in this container can encode.
	ct.findIinf().Entries = append(ct.findIinf().Entries, &Infe{
		FullBoxHeader: FullBoxHeader{Version: 2},
		ItemID:        0xffff,
		ItemType:      FourCCOf("mime"),
		ContentType:   "application/placeholder",
	})
	original, err := ct.Encode()
	if err != nil {
		t.Fatalf("Encode baseline: %v", err)
	}
	if err := ct.AddXMPMetadata([]byte(testXMP)); !errors.Is(err, ErrMetadataInvalid) {
		t.Fatalf("add overflow err = %v, want ErrMetadataInvalid", err)
	}
	ct.ResetIlocOffsets()
	after, err := ct.Encode()
	if err != nil {
		t.Fatalf("Encode after failed add: %v", err)
	}
	if !bytes.Equal(original, after) {
		t.Fatal("failed add mutated the container")
	}
}

func TestMetadataMutationTilingGuard(t *testing.T) {
	b := newMetaContainerBuilder(t)
	b.addAV01([]byte("PRIMARY"))
	b.addMime(0, MimeExif, makeExifBlock(makeTiffBlock()), true)
	ct := b.build()
	// Manufacture an uncovered gap by shrinking the primary extent while
	// leaving mdat bytes in place.
	iloc := ct.findIloc()
	iloc.Items[0].Extents[0].Length -= 2
	if err := ct.ReplaceExifMetadata(makeTiffBlock()); !errors.Is(err, ErrMetadataInvalid) {
		t.Fatalf("err = %v, want ErrMetadataInvalid for non-tiling mdat", err)
	}
}

func TestMetadataUnsupportedConstruction(t *testing.T) {
	b := newMetaContainerBuilder(t)
	b.addAV01([]byte("PRIMARY"))
	b.addMime(0, MimeExif, makeExifBlock(makeTiffBlock()), true)
	ct := b.build()
	iloc := ct.findIloc()
	for i := range iloc.Items {
		if iloc.Items[i].ItemID == 2 {
			iloc.Items[i].ConstructionMethod = ConstructionIdat
		}
	}
	if err := ct.RemoveExifMetadata(); !errors.Is(err, ErrMetadataUnsupported) {
		t.Fatalf("err = %v, want ErrMetadataUnsupported", err)
	}
}

// ---- Real-world wire layouts ----------------------------------------------

// TestMetadataLibavifLayout hand-builds the box layout libavif emits:
// separate cdsc iref entries per metadata item, 32-bit iloc widths, and
// proves our reader/mutator handle it rather than only our own builder's
// compact layout.
func TestMetadataLibavifLayout(t *testing.T) {
	tiff := makeTiffBlock()
	exifBlock := makeExifBlock(tiff)
	av1 := []byte("AV1-PRIMARY")
	xmp := []byte(testXMP)

	var mdat bytes.Buffer
	off1 := uint64(mdat.Len())
	mdat.Write(av1)
	offExif := uint64(mdat.Len())
	mdat.Write(exifBlock)
	offXmp := uint64(mdat.Len())
	mdat.Write(xmp)

	iloc := &Iloc{
		FullBoxHeader:  FullBoxHeader{Version: 1},
		OffsetSize:     4, // typical real-world widths, not our 8-byte default
		LengthSize:     4,
		BaseOffsetSize: 0,
		Items: []IlocItem{
			{ItemID: 1, Extents: []IlocExtent{{Offset: off1, Length: uint64(len(av1))}}},
			{ItemID: 2, Extents: []IlocExtent{{Offset: offExif, Length: uint64(len(exifBlock))}}},
			{ItemID: 3, Extents: []IlocExtent{{Offset: offXmp, Length: uint64(len(xmp))}}},
		},
	}
	iinf := &Iinf{FullBoxHeader: FullBoxHeader{Version: 0}, Entries: []*Infe{
		{FullBoxHeader: FullBoxHeader{Version: 2}, ItemID: 1, ItemType: FourCCOf("av01")},
		{FullBoxHeader: FullBoxHeader{Version: 2}, ItemID: 2, ItemType: FourCCOf("mime"),
			ItemName: MimeExif, ContentType: MimeExif},
		{FullBoxHeader: FullBoxHeader{Version: 2}, ItemID: 3, ItemType: FourCCOf("mime"),
			ItemName: MimeXMP, ContentType: MimeXMP},
	}}
	// One cdsc entry per item, exactly as libavif writes them.
	iref := &Iref{FullBoxHeader: FullBoxHeader{Version: 0}, Entries: []IrefEntry{
		{Type: TypeCdsc, FromID: 1, ToIDs: []uint32{2}},
		{Type: TypeCdsc, FromID: 1, ToIDs: []uint32{3}},
	}}
	meta := &Meta{FullBoxHeader: FullBoxHeader{Version: 0}, Children: []Box{
		&Hdlr{HandlerType: FourCCOf("pict")},
		&Pitm{FullBoxHeader: FullBoxHeader{Version: 0}, ItemID: 1},
		iloc, iinf, iref,
		&Iprp{Ipco: &Ipco{}},
	}}
	ct := &Container{
		Ftyp: &Ftyp{MajorBrand: FourCCOf("avif"),
			CompatibleBrands: []FourCC{FourCCOf("avif"), FourCCOf("mif1")}},
		Meta: meta,
		Mdat: &Mdat{Data: mdat.Bytes()},
	}

	encoded, err := ct.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	re, err := ParseContainer(encoded)
	if err != nil {
		t.Fatalf("ParseContainer: %v", err)
	}
	pm, err := re.PrimaryMetadata()
	if err != nil {
		t.Fatalf("PrimaryMetadata: %v", err)
	}
	if pm.Exif == nil || pm.XMP == nil || len(pm.Problems) != 0 {
		t.Fatalf("read-back wrong: %+v", pm)
	}
	if !bytes.Equal(pm.Exif.ExifBlock, exifBlock) || !bytes.Equal(pm.XMP.XMPData, xmp) {
		t.Fatal("payload mismatch on libavif-style layout")
	}
	// Mutate and verify the separate cdsc entries are handled.
	if err := re.RemoveExifMetadata(); err != nil {
		t.Fatalf("RemoveExifMetadata: %v", err)
	}
	re2 := roundtrip(t, re)
	pm2, _ := re2.PrimaryMetadata()
	if pm2.Exif != nil || pm2.XMP == nil {
		t.Fatalf("post-remove state wrong: %+v", pm2)
	}
	primary, _ := re2.ItemData(re2.PrimaryItemID())
	if !bytes.Equal(primary, av1) {
		t.Error("primary bytes changed")
	}
}

// TestMetadataTruncatedWire cuts an encoded file inside the Exif payload;
// parse must fail or the read must report an explicit problem — never
// silently return truncated metadata as valid.
func TestMetadataTruncatedWire(t *testing.T) {
	b := newMetaContainerBuilder(t)
	b.addAV01([]byte("PRIMARY"))
	b.addMime(0, MimeExif, makeExifBlock(makeTiffBlock()), true)
	ct := b.build()
	encoded, err := ct.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	// Truncate inside mdat (Exif is the trailing item here).
	cut := len(encoded) - 3
	parsed, err := ParseContainer(encoded[:cut])
	if err != nil {
		// A hard parse failure is an acceptable explicit handling.
		return
	}
	pm, perr := parsed.PrimaryMetadata()
	if perr != nil {
		return // explicit structural error — acceptable
	}
	if pm.Exif != nil {
		t.Fatal("truncated Exif payload was accepted as valid")
	}
	if len(pm.Problems) == 0 {
		t.Fatal("truncated file produced neither item nor problem")
	}
}

// ---- Pixels still decode --------------------------------------------------

func TestMetadataMutationsKeepPrimaryDecodable(t *testing.T) {
	// Build a real still image through the production builder.
	av1 := bytes.Repeat([]byte{0x1A, 0x2B, 0x3C}, 64)
	cfg := []byte{0x0A, 0x0B}
	ct, err := BuildStillImage(StillImage{
		Width: 64, Height: 64, BitDepth: 8,
		ChromaSubsamplingX: 1, ChromaSubsamplingY: 1,
		ConfigOBUs: cfg, AV1Bitstream: av1,
	})
	if err != nil {
		t.Fatalf("BuildStillImage: %v", err)
	}
	if err := ct.AddExifMetadata(makeTiffBlock()); err != nil {
		t.Fatalf("AddExifMetadata: %v", err)
	}
	if err := ct.AddXMPMetadata([]byte(testXMP)); err != nil {
		t.Fatalf("AddXMPMetadata: %v", err)
	}
	re := roundtrip(t, ct)
	primary, err := re.ItemData(re.PrimaryItemID())
	if err != nil {
		t.Fatalf("ItemData: %v", err)
	}
	if !bytes.Equal(primary, av1) {
		t.Errorf("primary AV1 bytes changed after metadata add")
	}
	// Replace then remove, re-reading each time.
	if err := ct.ReplaceExifMetadata(append(makeTiffBlock(), 7, 7, 7)); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if err := ct.RemoveXMPMetadata(); err != nil {
		t.Fatalf("remove xmp: %v", err)
	}
	re2 := roundtrip(t, ct)
	primary2, _ := re2.ItemData(re2.PrimaryItemID())
	if !bytes.Equal(primary2, av1) {
		t.Errorf("primary AV1 bytes changed after metadata churn")
	}
	pm, _ := re2.PrimaryMetadata()
	if pm.XMP != nil {
		t.Errorf("XMP removal did not stick")
	}
	if pm.Exif == nil {
		t.Errorf("Exif replacement lost")
	}
}
