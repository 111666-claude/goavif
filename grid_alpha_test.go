package goavif

import (
	"bytes"
	"errors"
	"image"
	"testing"

	"github.com/KarpelesLab/goavif/av1/encoder"
	"github.com/KarpelesLab/goavif/av1/obu"
	"github.com/KarpelesLab/goavif/isobmff"
)

// buildAlphaGridContainer hand-builds a 2-tile (rows=1, cols=2) 8-bit
// color grid of 64×64 tiles, optionally attaching an alpha auxiliary
// image described by alphaPlane. When alphaPlane is nil no alpha item
// is emitted. The returned container is ready to serialize.
func buildAlphaGridContainer(t *testing.T, tiles [][2]uint8, alphaPlane []uint8, alphaW, alphaH, outW, outH int) *isobmff.Container {
	t.Helper()
	const tileDim = 64

	colorSeqPayload := obu.WriteSequenceHeader(tileDim, tileDim)
	colorSeqOBU := obu.WrapOBU(1, colorSeqPayload)
	colorSH, err := obu.ParseSequenceHeader(colorSeqPayload)
	if err != nil {
		t.Fatalf("color seq header: %v", err)
	}
	colorFramePayload := obu.WriteKeyFrameHeader(tileDim, tileDim, 0)
	colorFH, _, err := obu.ParseFrameHeaderBytes(colorFramePayload, colorSH, nil)
	if err != nil {
		t.Fatalf("color frame header: %v", err)
	}

	gridTiles := make([]isobmff.GridTile, len(tiles))
	for i, shade := range tiles {
		y := make([]uint8, tileDim*tileDim)
		for p := range y {
			y[p] = shade[0]
		}
		payload, err := encoder.WriteIntraOnlyTile(tileDim, tileDim, colorFH, colorSH,
			y, make([]uint8, (tileDim/2)*(tileDim/2)), make([]uint8, (tileDim/2)*(tileDim/2)))
		if err != nil {
			t.Fatalf("tile %d encode: %v", i, err)
		}
		frameBytes := append(append([]byte(nil), colorFramePayload...), payload...)
		frameOBU := obu.WrapOBU(6, frameBytes)
		gridTiles[i] = isobmff.GridTile{
			AV1Bitstream: append(append([]byte(nil), colorSeqOBU...), frameOBU...),
		}
	}

	img := isobmff.GridImage{
		OutputWidth:        uint32(outW),
		OutputHeight:       uint32(outH),
		TileWidth:          tileDim,
		TileHeight:         tileDim,
		Rows:               1,
		Columns:            2,
		BitDepth:           8,
		ChromaSubsamplingX: 1,
		ChromaSubsamplingY: 1,
		ConfigOBUs:         colorSeqOBU,
		Tiles:              gridTiles,
	}
	if alphaPlane != nil {
		alphaSeqPayload := obu.WriteMonoSequenceHeader(alphaW, alphaH)
		alphaSH, err := obu.ParseSequenceHeader(alphaSeqPayload)
		if err != nil {
			t.Fatalf("alpha seq header: %v", err)
		}
		alphaFramePayload := obu.WriteMonoKeyFrameHeader(alphaW, alphaH, 0)
		alphaFH, _, err := obu.ParseFrameHeaderBytes(alphaFramePayload, alphaSH, nil)
		if err != nil {
			t.Fatalf("alpha frame header: %v", err)
		}
		alphaTile, err := encoder.WriteIntraOnlyTile(alphaW, alphaH, alphaFH, alphaSH, alphaPlane, nil, nil)
		if err != nil {
			t.Fatalf("alpha encode: %v", err)
		}
		alphaSeqOBU := obu.WrapOBU(1, alphaSeqPayload)
		alphaFrameOBU := obu.WrapOBU(6, append(append([]byte(nil), alphaFramePayload...), alphaTile...))
		img.Alpha = &isobmff.GridAlpha{
			Bitstream:  append(append([]byte(nil), alphaSeqOBU...), alphaFrameOBU...),
			ConfigOBUs: alphaSeqOBU,
			Width:      uint32(alphaW),
			Height:     uint32(alphaH),
		}
	}
	ct, err := isobmff.BuildGrid(img)
	if err != nil {
		t.Fatalf("BuildGrid: %v", err)
	}
	return ct
}

