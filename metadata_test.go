package goavif

import (
	"bytes"
	"errors"
	"image"
	"testing"

	"github.com/KarpelesLab/goavif/isobmff"
)

// tiffBlock builds the same minimal valid TIFF block the isobmff package
// tests use; the root package only needs the bytes.
func tiffBlock() []byte {
	var b bytes.Buffer
	b.WriteString("II")
	b.Write([]byte{42, 0})      // magic 42 (LE)
	b.Write([]byte{8, 0, 0, 0}) // IFD0 offset 8
	b.Write([]byte{0, 0})       // zero IFD entries
	b.Write([]byte{0, 0, 0, 0}) // no next IFD
	return b.Bytes()
}

const xmpPacket = `<?xpacket begin="?"?><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"><rdf:Description rdf:about=""/></rdf:RDF><?xpacket end="w"?>`

// buildMetadataAVIF encodes a small real still image and returns its bytes.
func buildMetadataAVIF(t *testing.T) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 64, 64))
	for i := range img.Pix {
		img.Pix[i] = uint8(i * 7)
	}
	var buf bytes.Buffer
	if err := Encode(&buf, img, &Options{Quality: 90}); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return buf.Bytes()
}

func TestReadMetadataEmpty(t *testing.T) {
	data := buildMetadataAVIF(t)
	md, err := ReadMetadata(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("ReadMetadata: %v", err)
	}
	if md.ExifBlock != nil || md.XMPData != nil || len(md.Problems) != 0 {
		t.Fatalf("unexpected metadata on plain file: %+v", md)
	}
}

func TestMetadataAddReplaceRemoveRoundtrip(t *testing.T) {
	data := buildMetadataAVIF(t)

	// Add Exif + XMP.
	var withMeta bytes.Buffer
	if err := AddExifMetadata(bytes.NewReader(data), &withMeta, tiffBlock()); err != nil {
		t.Fatalf("AddExifMetadata: %v", err)
	}
	var withBoth bytes.Buffer
	if err := AddXMPMetadata(bytes.NewReader(withMeta.Bytes()), &withBoth, []byte(xmpPacket)); err != nil {
		t.Fatalf("AddXMPMetadata: %v", err)
	}

	md, err := ReadMetadata(bytes.NewReader(withBoth.Bytes()))
	if err != nil {
		t.Fatalf("ReadMetadata: %v", err)
	}
	if md.TiffHeaderOffset != 4 || len(md.ExifBlock) != 4+len(tiffBlock()) {
		t.Errorf("bad Exif block: offset=%d len=%d", md.TiffHeaderOffset, len(md.ExifBlock))
	}
	if !bytes.Equal(md.ExifBlock[4:], tiffBlock()) {
		t.Errorf("Exif TIFF bytes mismatch")
	}
	if !bytes.Equal(md.XMPData, []byte(xmpPacket)) {
		t.Errorf("XMP bytes mismatch")
	}
	if len(md.Problems) != 0 {
		t.Errorf("unexpected problems: %+v", md.Problems)
	}
	// Adding a second time must fail with ErrMetadataExists.
	var sink bytes.Buffer
	if err := AddExifMetadata(bytes.NewReader(withBoth.Bytes()), &sink, tiffBlock()); !errors.Is(err, isobmff.ErrMetadataExists) {
		t.Fatalf("double add err = %v, want ErrMetadataExists", err)
	}

	// Pixels still decode identically to the source.
	imgBefore, err := Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("Decode before: %v", err)
	}
	imgAfter, err := Decode(bytes.NewReader(withBoth.Bytes()))
	if err != nil {
		t.Fatalf("Decode after metadata add: %v", err)
	}
	if !imagesEqual(imgBefore, imgAfter) {
		t.Error("pixels changed after metadata add")
	}

	// Replace Exif with a different block; replace XMP too.
	newTiff := append(tiffBlock(), 0x55, 0xAA)
	var replaced bytes.Buffer
	if err := ReplaceExifMetadata(bytes.NewReader(withBoth.Bytes()), &replaced, newTiff); err != nil {
		t.Fatalf("ReplaceExifMetadata: %v", err)
	}
	var replaced2 bytes.Buffer
	newXMP := `<?xpacket begin="?"?><rdf:RDF xmlns:rdf="urn:rdf"><rdf:Description/></rdf:RDF>`
	if err := ReplaceXMPMetadata(bytes.NewReader(replaced.Bytes()), &replaced2, []byte(newXMP)); err != nil {
		t.Fatalf("ReplaceXMPMetadata: %v", err)
	}
	md2, err := ReadMetadata(bytes.NewReader(replaced2.Bytes()))
	if err != nil {
		t.Fatalf("ReadMetadata replaced: %v", err)
	}
	if !bytes.Equal(md2.ExifBlock[4:], newTiff) || !bytes.Equal(md2.XMPData, []byte(newXMP)) {
		t.Errorf("replacement did not stick: exif=%x xmp=%q", md2.ExifBlock, md2.XMPData)
	}
	imgRep, err := Decode(bytes.NewReader(replaced2.Bytes()))
	if err != nil {
		t.Fatalf("Decode replaced: %v", err)
	}
	if !imagesEqual(imgBefore, imgRep) {
		t.Error("pixels changed after metadata replace")
	}

	// Remove both; result should read back with no metadata and still
	// decode to the same pixels.
	var exifGone bytes.Buffer
	if err := RemoveExifMetadata(bytes.NewReader(replaced2.Bytes()), &exifGone); err != nil {
		t.Fatalf("RemoveExifMetadata: %v", err)
	}
	var allGone bytes.Buffer
	if err := RemoveXMPMetadata(bytes.NewReader(exifGone.Bytes()), &allGone); err != nil {
		t.Fatalf("RemoveXMPMetadata: %v", err)
	}
	md3, err := ReadMetadata(bytes.NewReader(allGone.Bytes()))
	if err != nil {
		t.Fatalf("ReadMetadata removed: %v", err)
	}
	if md3.ExifBlock != nil || md3.XMPData != nil || len(md3.Problems) != 0 {
		t.Errorf("metadata survived removal: %+v", md3)
	}
	if err := RemoveExifMetadata(bytes.NewReader(allGone.Bytes()), &sink); !errors.Is(err, isobmff.ErrMetadataNotFound) {
		t.Fatalf("remove absent err = %v, want ErrMetadataNotFound", err)
	}
	imgGone, err := Decode(bytes.NewReader(allGone.Bytes()))
	if err != nil {
		t.Fatalf("Decode removed: %v", err)
	}
	if !imagesEqual(imgBefore, imgGone) {
		t.Error("pixels changed after metadata removal")
	}
}

