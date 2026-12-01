package goavif

import (
	"bytes"
	"image"
	"image/color"
	"testing"

	"github.com/KarpelesLab/goavif/isobmff"
)

// stillWithProps encodes a solid 4×6 image, parses the resulting container,
// and appends the given property boxes to ipco plus associates them with the
// primary item (ID 1) in ispe-then-props order. Existing ispe / av1C / pixi
// associations are preserved. The mutated container is re-serialized.
func stillWithProps(t *testing.T, extra ...isobmff.Box) []byte {
	t.Helper()
	src := image.NewRGBA(image.Rect(0, 0, 4, 6))
	for y := 0; y < 6; y++ {
		for x := 0; x < 4; x++ {
			src.Set(x, y, color.RGBA{R: uint8(x * 60), G: uint8(y * 40), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := Encode(&buf, src, &Options{Quality: 90}); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	ct, err := isobmff.ParseContainer(buf.Bytes())
	if err != nil {
		t.Fatalf("ParseContainer: %v", err)
	}
	// A parsed container's iloc offsets are absolute file offsets;
	// reset them to mdat-relative before re-serializing.
	ct.ResetIlocOffsets()
	iprp := findIprp(ct)
	if iprp == nil {
		t.Fatal("encoded container has no iprp")
	}
	base := len(iprp.Ipco.Properties)
	for i, p := range extra {
		iprp.Ipco.Properties = append(iprp.Ipco.Properties, p)
		idx := uint16(base + i + 1)
		for m := range iprp.Ipma {
			for e := range iprp.Ipma[m].Entries {
				if iprp.Ipma[m].Entries[e].ItemID != 1 {
					continue
				}
				iprp.Ipma[m].Entries[e].Associations = append(
					iprp.Ipma[m].Entries[e].Associations,
					isobmff.IpmaAssoc{PropertyIndex: idx})
			}
		}
	}
	out, err := ct.Encode()
	if err != nil {
		t.Fatalf("re-Encode: %v", err)
	}
	return out
}

// configAndBounds decodes data through both entry points and asserts the
// config agrees with the decoded image's bounds. It returns both.
func configAndBounds(t *testing.T, data []byte) (image.Config, image.Image) {
	t.Helper()
	cfg, err := DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	img, err := Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	b := img.Bounds()
	if cfg.Width != b.Dx() || cfg.Height != b.Dy() {
		t.Fatalf("DecodeConfig %dx%d != Decode bounds %v", cfg.Width, cfg.Height, b)
	}
	return cfg, img
}

// TestDecodeConfigMatchesDecodeRotated90 is the regression test from the
// bug report: a 4×6 coded still with an irot=90 property must report 6×4
// from both DecodeConfig and Decode.
func TestDecodeConfigMatchesDecodeRotated90(t *testing.T) {
	data := stillWithProps(t, &isobmff.Irot{Angle: 1})
	cfg, img := configAndBounds(t, data)
	if cfg.Width != 6 || cfg.Height != 4 {
		t.Fatalf("config = %dx%d, want 6x4", cfg.Width, cfg.Height)
	}
	if cfg.ColorModel != color.YCbCrModel {
		t.Errorf("color model = %T, want color.YCbCrModel", cfg.ColorModel)
	}
	if img.Bounds().Dx() != 6 || img.Bounds().Dy() != 4 {
		t.Errorf("decoded bounds = %v, want 6x4", img.Bounds())
	}
}

// TestDecodeConfigRotationAngles verifies all irot angles, including the
// 180° and 270° cases that leave / swap the axes.
func TestDecodeConfigRotationAngles(t *testing.T) {
	cases := []struct {
		angle uint8
		w, h  int
	}{
		{0, 4, 6},
		{1, 6, 4},
		{2, 4, 6},
		{3, 6, 4},
	}
	for _, c := range cases {
		data := stillWithProps(t, &isobmff.Irot{Angle: c.angle})
		cfg, _ := configAndBounds(t, data)
		if cfg.Width != c.w || cfg.Height != c.h {
			t.Errorf("irot=%d: config %dx%d, want %dx%d", c.angle, cfg.Width, cfg.Height, c.w, c.h)
		}
	}
}

// TestDecodeConfigTransformOrder verifies irot / imir combinations, where
// only the total number of axis-swapping rotations matters.
func TestDecodeConfigTransformOrder(t *testing.T) {
	cases := []struct {
		name  string
		props []isobmff.Box
		w, h  int
	}{
		{"imir-only", []isobmff.Box{&isobmff.Imir{Axis: 1}}, 4, 6},
		{"irot1-imir", []isobmff.Box{&isobmff.Irot{Angle: 1}, &isobmff.Imir{Axis: 0}}, 6, 4},
		{"imir-irot1-imir", []isobmff.Box{&isobmff.Imir{Axis: 1}, &isobmff.Irot{Angle: 1}, &isobmff.Imir{Axis: 0}}, 6, 4},
		{"irot1-irot1", []isobmff.Box{&isobmff.Irot{Angle: 1}, &isobmff.Irot{Angle: 1}}, 4, 6},
		{"irot1-irot2", []isobmff.Box{&isobmff.Irot{Angle: 1}, &isobmff.Irot{Angle: 2}}, 6, 4},
	}
	for _, c := range cases {
		data := stillWithProps(t, c.props...)
		cfg, img := configAndBounds(t, data)
		if cfg.Width != c.w || cfg.Height != c.h {
			t.Errorf("%s: config %dx%d, want %dx%d", c.name, cfg.Width, cfg.Height, c.w, c.h)
		}
		if img.Bounds().Dx() != c.w || img.Bounds().Dy() != c.h {
			t.Errorf("%s: decode %v, want %dx%d", c.name, img.Bounds(), c.w, c.h)
		}
	}
}

// TestDecodeConfigClap verifies a clean-aperture crop shrinks the reported
// dimensions consistently with Decode.
func TestDecodeConfigClap(t *testing.T) {
	// Crop to 2×4 centered on the 4×6 coded image.
	clap := &isobmff.Clap{
		CleanApertureWidthN: 2, CleanApertureWidthD: 1,
		CleanApertureHeightN: 4, CleanApertureHeightD: 1,
		HorizOffN: 0, HorizOffD: 1,
		VertOffN: 0, VertOffD: 1,
	}
	data := stillWithProps(t, clap)
	cfg, _ := configAndBounds(t, data)
	if cfg.Width != 2 || cfg.Height != 4 {
		t.Fatalf("config = %dx%d, want 2x4", cfg.Width, cfg.Height)
	}
}

// TestDecodeConfigClapThenRotate verifies clap is applied before irot:
// a 2×4 aperture rotated 90° becomes 4×2.
func TestDecodeConfigClapThenRotate(t *testing.T) {
	clap := &isobmff.Clap{
		CleanApertureWidthN: 2, CleanApertureWidthD: 1,
		CleanApertureHeightN: 4, CleanApertureHeightD: 1,
		HorizOffN: 0, HorizOffD: 1,
		VertOffN: 0, VertOffD: 1,
	}
	data := stillWithProps(t, clap, &isobmff.Irot{Angle: 1})
	cfg, _ := configAndBounds(t, data)
	if cfg.Width != 4 || cfg.Height != 2 {
		t.Fatalf("config = %dx%d, want 4x2", cfg.Width, cfg.Height)
	}
}

// TestDecodeConfigRejectsInvalidClap verifies malformed clean-aperture
// boxes surface as errors instead of silently wrong dimensions.
func TestDecodeConfigRejectsInvalidClap(t *testing.T) {
	cases := []struct {
		name string
		clap *isobmff.Clap
	}{
		{"zero-width-denom", &isobmff.Clap{
			CleanApertureWidthN: 2, CleanApertureWidthD: 0,
			CleanApertureHeightN: 4, CleanApertureHeightD: 1,
			HorizOffN: 0, HorizOffD: 1, VertOffN: 0, VertOffD: 1,
		}},
		{"negative-height-denom", &isobmff.Clap{
			CleanApertureWidthN: 2, CleanApertureWidthD: 1,
			CleanApertureHeightN: 4, CleanApertureHeightD: -1,
			HorizOffN: 0, HorizOffD: 1, VertOffN: 0, VertOffD: 1,
		}},
		{"zero-width", &isobmff.Clap{
			CleanApertureWidthN: 0, CleanApertureWidthD: 1,
			CleanApertureHeightN: 4, CleanApertureHeightD: 1,
			HorizOffN: 0, HorizOffD: 1, VertOffN: 0, VertOffD: 1,
		}},
		{"exceeds-image", &isobmff.Clap{
			CleanApertureWidthN: 8, CleanApertureWidthD: 1,
			CleanApertureHeightN: 6, CleanApertureHeightD: 1,
			HorizOffN: 0, HorizOffD: 1, VertOffN: 0, VertOffD: 1,
		}},
	}
	for _, c := range cases {
		data := stillWithProps(t, c.clap)
		if _, err := DecodeConfig(bytes.NewReader(data)); err == nil {
			t.Errorf("%s: DecodeConfig accepted invalid clap", c.name)
		}
		if _, err := Decode(bytes.NewReader(data)); err == nil {
			t.Errorf("%s: Decode accepted invalid clap", c.name)
		}
	}
}

// TestDecodeConfigGridMatchesDecode verifies a grid primary reports the
// composited output size and the color.RGBAModel Decode actually returns.
func TestDecodeConfigGridMatchesDecode(t *testing.T) {
	const tw, th = 64, 64
	tiles := make([]image.Image, 4)
	for i := range tiles {
		img := image.NewRGBA(image.Rect(0, 0, tw, th))
		for y := 0; y < th; y++ {
			for x := 0; x < tw; x++ {
				img.Set(x, y, color.RGBA{R: uint8(50 + i*50), G: 64, B: 32, A: 255})
			}
		}
		tiles[i] = img
	}
	var buf bytes.Buffer
	if err := EncodeGrid(&buf, tiles, 2, 2, tw*2, th*2, &Options{Quality: 90}); err != nil {
		t.Fatalf("EncodeGrid: %v", err)
	}
	cfg, img := configAndBounds(t, buf.Bytes())
	if cfg.Width != tw*2 || cfg.Height != th*2 {
		t.Errorf("grid config %dx%d, want %dx%d", cfg.Width, cfg.Height, tw*2, th*2)
	}
	if _, ok := img.(*image.RGBA); !ok {
		t.Fatalf("grid decode type %T, want *image.RGBA", img)
	}
	if cfg.ColorModel != color.RGBAModel {
		t.Errorf("grid color model = %T, want color.RGBAModel", cfg.ColorModel)
	}
}

// TestDecodeConfigGridRotation verifies transforms on a grid primary also
// swap the reported axes.
func TestDecodeConfigGridRotation(t *testing.T) {
	const tw, th = 64, 64
	tiles := make([]image.Image, 2)
	for i := range tiles {
		tiles[i] = image.NewRGBA(image.Rect(0, 0, tw, th))
	}
	var buf bytes.Buffer
	if err := EncodeGrid(&buf, tiles, 2, 1, tw*2, th, &Options{Quality: 90}); err != nil {
		t.Fatalf("EncodeGrid: %v", err)
	}
	// Re-parse, attach irot=1 to the grid item (ID 1), re-serialize.
	ct, err := isobmff.ParseContainer(buf.Bytes())
	if err != nil {
		t.Fatalf("ParseContainer: %v", err)
	}
	ct.ResetIlocOffsets()
	iprp := findIprp(ct)
	iprp.Ipco.Properties = append(iprp.Ipco.Properties, &isobmff.Irot{Angle: 1})
	idx := uint16(len(iprp.Ipco.Properties))
	for m := range iprp.Ipma {
		for e := range iprp.Ipma[m].Entries {
			if iprp.Ipma[m].Entries[e].ItemID == 1 {
				iprp.Ipma[m].Entries[e].Associations = append(
					iprp.Ipma[m].Entries[e].Associations,
					isobmff.IpmaAssoc{PropertyIndex: idx})
			}
		}
	}
	out, err := ct.Encode()
	if err != nil {
		t.Fatalf("re-Encode: %v", err)
	}
	cfg, _ := configAndBounds(t, out)
	if cfg.Width != th || cfg.Height != tw*2 {
		t.Fatalf("grid rotated config %dx%d, want %dx%d", cfg.Width, cfg.Height, th, tw*2)
	}
}

// TestDecodeConfigHBDModel verifies high-bit-depth stills report the
// RGBA64 model Decode returns, and alpha images report NRGBA.
func TestDecodeConfigHBDModel(t *testing.T) {
	src := image.NewNRGBA64(image.Rect(0, 0, 64, 64))
	for i := 6; i < len(src.Pix); i += 8 {
		src.Pix[i], src.Pix[i+1] = 0xFF, 0xFF // opaque so no alpha item
	}
	var buf bytes.Buffer
	if err := Encode(&buf, src, &Options{Quality: 80}); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	cfg, err := DecodeConfig(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	if cfg.ColorModel != color.RGBA64Model {
		t.Errorf("HBD color model = %T, want color.RGBA64Model", cfg.ColorModel)
	}
}

// TestDecodeConfigIgnoresNonPrimaryItemProps verifies a transform attached
// only to a non-primary item does not affect the primary's reported size.
func TestDecodeConfigIgnoresNonPrimaryItemProps(t *testing.T) {
	// Encode an image with alpha: primary = item 1, alpha = item 2.
	src := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := 3; i < len(src.Pix); i += 4 {
		src.Pix[i] = 0x80 // non-opaque so alpha is emitted
	}
	var buf bytes.Buffer
	if err := Encode(&buf, src, &Options{Quality: 80, Alpha: true}); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	ct, err := isobmff.ParseContainer(buf.Bytes())
	if err != nil {
		t.Fatalf("ParseContainer: %v", err)
	}
	ct.ResetIlocOffsets()
	iprp := findIprp(ct)
	// irot attached only to the alpha item (ID 2).
	iprp.Ipco.Properties = append(iprp.Ipco.Properties, &isobmff.Irot{Angle: 1})
	idx := uint16(len(iprp.Ipco.Properties))
	attached := false
	for m := range iprp.Ipma {
		for e := range iprp.Ipma[m].Entries {
			if iprp.Ipma[m].Entries[e].ItemID == 2 {
				iprp.Ipma[m].Entries[e].Associations = append(
					iprp.Ipma[m].Entries[e].Associations,
					isobmff.IpmaAssoc{PropertyIndex: idx})
				attached = true
			}
		}
	}
	if !attached {
		t.Fatal("alpha item not found in ipma")
	}
	out, err := ct.Encode()
	if err != nil {
		t.Fatalf("re-Encode: %v", err)
	}
	cfg, err := DecodeConfig(bytes.NewReader(out))
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	if cfg.Width != 8 || cfg.Height != 8 {
		t.Fatalf("config %dx%d, want 8x8 (alpha irot must be ignored)", cfg.Width, cfg.Height)
	}
	if cfg.ColorModel != color.NRGBAModel {
		t.Errorf("alpha color model = %T, want color.NRGBAModel", cfg.ColorModel)
	}
}

// TestDecodeConfigInvalidPropertyIndex verifies an out-of-range property
// association is an error, not a silently ignored property.
func TestDecodeConfigInvalidPropertyIndex(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 8, 8))
	var buf bytes.Buffer
	if err := Encode(&buf, src, nil); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	ct, err := isobmff.ParseContainer(buf.Bytes())
	if err != nil {
		t.Fatalf("ParseContainer: %v", err)
	}
	ct.ResetIlocOffsets()
	iprp := findIprp(ct)
	bad := uint16(len(iprp.Ipco.Properties) + 5)
	for m := range iprp.Ipma {
		for e := range iprp.Ipma[m].Entries {
			if iprp.Ipma[m].Entries[e].ItemID == 1 {
				iprp.Ipma[m].Entries[e].Associations = append(
					iprp.Ipma[m].Entries[e].Associations,
					isobmff.IpmaAssoc{PropertyIndex: bad})
			}
		}
	}
	out, err := ct.Encode()
	if err != nil {
		t.Fatalf("re-Encode: %v", err)
	}
	if _, err := DecodeConfig(bytes.NewReader(out)); err == nil {
		t.Fatal("DecodeConfig accepted an out-of-range property index")
	}
}

// TestDecodeConfigRejectsOverflowingDimensions verifies absurd ispe extents
// are rejected rather than reported as a config.
func TestDecodeConfigRejectsOverflowingDimensions(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 8, 8))
	var buf bytes.Buffer
	if err := Encode(&buf, src, nil); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	ct, err := isobmff.ParseContainer(buf.Bytes())
	if err != nil {
		t.Fatalf("ParseContainer: %v", err)
	}
	ct.ResetIlocOffsets()
	iprp := findIprp(ct)
	for _, p := range iprp.Ipco.Properties {
		if ispe, ok := p.(*isobmff.Ispe); ok && ispe.Width == 8 {
			ispe.Width = 0xFFFFFFFF
			ispe.Height = 0xFFFFFFFF
		}
	}
	out, err := ct.Encode()
	if err != nil {
		t.Fatalf("re-Encode: %v", err)
	}
	if _, err := DecodeConfig(bytes.NewReader(out)); err == nil {
		t.Fatal("DecodeConfig accepted 0xFFFFFFFF x 0xFFFFFFFF ispe")
	}
}