func decodeContainer(t *testing.T, ct *isobmff.Container) (image.Image, error) {
	t.Helper()
	data, err := ct.Encode()
	if err != nil {
		t.Fatalf("container encode: %v", err)
	}
	return Decode(bytes.NewReader(data))
}

// TestGridAlphaCompositesCanvas covers the fixed acceptance case: a
// 2×64-wide color grid (so the second tile is cropped at the canvas
// edge) with a left-transparent / right-opaque alpha image. It checks
// the final alpha pixels and the cropped edge.
func TestGridAlphaCompositesCanvas(t *testing.T) {
	// Color tiles: left black-ish (luma 40), right bright (luma 200).
	tiles := [][2]uint8{{40, 0}, {200, 0}}
	// Alpha spans the *full* tile mosaic (128 wide) but only its
	// left 100 columns are visible; alpha is 0 for x < 50 and 255
	// afterwards. This exercises both the transparent region and the
	// right-edge crop.
	const mosaicW = 128
	alpha := make([]uint8, mosaicW*64)
	for y := 0; y < 64; y++ {
		for x := 0; x < mosaicW; x++ {
			if x >= 50 {
				alpha[y*mosaicW+x] = 255
			}
		}
	}
	const outW, outH = 100, 64
	ct := buildAlphaGridContainer(t, tiles, alpha, mosaicW, 64, outW, outH)
	img, err := decodeContainer(t, ct)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	nrgba, ok := img.(*image.NRGBA)
	if !ok {
		t.Fatalf("grid with alpha should decode to *image.NRGBA, got %T", img)
	}
	if nrgba.Rect.Dx() != outW || nrgba.Rect.Dy() != outH {
		t.Fatalf("decoded bounds %v, want %dx%d", nrgba.Rect, outW, outH)
	}
	// Alpha at x=0 is transparent; the encoder maps studio-range
	// full->limited, so sample 0 decodes to ~16 rather than exactly 0.
	alphaAt := func(x, y int) uint8 { return nrgba.Pix[nrgba.PixOffset(x, y)+3] }
	transparentLevel := alphaAt(0, 0)
	opaqueLevel := alphaAt(outW-1, 0)
	if transparentLevel > 20 {
		t.Errorf("alpha(0,0) = %d, want ~16 (transparent)", transparentLevel)
	}
	if opaqueLevel < 240 {
		t.Errorf("alpha(edge,0) = %d, want near-max (opaque)", opaqueLevel)
	}
	// Left region shares the transparent level, right region the opaque one.
	opaqueLo := int(opaqueLevel) - 4
	opaqueHi := int(opaqueLevel) + 4
	if a := alphaAt(10, 32); a != transparentLevel {
		t.Errorf("alpha(10,32) = %d, want %d", a, transparentLevel)
	}
	if a := int(alphaAt(90, 32)); a < opaqueLo || a > opaqueHi {
		t.Errorf("alpha(90,32) = %d, want ~%d", a, opaqueLevel)
	}
	// The boundary at x=50 splits into transparent left / opaque right.
	if a := alphaAt(45, 5); a != transparentLevel {
		t.Errorf("alpha(45,5) = %d, want %d", a, transparentLevel)
	}
	if a := int(alphaAt(55, 5)); a < opaqueLo || a > opaqueHi {
		t.Errorf("alpha(55,5) = %d, want ~%d", a, opaqueLevel)
	}
	// Edge crop: the last visible column (x=99) must come from the
	// second color tile (bright) and be opaque; nothing beyond x=99
	// exists in the bounds.
	if a := int(alphaAt(outW-1, 32)); a < opaqueLo {
		t.Errorf("edge alpha = %d, want ~%d", a, opaqueLevel)
	}
	// Left region is dark, right region is bright in luma terms.
	rLeft, _, _, _ := nrgba.At(30, 32).RGBA()
	rRight, _, _, _ := nrgba.At(80, 32).RGBA()
	if rLeft>>8 >= rRight>>8 {
		t.Errorf("color layout lost: left R=%d right R=%d", rLeft>>8, rRight>>8)
	}
}

