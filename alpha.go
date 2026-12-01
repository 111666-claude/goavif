package goavif

import (
	"fmt"
	"image"
	"strings"

	"github.com/KarpelesLab/goavif/av1/decoder"
	"github.com/KarpelesLab/goavif/colorspace"
	"github.com/KarpelesLab/goavif/isobmff"
)

// alphaURN is the auxC AuxType URN that identifies the alpha auxiliary
// image in AVIF (per ITU-T H.273 / CICP systems table).
const alphaURN = "urn:mpeg:mpegB:cicp:systems:auxiliary:alpha"

// findAlphaItemID returns the item ID of the alpha auxiliary image for
// the given primary item, or 0 when no alpha is attached.
//
// The search follows two signals per HEIF / AVIF §6:
//  1. an auxl iref whose FromID is the alpha candidate and ToIDs
//     contains primaryID.
//  2. the candidate item's associated auxC property carries the alpha URN.
//
// Broken references (an auxl pointing at an item that has no iinf
// entry or no auxC property) are reported as "no alpha" here; callers
// that must distinguish a genuinely absent alpha from a damaged one
// use [findAlphaItemIDStrict].
func findAlphaItemID(ct *isobmff.Container, primaryID uint32) uint32 {
	id, _ := findAlphaItemIDStrict(ct, primaryID)
	return id
}