func TestMetadataRejectsBadPayloads(t *testing.T) {
	data := buildMetadataAVIF(t)
	var seeded bytes.Buffer
	if err := AddExifMetadata(bytes.NewReader(data), &seeded, tiffBlock()); err != nil {
		t.Fatalf("AddExifMetadata: %v", err)
	}
	var sink bytes.Buffer
	if err := ReplaceExifMetadata(bytes.NewReader(seeded.Bytes()), &sink, []byte("junk")); !errors.Is(err, isobmff.ErrMetadataInvalid) {
		t.Fatalf("bad Exif err = %v, want ErrMetadataInvalid", err)
	}
	if sink.Len() != 0 {
		t.Fatal("writer received bytes after a failed mutation")
	}
	if err := AddXMPMetadata(bytes.NewReader(data), &sink, []byte("not xml")); !errors.Is(err, isobmff.ErrMetadataInvalid) {
		t.Fatalf("bad XMP err = %v, want ErrMetadataInvalid", err)
	}
}

func imagesEqual(a, b image.Image) bool {
	ba, bb := a.Bounds(), b.Bounds()
	if ba.Dx() != bb.Dx() || ba.Dy() != bb.Dy() {
		return false
	}
	for y := ba.Min.Y; y < ba.Max.Y; y++ {
		for x := ba.Min.X; x < ba.Max.X; x++ {
			r1, g1, b1, a1 := a.At(x, y).RGBA()
			r2, g2, b2, a2 := b.At(x, y).RGBA()
			if r1 != r2 || g1 != g2 || b1 != b2 || a1 != a2 {
				return false
			}
		}
	}
	return true
}