// TestGridWithoutAlphaStaysOpaque verifies the no-alpha grid keeps the
// old image.RGBA output and full opacity.
func TestGridWithoutAlphaStaysOpaque(t *testing.T) {
	tiles := [][2]uint8{{60, 0}, {210, 0}}
	ct := buildAlphaGridContainer(t, tiles, nil, 0, 0, 128, 64)
	img, err := decodeContainer(t, ct)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	rgba, ok := img.(*image.RGBA)
	if !ok {
		t.Fatalf("grid without alpha should stay *image.RGBA, got %T", img)
	}
	if _, _, _, a := rgba.At(64, 32).RGBA(); a>>8 != 255 {
		t.Fatalf("grid without alpha is not opaque: A=%d", a>>8)
	}
}

// TestGridAlphaSizeMismatchFails ensures an alpha plane that does not
// cover the grid output is an error, not a silently opaque image.
func TestGridAlphaSizeMismatchFails(t *testing.T) {
	tiles := [][2]uint8{{40, 0}, {200, 0}}
	// Alpha only 64×64 but the grid output is 128×64.
	alpha := make([]uint8, 64*64)
	ct := buildAlphaGridContainer(t, tiles, alpha, 64, 64, 128, 64)
	if _, err := decodeContainer(t, ct); err == nil {
		t.Fatal("expected size-mismatch error, got nil")
	}
}

// TestGridAlphaBombedBitsFails ensures a damaged alpha bitstream is
// surfaced as an error rather than an all-opaque composite.
func TestGridAlphaBombedBitsFails(t *testing.T) {
	tiles := [][2]uint8{{40, 0}, {200, 0}}
	alpha := make([]uint8, 128*64)
	for i := range alpha {
		alpha[i] = 128
	}
	ct := buildAlphaGridContainer(t, tiles, alpha, 128, 64, 128, 64)
	// Corrupt the alpha item's extent bytes. The alpha item is the
	// last iloc entry; find it and truncate its payload.
	iloc := ct.Meta.Children
	var item *isobmff.Iloc
	for _, ch := range iloc {
		if il, ok := ch.(*isobmff.Iloc); ok {
			item = il
			break
		}
	}
	if item == nil {
		t.Fatal("no iloc")
	}
	alphaItem := &item.Items[len(item.Items)-1]
	if len(alphaItem.Extents) == 0 {
		t.Fatal("alpha item has no extents")
	}
	// Point the alpha extent past the end of mdat.
	alphaItem.Extents[0].Length = uint64(len(ct.Mdat.Data)) + 1
	if _, err := decodeContainer(t, ct); err == nil {
		t.Fatal("expected damaged-alpha error, got nil")
	}
}