// findAlphaItemIDStrict is [findAlphaItemID] with error reporting for
// damaged references. A non-alpha auxiliary type (depth, etc.) is
// still reported as (0, nil) — the primary simply has no alpha — but
// an auxl that names a nonexistent item, or an aux item with no auxC
// at all, returns an error so the decode path cannot silently fall
// back to an opaque image.
func findAlphaItemIDStrict(ct *isobmff.Container, primaryID uint32) (uint32, error) {
	if ct == nil || ct.Meta == nil {
		return 0, nil
	}
	var iref *isobmff.Iref
	for _, ch := range ct.Meta.Children {
		if r, ok := ch.(*isobmff.Iref); ok {
			iref = r
			break
		}
	}
	if iref == nil {
		return 0, nil
	}
	var candidates []uint32
	for _, e := range iref.Entries {
		if e.Type != isobmff.TypeAuxl {
			continue
		}
		for _, to := range e.ToIDs {
			if to == primaryID {
				candidates = append(candidates, e.FromID)
				break
			}
		}
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	iprp := findIprp(ct)
	iinf := findIinf(ct)
	var diagErr error
	for _, candidate := range candidates {
		// Only diagnose a missing item when an iinf is actually
		// present to check against; a container under construction
		// in tests may omit it.
		if iinf != nil && ct.ItemType(candidate) == (isobmff.FourCC{}) {
			diagErr = fmt.Errorf("goavif: auxl references missing item %d", candidate)
			continue
		}
		if iprp == nil {
			diagErr = fmt.Errorf("goavif: aux item %d has no iprp properties", candidate)
			continue
		}
		sawAuxC := false
		isAlpha := false
		for _, m := range iprp.Ipma {
			for _, e := range m.Entries {
				if e.ItemID != candidate {
					continue
				}
				for _, a := range e.Associations {
					if a.PropertyIndex == 0 || int(a.PropertyIndex) > len(iprp.Ipco.Properties) {
						continue
					}
					if aux, ok := iprp.Ipco.Properties[a.PropertyIndex-1].(*isobmff.AuxC); ok {
						sawAuxC = true
						if strings.HasPrefix(aux.AuxType, alphaURN) {
							isAlpha = true
						}
					}
				}
			}
		}
		if isAlpha {
			return candidate, nil
		}
		// An auxiliary item with no auxC at all is malformed; a
		// non-alpha auxC (depth, gain map, …) is simply not our alpha.
		if !sawAuxC {
			diagErr = fmt.Errorf("goavif: aux item %d has no auxC property", candidate)
		}
	}
	return 0, diagErr
}

// decodeAlphaFrame decodes the auxiliary alpha AV1 item and returns its
// reconstructed plane. The alpha stream is a monochrome single-plane AV1
// encoding of the alpha channel.
func decodeAlphaFrame(ct *isobmff.Container, alphaID uint32) (*decoder.Frame, error) {
	seq, err := extractSequenceHeader(ct, alphaID)
	if err != nil {
		return nil, fmt.Errorf("alpha seq header: %w", err)
	}
	itemBytes, err := ct.ItemData(alphaID)
	if err != nil {
		return nil, fmt.Errorf("alpha item data: %w", err)
	}
	return decoder.Decode(itemBytes, seq)
}

// compositeNRGBA converts an 8-bit decoded color frame plus a decoded
// alpha frame into an image.NRGBA. The alpha plane's dimensions must
// match the color frame's; mismatched sizes return an error.
func compositeNRGBA(color, alpha *decoder.Frame) (image.Image, error) {
	if color.Width != alpha.Width || color.Height != alpha.Height {
		return nil, fmt.Errorf("goavif: alpha size %dx%d != color %dx%d",
			alpha.Width, alpha.Height, color.Width, color.Height)
	}
	if alpha.BitDepth != 8 {
		return nil, fmt.Errorf("goavif: 8-bit alpha composite requires 8-bit alpha plane, got %d", alpha.BitDepth)
	}
	img := image.NewNRGBA(image.Rect(0, 0, color.Width, color.Height))
	// Convert color YUV to RGB, then splice in alpha per-pixel.
	rgb := make([]byte, color.Width*color.Height*4)
	mc := colorspace.MCBT709
	rng := colorspace.Studio
	if color.Seq != nil {
		if color.Seq.Color.ColorRange {
			rng = colorspace.Full
		}
		if cicp := colorspace.MatrixCoefficients(color.Seq.Color.MatrixCoefficients); cicp != colorspace.MCUnspecified {
			mc = cicp
		}
	}
	if color.Monochrome {
		// Luma-only: replicate to RGB then splice alpha.
		for i, y := range color.Y {
			rgb[i*4+0] = y
			rgb[i*4+1] = y
			rgb[i*4+2] = y
		}
	} else {
		colorspace.ConvertPlanar420(rgb, color.Y, color.U, color.V, color.Width, color.Height, mc, rng)
	}
	for i := 0; i < color.Width*color.Height; i++ {
		img.Pix[i*4+0] = rgb[i*4+0]
		img.Pix[i*4+1] = rgb[i*4+1]
		img.Pix[i*4+2] = rgb[i*4+2]
		img.Pix[i*4+3] = alpha.Y[i]
	}
	return img, nil
}

// decodeGridAlphaPlane decodes the alpha auxiliary image referenced by
// a grid primary item and returns one 8-bit sample per output pixel
// (row-major, stride = wantW). The auxiliary image may itself be a
// grid (the HEIF §6.6.2 form used when the alpha channel is tiled) or
// a plain av01 item. Its visible area must cover exactly the primary
// grid's output canvas; any mismatch or decode failure is an error so
// callers never receive an opaque image in place of a broken alpha
// channel.
func decodeGridAlphaPlane(ct *isobmff.Container, alphaID uint32, wantW, wantH int) ([]byte, error) {
	if wantW <= 0 || wantH <= 0 {
		return nil, fmt.Errorf("goavif: invalid grid output size %dx%d", wantW, wantH)
	}
	if ct.ItemType(alphaID) == isobmff.TypeGridItem {
		return decodeAlphaGrid(ct, alphaID, wantW, wantH)
	}
	frame, err := decodeAlphaFrame(ct, alphaID)
	if err != nil {
		return nil, fmt.Errorf("goavif: alpha decode: %w", err)
	}
	if frame.BitDepth != 8 {
		return nil, fmt.Errorf("goavif: grid alpha requires an 8-bit plane, got %d", frame.BitDepth)
	}
	w, h := frame.Width, frame.Height
	if iw, ih, ok := primarySpatialExtents(ct, alphaID); ok && int(iw) <= w && int(ih) <= h {
		// The alpha item's coded frame may be padded to a tile
		// multiple; ispe carries the visible extent.
		w, h = int(iw), int(ih)
	}
	if w < wantW || h < wantH {
		return nil, fmt.Errorf("goavif: alpha size %dx%d smaller than grid output %dx%d", w, h, wantW, wantH)
	}
	// A larger alpha plane (e.g. one coded frame covering several
	// grids) is cropped to the primary canvas, matching the color
	// grid's edge cropping.
	return copyAlphaPlane(frame, wantW, wantH)
}

// decodeAlphaGrid decodes a grid-type alpha auxiliary image into the
// primary grid's output canvas. Tiles are placed in raster order and
// clipped to the canvas exactly like the color grid path, so edge
// tiles are cropped identically.
func decodeAlphaGrid(ct *isobmff.Container, alphaID uint32, wantW, wantH int) ([]byte, error) {
	gridBytes, err := ct.ItemData(alphaID)
	if err != nil {
		return nil, fmt.Errorf("goavif: alpha grid item data: %w", err)
	}
	grid, err := isobmff.ParseImageGrid(gridBytes)
	if err != nil {
		return nil, fmt.Errorf("goavif: alpha grid: %w", err)
	}
	if int(grid.OutputWidth) != wantW || int(grid.OutputHeight) != wantH {
		return nil, fmt.Errorf("goavif: alpha grid output %dx%d != grid output %dx%d",
			grid.OutputWidth, grid.OutputHeight, wantW, wantH)
	}
	tileIDs := ct.FindDimgTargets(alphaID)
	expected := int(grid.Rows) * int(grid.Columns)
	if len(tileIDs) != expected {
		return nil, fmt.Errorf("goavif: alpha grid has %d tiles, dimg references %d",
			expected, len(tileIDs))
	}

	plane := make([]byte, wantW*wantH)
	var tileW, tileH int
	for i, tid := range tileIDs {
		frame, err := decodeAlphaFrame(ct, tid)
		if err != nil {
			return nil, fmt.Errorf("goavif: alpha grid tile %d decode: %w", i, err)
		}
		if frame.BitDepth != 8 {
			return nil, fmt.Errorf("goavif: alpha grid tile %d is %d-bit, want 8-bit",
				i, frame.BitDepth)
		}
		if i == 0 {
			tileW, tileH = frame.Width, frame.Height
			if tileW <= 0 || tileH <= 0 {
				return nil, fmt.Errorf("goavif: alpha grid tile 0 has empty dimensions")
			}
		} else if frame.Width != tileW || frame.Height != tileH {
			return nil, fmt.Errorf("goavif: alpha grid tile %d dims %dx%d differ from first %dx%d",
				i, frame.Width, frame.Height, tileW, tileH)
		}
		row := i / int(grid.Columns)
		col := i % int(grid.Columns)
		if err := pasteAlphaClipped(plane, wantW, wantH, frame, col*tileW, row*tileH); err != nil {
			return nil, fmt.Errorf("goavif: alpha grid tile %d: %w", i, err)
		}
	}
	// A mosaic smaller than the declared output would leave a
	// transparent border that looks like a valid image; reject it.
	if int(grid.Columns)*tileW < wantW || int(grid.Rows)*tileH < wantH {
		return nil, fmt.Errorf("goavif: alpha grid tiles cover %dx%d, smaller than output %dx%d",
			int(grid.Columns)*tileW, int(grid.Rows)*tileH, wantW, wantH)
	}
	return plane, nil
}

// copyAlphaPlane copies the top-left w×h region of frame's luma plane
// into a tightly-packed alpha buffer. It also enforces that every
// sample it does not copy (i.e. the rest of the plane) is not relied
// on; only the requested region is bounds-checked.
func copyAlphaPlane(frame *decoder.Frame, w, h int) ([]byte, error) {
	stride := frame.YStride
	if stride < w {
		stride = w
	}
	if w > frame.Width || h > frame.Height {
		return nil, fmt.Errorf("goavif: alpha crop %dx%d exceeds plane %dx%d",
			w, h, frame.Width, frame.Height)
	}
	if len(frame.Y) < (h-1)*stride+w {
		return nil, fmt.Errorf("goavif: alpha plane truncated (%d bytes, need %d)",
			len(frame.Y), (h-1)*stride+w)
	}
	out := make([]byte, w*h)
	for y := 0; y < h; y++ {
		copy(out[y*w:(y+1)*w], frame.Y[y*stride:y*stride+w])
	}
	return out, nil
}

// pasteAlphaClipped copies an alpha tile's pixels into dst at
// (dstX, dstY), clipping to the outW×outH canvas. Truncated tile data
// is treated as an error rather than zero-filled, so a damaged stream
// cannot masquerade as a transparent region.
func pasteAlphaClipped(dst []byte, outW, outH int, frame *decoder.Frame, dstX, dstY int) error {
	stride := frame.YStride
	if stride < frame.Width {
		stride = frame.Width
	}
	if frame.Width > 0 && frame.Height > 0 &&
		len(frame.Y) < (frame.Height-1)*stride+frame.Width {
		return fmt.Errorf("goavif: alpha grid tile plane truncated (%d bytes)", len(frame.Y))
	}
	for y := 0; y < frame.Height; y++ {
		dy := dstY + y
		if dy < 0 || dy >= outH {
			continue
		}
		srcRow := y * stride
		dstRow := dy * outW
		for x := 0; x < frame.Width; x++ {
			dx := dstX + x
			if dx < 0 || dx >= outW {
				continue
			}
			dst[dstRow+dx] = frame.Y[srcRow+x]
		}
	}
	return nil
}

// compositeGridNRGBA merges the stitched 8-bit color canvas with the
// alpha plane decoded for a grid primary. The color channels come
// straight from the RGBA canvas the no-alpha path produces, so adding
// alpha never changes the reconstructed color pixels.
func compositeGridNRGBA(color *image.RGBA, alpha []byte) (image.Image, error) {
	b := color.Bounds()
	w, h := b.Dx(), b.Dy()
	if len(alpha) != w*h {
		return nil, fmt.Errorf("goavif: alpha plane has %d samples, want %d", len(alpha), w*h)
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			ci := color.PixOffset(b.Min.X+x, b.Min.Y+y)
			pi := img.PixOffset(x, y)
			copy(img.Pix[pi:pi+4], color.Pix[ci:ci+4])
			img.Pix[pi+3] = alpha[y*w+x]
		}
	}
	return img, nil
}