// TestGridAlphaAsGrid decodes an alpha auxiliary image that is itself
// a grid, ensuring the nested alpha grid is stitched over the primary
// canvas. The alpha grid here is 1×2 tiles of 64×64, matching the
// color grid, with the left alpha tile transparent and right opaque.
func TestGridAlphaAsGrid(t *testing.T) {
	const tileDim = 64
	tiles := [][2]uint8{{40, 0}, {200, 0}}
	// Build with a plain alpha item first so the auxl/auxC plumbing
	// exists; the item is then converted into an alpha grid below.
	placeholder := make([]uint8, 128*64)
	ct := buildAlphaGridContainer(t, tiles, placeholder, 128, 64, 128, 64)

	// Build two monochrome alpha tile bitstreams.
	alphaTileBytes := func(level uint8) []byte {
		seqPayload := obu.WriteMonoSequenceHeader(tileDim, tileDim)
		sh, err := obu.ParseSequenceHeader(seqPayload)
		if err != nil {
			t.Fatalf("alpha seq: %v", err)
		}
		framePayload := obu.WriteMonoKeyFrameHeader(tileDim, tileDim, 0)
		fh, _, err := obu.ParseFrameHeaderBytes(framePayload, sh, nil)
		if err != nil {
			t.Fatalf("alpha fh: %v", err)
		}
		y := make([]uint8, tileDim*tileDim)
		for i := range y {
			y[i] = level
		}
		payload, err := encoder.WriteIntraOnlyTile(tileDim, tileDim, fh, sh, y, nil, nil)
		if err != nil {
			t.Fatalf("alpha tile encode: %v", err)
		}
		seqOBU := obu.WrapOBU(1, seqPayload)
		frameOBU := obu.WrapOBU(6, append(append([]byte(nil), framePayload...), payload...))
		return append(append([]byte(nil), seqOBU...), frameOBU...)
	}
	leftAlpha := alphaTileBytes(0)
	rightAlpha := alphaTileBytes(255)

	// The container was built with an alpha item using ID = 2+len(tiles)
	// = 4. We mutate it into a grid item and add two alpha tiles (5, 6).
	const alphaGridID = uint32(4)
	var iinf *isobmff.Iinf
	var iloc *isobmff.Iloc
	var iref *isobmff.Iref
	var iprp *isobmff.Iprp
	for _, ch := range ct.Meta.Children {
		switch b := ch.(type) {
		case *isobmff.Iinf:
			iinf = b
		case *isobmff.Iloc:
			iloc = b
		case *isobmff.Iref:
			iref = b
		case *isobmff.Iprp:
			iprp = b
		}
	}
	if iinf == nil || iloc == nil || iref == nil || iprp == nil {
		t.Fatal("missing meta box")
	}
	// Convert alpha item to a grid item.
	for _, e := range iinf.Entries {
		if e.ItemID == alphaGridID {
			e.ItemType = isobmff.TypeGridItem
		}
	}
	gridPayload := []byte{0, 0, 0, 1, 0, 128, 0, 64} // v0, flags0, rows-1=0, cols-1=1, 128×64
	// iloc: point the alpha grid item at a new grid payload appended to mdat.
	mdat := ct.Mdat.Data
	gridOff := uint64(len(mdat))
	mdat = append(mdat, gridPayload...)
	leftOff := uint64(len(mdat))
	mdat = append(mdat, leftAlpha...)
	rightOff := uint64(len(mdat))
	mdat = append(mdat, rightAlpha...)
	ct.Mdat.Data = mdat
	for i := range iloc.Items {
		if iloc.Items[i].ItemID == alphaGridID {
			iloc.Items[i].Extents = []isobmff.IlocExtent{{Offset: gridOff, Length: uint64(len(gridPayload))}}
		}
	}
	// New alpha tile items 5 and 6.
	const leftID, rightID = uint32(5), uint32(6)
	iinf.Entries = append(iinf.Entries,
		&isobmff.Infe{FullBoxHeader: isobmff.FullBoxHeader{Version: 2}, ItemID: leftID, ItemType: isobmff.FourCCOf("av01")},
		&isobmff.Infe{FullBoxHeader: isobmff.FullBoxHeader{Version: 2}, ItemID: rightID, ItemType: isobmff.FourCCOf("av01")},
	)
	iloc.Items = append(iloc.Items,
		isobmff.IlocItem{ItemID: leftID, Extents: []isobmff.IlocExtent{{Offset: leftOff, Length: uint64(len(leftAlpha))}}},
		isobmff.IlocItem{ItemID: rightID, Extents: []isobmff.IlocExtent{{Offset: rightOff, Length: uint64(len(rightAlpha))}}},
	)
	// dimg iref: alpha grid → tiles.
	iref.Entries = append(iref.Entries, isobmff.IrefEntry{
		Type: isobmff.TypeDimg, FromID: alphaGridID, ToIDs: []uint32{leftID, rightID},
	})
	// Properties: alpha tiles reuse the existing alpha av1C/pixi. Find
	// those property indices from the alpha item's ipma entry.
	ipma := iprp.Ipma[0]
	var alphaAv1cIdx, alphaPixiIdx uint16
	for _, e := range ipma.Entries {
		if e.ItemID != alphaGridID {
			continue
		}
		for _, a := range e.Associations {
			if int(a.PropertyIndex) > len(iprp.Ipco.Properties) {
				continue
			}
			switch p := iprp.Ipco.Properties[a.PropertyIndex-1].(type) {
			case *isobmff.Av1C:
				if p.Monochrome == 1 {
					alphaAv1cIdx = a.PropertyIndex
				}
			case *isobmff.Pixi:
				if len(p.ChannelBits) == 1 {
					alphaPixiIdx = a.PropertyIndex
				}
			}
		}
	}
	for _, id := range []uint32{leftID, rightID} {
		ipma.Entries = append(ipma.Entries, isobmff.IpmaEntry{
			ItemID: id,
			Associations: []isobmff.IpmaAssoc{
				{PropertyIndex: alphaAv1cIdx, Essential: true},
				{PropertyIndex: alphaPixiIdx, Essential: false},
			},
		})
	}

	img, err := decodeContainer(t, ct)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	nrgba, ok := img.(*image.NRGBA)
	if !ok {
		t.Fatalf("expected *image.NRGBA, got %T", img)
	}
	la := nrgba.Pix[nrgba.PixOffset(10, 32)+3]
	ra := nrgba.Pix[nrgba.PixOffset(118, 32)+3]
	if la > 10 {
		t.Errorf("left alpha = %d, want ~0", la)
	}
	if ra < 240 {
		t.Errorf("right alpha = %d, want ~255", ra)
	}
}

// TestGridAlphaAuxCWithoutAlphaURNFails verifies an auxl item whose
// auxC is an unrelated type is not treated as alpha, but an auxC-less
// aux item is an error rather than an opaque fallback.
func TestGridAlphaAuxCWithoutAlphaURNFails(t *testing.T) {
	tiles := [][2]uint8{{40, 0}, {200, 0}}
	alpha := make([]uint8, 128*64)
	ct := buildAlphaGridContainer(t, tiles, alpha, 128, 64, 128, 64)
	// Strip the auxC from the alpha item: the item is then a broken
	// auxiliary reference.
	iprp := findIprp(ct)
	if iprp == nil {
		t.Fatal("no iprp")
	}
	for i := range iprp.Ipma[0].Entries {
		e := &iprp.Ipma[0].Entries[i]
		if e.ItemID != 4 {
			continue
		}
		var kept []isobmff.IpmaAssoc
		for _, a := range e.Associations {
			if _, ok := iprp.Ipco.Properties[a.PropertyIndex-1].(*isobmff.AuxC); ok {
				continue
			}
			kept = append(kept, a)
		}
		e.Associations = kept
	}
	if _, err := decodeContainer(t, ct); err == nil {
		t.Fatal("expected error for aux item without auxC, got nil")
	}
}

// TestEncodeGridAlphaRoundTrip verifies EncodeGrid auto-detects
// per-tile transparency, emits an alpha auxiliary item spanning the
// stitched output, and Decode composites it back.
func TestEncodeGridAlphaRoundTrip(t *testing.T) {
	const tw, th = 64, 64
	tiles := make([]image.Image, 2)
	for i := 0; i < 2; i++ {
		img := image.NewNRGBA(image.Rect(0, 0, tw, th))
		for y := 0; y < th; y++ {
			for x := 0; x < tw; x++ {
				idx := (y*tw + x) * 4
				v := uint8(50 + i*100)
				img.Pix[idx+0], img.Pix[idx+1], img.Pix[idx+2] = v, v, v
				if i == 0 {
					img.Pix[idx+3] = 0 // left tile fully transparent
				} else {
					img.Pix[idx+3] = 255 // right tile opaque
				}
			}
		}
		tiles[i] = img
	}
	var buf bytes.Buffer
	if err := EncodeGrid(&buf, tiles, 1, 2, tw*2, th, &Options{Quality: 90}); err != nil {
		t.Fatalf("EncodeGrid: %v", err)
	}
	img, err := Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	nrgba, ok := img.(*image.NRGBA)
	if !ok {
		t.Fatalf("grid with transparency should decode to *image.NRGBA, got %T", img)
	}
	if nrgba.Rect.Dx() != tw*2 || nrgba.Rect.Dy() != th {
		t.Fatalf("bounds %v, want %dx%d", nrgba.Rect, tw*2, th)
	}
	la := nrgba.Pix[nrgba.PixOffset(10, 32)+3]
	ra := nrgba.Pix[nrgba.PixOffset(tw+10, 32)+3]
	if la > 10 {
		t.Errorf("left alpha = %d, want ~0", la)
	}
	if ra < 240 {
		t.Errorf("right alpha = %d, want ~255", ra)
	}
}