// compositeNRGBA64 is the 10/12-bit counterpart of compositeNRGBA.
// Both color and alpha are assumed to carry uint16 Y plane data;
// non-Y16 alpha falls back to upshifting the uint8 plane.
func compositeNRGBA64(color, alpha *decoder.Frame) (image.Image, error) {
	if color.Width != alpha.Width || color.Height != alpha.Height {
		return nil, fmt.Errorf("goavif: alpha size %dx%d != color %dx%d",
			alpha.Width, alpha.Height, color.Width, color.Height)
	}
	img := image.NewNRGBA64(image.Rect(0, 0, color.Width, color.Height))
	mc := colorspace.MCBT709
	rng := colorspace.Studio
	if color.Seq != nil {
		if color.Seq.Color.ColorRange {
			rng = colorspace.Full
		}
		if cicp := colorspace.MatrixCoefficients(color.Seq.Color.MatrixCoefficients); cicp != colorspace.MCUnspecified {
			mc = cicp
		}
	}
	rgba := make([]byte, color.Width*color.Height*8)
	if color.Monochrome {
		shift := uint(16 - color.BitDepth)
		for i, y := range color.Y16 {
			s := y << shift
			rgba[i*8+0] = uint8(s >> 8)
			rgba[i*8+1] = uint8(s & 0xFF)
			rgba[i*8+2] = uint8(s >> 8)
			rgba[i*8+3] = uint8(s & 0xFF)
			rgba[i*8+4] = uint8(s >> 8)
			rgba[i*8+5] = uint8(s & 0xFF)
			rgba[i*8+6] = 0xFF
			rgba[i*8+7] = 0xFF
		}
	} else {
		colorspace.ConvertPlanar420_16(rgba, color.Y16, color.U16, color.V16,
			color.Width, color.Height, mc, rng, color.BitDepth)
	}
	aShift := uint(16 - alpha.BitDepth)
	for i := 0; i < color.Width*color.Height; i++ {
		img.Pix[i*8+0] = rgba[i*8+0]
		img.Pix[i*8+1] = rgba[i*8+1]
		img.Pix[i*8+2] = rgba[i*8+2]
		img.Pix[i*8+3] = rgba[i*8+3]
		img.Pix[i*8+4] = rgba[i*8+4]
		img.Pix[i*8+5] = rgba[i*8+5]
		var a uint16
		if alpha.BitDepth > 8 {
			a = alpha.Y16[i] << aShift
		} else {
			a = uint16(alpha.Y[i]) * 257 // broadcast 8-bit to 16-bit
		}
		img.Pix[i*8+6] = uint8(a >> 8)
		img.Pix[i*8+7] = uint8(a & 0xFF)
	}
	return img, nil
}