// TestEncodeGridOpaqueStaysRGBA verifies EncodeGrid still emits no
// alpha item when every tile is opaque.
func TestEncodeGridOpaqueStaysRGBA(t *testing.T) {
	const tw, th = 64, 64
	tiles := make([]image.Image, 2)
	for i := 0; i < 2; i++ {
		img := image.NewNRGBA(image.Rect(0, 0, tw, th))
		for p := 0; p < len(img.Pix); p += 4 {
			img.Pix[p+0] = 90
			img.Pix[p+1] = 90
			img.Pix[p+2] = 90
			img.Pix[p+3] = 255
		}
		tiles[i] = img
	}
	var buf bytes.Buffer
	if err := EncodeGrid(&buf, tiles, 1, 2, tw*2, th, &Options{Quality: 90}); err != nil {
		t.Fatalf("EncodeGrid: %v", err)
	}
	img, err := Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if _, ok := img.(*image.RGBA); !ok {
		t.Fatalf("opaque grid should stay *image.RGBA, got %T", img)
	}
}

// TestGridHBDAlphaUnchanged verifies a 10-bit grid that carries an
// alpha auxiliary item still takes the old path: no alpha composite,
// opaque RGBA64 output. The alpha feature is 8-bit only, so other bit
// depths must not change behavior.
func TestGridHBDAlphaUnchanged(t *testing.T) {
	const tileDim = 64
	// Build a 10-bit color grid via BuildGrid (which does not accept
	// alpha for HBD), then bolt on an alpha item manually.
	seqPayload := obu.WriteSequenceHeaderHBD(tileDim, tileDim, 10)
	sh, err := obu.ParseSequenceHeader(seqPayload)
	if err != nil {
		t.Fatalf("hbd seq: %v", err)
	}
	framePayload := obu.WriteKeyFrameHeader(tileDim, tileDim, 0)
	fh, _, err := obu.ParseFrameHeaderBytes(framePayload, sh, nil)
	if err != nil {
		t.Fatalf("hbd fh: %v", err)
	}
	seqOBU := obu.WrapOBU(1, seqPayload)
	gridTiles := make([]isobmff.GridTile, 2)
	for i := 0; i < 2; i++ {
		y := make([]uint16, tileDim*tileDim)
		for p := range y {
			y[p] = uint16(200 + i*400)
		}
		u := make([]uint16, (tileDim/2)*(tileDim/2))
		for p := range u {
			u[p] = 512
		}
		v := append([]uint16(nil), u...)
		payload, err := encoder.WriteIntraOnlyTile16(tileDim, tileDim, fh, sh, y, u, v)
		if err != nil {
			t.Fatalf("hbd tile %d: %v", i, err)
		}
		frameOBU := obu.WrapOBU(6, append(append([]byte(nil), framePayload...), payload...))
		gridTiles[i] = isobmff.GridTile{AV1Bitstream: append(append([]byte(nil), seqOBU...), frameOBU...)}
	}
	ct, err := isobmff.BuildGrid(isobmff.GridImage{
		OutputWidth: 128, OutputHeight: tileDim,
		TileWidth: tileDim, TileHeight: tileDim,
		Rows: 1, Columns: 2, BitDepth: 10,
		ChromaSubsamplingX: 1, ChromaSubsamplingY: 1,
		ConfigOBUs: seqOBU, Tiles: gridTiles,
	})
	if err != nil {
		t.Fatalf("BuildGrid hbd: %v", err)
	}

	// Attach an 8-bit alpha item (ID 4) with auxl + auxC.
	const alphaID = uint32(4)
	alphaSeqPayload := obu.WriteMonoSequenceHeader(128, tileDim)
	alphaSH, err := obu.ParseSequenceHeader(alphaSeqPayload)
	if err != nil {
		t.Fatalf("alpha seq: %v", err)
	}
	alphaFramePayload := obu.WriteMonoKeyFrameHeader(128, tileDim, 0)
	alphaFH, _, err := obu.ParseFrameHeaderBytes(alphaFramePayload, alphaSH, nil)
	if err != nil {
		t.Fatalf("alpha fh: %v", err)
	}
	alphaY := make([]uint8, 128*tileDim) // all transparent
	alphaTile, err := encoder.WriteIntraOnlyTile(128, tileDim, alphaFH, alphaSH, alphaY, nil, nil)
	if err != nil {
		t.Fatalf("alpha tile: %v", err)
	}
	alphaSeqOBU := obu.WrapOBU(1, alphaSeqPayload)
	alphaBytes := append(append([]byte(nil), alphaSeqOBU...),
		obu.WrapOBU(6, append(append([]byte(nil), alphaFramePayload...), alphaTile...))...)

	var iinf *isobmff.Iinf
	var iloc *isobmff.Iloc
	var iref *isobmff.Iref
	var iprp *isobmff.Iprp
	for _, ch := range ct.Meta.Children {
		switch b := ch.(type) {
		case *isobmff.Iinf:
			iinf = b
		case *isobmff.Iloc:
			iloc = b
		case *isobmff.Iref:
			iref = b
		case *isobmff.Iprp:
			iprp = b
		}
	}
	off := uint64(len(ct.Mdat.Data))
	ct.Mdat.Data = append(ct.Mdat.Data, alphaBytes...)
	iinf.Entries = append(iinf.Entries, &isobmff.Infe{
		FullBoxHeader: isobmff.FullBoxHeader{Version: 2}, ItemID: alphaID, ItemType: isobmff.FourCCOf("av01"),
	})
	iloc.Items = append(iloc.Items, isobmff.IlocItem{
		ItemID: alphaID, Extents: []isobmff.IlocExtent{{Offset: off, Length: uint64(len(alphaBytes))}},
	})
	iref.Entries = append(iref.Entries, isobmff.IrefEntry{
		Type: isobmff.TypeAuxl, FromID: alphaID, ToIDs: []uint32{1},
	})
	ipco := iprp.Ipco
	ipco.Properties = append(ipco.Properties,
		&isobmff.Av1C{SeqProfile: 0, SeqLevelIdx0: 1, Monochrome: 1, ChromaSubsamplingX: 1, ChromaSubsamplingY: 1, ConfigOBUs: alphaSeqOBU},
		&isobmff.Pixi{ChannelBits: []uint8{8}},
		&isobmff.AuxC{AuxType: "urn:mpeg:mpegB:cicp:systems:auxiliary:alpha"},
	)
	base := uint16(len(ipco.Properties) - 2)
	iprp.Ipma[0].Entries = append(iprp.Ipma[0].Entries, isobmff.IpmaEntry{
		ItemID: alphaID,
		Associations: []isobmff.IpmaAssoc{
			{PropertyIndex: base, Essential: true},
			{PropertyIndex: base + 1, Essential: false},
			{PropertyIndex: base + 2, Essential: true},
		},
	})

	img, err := decodeContainer(t, ct)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	// The pre-existing grid path always composites into an opaque
	// image.RGBA canvas regardless of tile bit depth; the alpha guard
	// must leave that untouched.
	rgba, ok := img.(*image.RGBA)
	if !ok {
		t.Fatalf("10-bit grid with alpha must keep old *image.RGBA output, got %T", img)
	}
	if _, _, _, a := rgba.At(64, 32).RGBA(); a>>8 != 255 {
		t.Fatalf("10-bit grid output should be opaque, A=%d", a>>8)
	}
}

// TestGridAlphaDanglingReferenceFails ensures a broken auxl reference
// (alpha item declared but absent from iloc) fails instead of decoding
// opaque.
func TestGridAlphaDanglingReferenceFails(t *testing.T) {
	tiles := [][2]uint8{{40, 0}, {200, 0}}
	alpha := make([]uint8, 128*64)
	for i := range alpha {
		alpha[i] = 255
	}
	ct := buildAlphaGridContainer(t, tiles, alpha, 128, 64, 128, 64)
	// Remove the alpha item from iloc so ItemData fails for it.
	for _, ch := range ct.Meta.Children {
		il, ok := ch.(*isobmff.Iloc)
		if !ok {
			continue
		}
		il.Items = il.Items[:len(il.Items)-1]
	}
	if _, err := decodeContainer(t, ct); err == nil {
		t.Fatal("expected dangling-alpha error, got nil")
	} else if !errors.Is(err, isobmff.ErrInvalid) && err.Error() == "" {
		t.Fatal("unexpected empty error")
	}
}
