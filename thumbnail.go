package goavif

import (
	"errors"
	"fmt"
	"image"
	"io"

	"github.com/KarpelesLab/goavif/av1/decoder"
	"github.com/KarpelesLab/goavif/isobmff"
)

// ErrNoThumbnail is returned by [DecodeThumbnail] when the AVIF carries
// no thmb-linked, AV1-coded thumbnail for its primary item. [ListThumbnails]
// reports the same situation as an empty slice with no error.
var ErrNoThumbnail = errors.New("goavif: no thumbnail")

// Thumbnail describes one thumbnail item associated with the file's
// primary image through a "thmb" item reference (HEIF §6.8.3). It carries
// the container-side metadata only; no AV1 bitstream is decoded until
// [DecodeThumbnail] is called.
type Thumbnail struct {
	// ItemID is the thumbnail's item identifier inside the container.
	ItemID uint32
	// Width / Height come from the thumbnail item's ispe property.
	Width  uint32
	Height uint32
}

// parseAVIFContainer reads r fully and parses it, rejecting anything
// that does not carry an avif/avis brand and a primary item. Shared by
// the main decode path's helpers and the thumbnail entry points.
func parseAVIFContainer(r io.Reader) (*isobmff.Container, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	ct, err := isobmff.ParseContainer(data)
	if err != nil {
		return nil, err
	}
	if !ct.Ftyp.HasBrand("avif") && !ct.Ftyp.HasBrand("avis") {
		return nil, fmt.Errorf("goavif: ftyp has no avif/avis brand")
	}
	if ct.PrimaryItemID() == 0 {
		return nil, fmt.Errorf("goavif: no primary item")
	}
	return ct, nil
}

// ListThumbnails returns the thumbnails linked to r's primary image via
// "thmb" item references, sorted smallest-first.
//
// Only items that satisfy every structural requirement for decoding are
// listed, so ordinary sub-images, alpha auxiliary items, grid tiles and
// unrelated derived images are never mistaken for thumbnails:
//
//   - the item must be the target of a thmb reference whose source is
//     the primary item (other iref kinds are ignored);
//   - the item must be declared in iinf as an AV1-coded ("av01") image;
//   - the item must carry a non-zero ispe property giving its dimensions.
//
// Dangling, self or cyclic references and items missing from iinf are
// skipped. The function never decodes pixel data, so a bit-corrupt
// thumbnail still appears here; [DecodeThumbnail] surfaces the decode
// error instead. An AVIF without thumbnails returns an empty (non-nil)
// slice and a nil error.
func ListThumbnails(r io.Reader) ([]Thumbnail, error) {
	ct, err := parseAVIFContainer(r)
	if err != nil {
		return nil, err
	}
	return listContainerThumbnails(ct, ct.PrimaryItemID()), nil
}

// listContainerThumbnails collects the valid thumbnail descriptors for
// primaryID, sorted by area (smallest first) and then by item ID so the
// ordering is fully deterministic regardless of container layout.
func listContainerThumbnails(ct *isobmff.Container, primaryID uint32) []Thumbnail {
	out := make([]Thumbnail, 0)
	for _, id := range ct.FindThumbnailItemIDs(primaryID) {
		// Only AV1 image items are decodable through this package;
		// non-av01 targets (e.g. JPEG/HEVC thumbnails in foreign HEIF
		// files) are reported by the container layer but skipped here.
		if !ct.ItemType(id).Equal("av01") {
			continue
		}
		w, h, ok := ct.ItemSpatialExtents(id)
		if !ok {
			continue
		}
		out = append(out, Thumbnail{ItemID: id, Width: w, Height: h})
	}
	sortThumbnails(out)
	return out
}

// sortThumbnails orders thumbnails by area ascending, breaking ties on
// item ID so selection is stable across files with equal-sized items.
func sortThumbnails(ts []Thumbnail) {
	for i := 1; i < len(ts); i++ {
		for j := i; j > 0 && thumbnailLess(ts[j], ts[j-1]); j-- {
			ts[j], ts[j-1] = ts[j-1], ts[j]
		}
	}
}

func thumbnailLess(a, b Thumbnail) bool {
	aa := uint64(a.Width) * uint64(a.Height)
	ab := uint64(b.Width) * uint64(b.Height)
	if aa != ab {
		return aa < ab
	}
	return a.ItemID < b.ItemID
}

// DecodeThumbnail decodes the thumbnail of r's primary image that best
// fits the caller's maximum dimensions, and returns it together with
// the selected [Thumbnail] descriptor.
//
// Selection is deterministic given the file's contents:
//
//   - among thumbnails whose width ≤ maxWidth and height ≤ maxHeight,
//     the largest (by area, then item ID) is chosen, so the browser gets
//     the sharpest image that still fits its box rather than always the
//     smallest one;
//   - when maxWidth or maxHeight is ≤ 0 the size limit is disabled and
//     the largest thumbnail overall is selected;
//   - if every thumbnail exceeds the limit, the smallest thumbnail is
//     returned as the least-bad fallback instead of failing.
//
// Thumbnail decode failures are isolated from the main image: this
// function returns an error wrapping the AV1/container failure while
// [Decode] on the same reader continues to decode the primary item
// unchanged. Files without any usable thumbnail return an error
// wrapping [ErrNoThumbnail].
func DecodeThumbnail(r io.Reader, maxWidth, maxHeight int) (image.Image, *Thumbnail, error) {
	ct, err := parseAVIFContainer(r)
	if err != nil {
		return nil, nil, err
	}
	thumbs := listContainerThumbnails(ct, ct.PrimaryItemID())
	if len(thumbs) == 0 {
		return nil, nil, ErrNoThumbnail
	}
	selected := selectThumbnail(thumbs, maxWidth, maxHeight)
	img, err := decodeThumbnailItem(ct, selected.ItemID)
	if err != nil {
		return nil, &selected, fmt.Errorf("goavif: thumbnail item %d: %w", selected.ItemID, err)
	}
	return img, &selected, nil
}

// selectThumbnail implements the sizing policy documented on
// [DecodeThumbnail]. The input slice must be sorted smallest-first, as
// produced by listContainerThumbnails.
func selectThumbnail(thumbs []Thumbnail, maxWidth, maxHeight int) Thumbnail {
	limit := maxWidth > 0 && maxHeight > 0
	// Walk largest-first: the first item within the limit is the
	// largest fitting thumbnail.
	for i := len(thumbs) - 1; i >= 0; i-- {
		t := thumbs[i]
		if !limit || (int(t.Width) <= maxWidth && int(t.Height) <= maxHeight) {
			return t
		}
	}
	// Nothing fits: smallest-first ordering puts the least-bad option
	// at index 0.
	return thumbs[0]
}

// decodeThumbnailItem runs the single-item AV1 decode path for one
// thumbnail item: av1C sequence header → iloc item bytes → AV1 decode
// → image conversion → ispe/clap/irot/imir post-transforms. It mirrors
// the primary item's path but intentionally never follows alpha or
// grid references, which do not apply to thumbnail selection.
func decodeThumbnailItem(ct *isobmff.Container, itemID uint32) (image.Image, error) {
	seq, err := extractSequenceHeader(ct, itemID)
	if err != nil {
		return nil, fmt.Errorf("seq header: %w", err)
	}
	itemBytes, err := ct.ItemData(itemID)
	if err != nil {
		return nil, fmt.Errorf("item data: %w", err)
	}
	frame, err := decoder.Decode(itemBytes, seq)
	if err != nil {
		return nil, fmt.Errorf("av1 decode: %w", err)
	}
	img, err := frameToImage(frame)
	if err != nil {
		return nil, err
	}
	return applyItemPostTransforms(ct, itemID, img), nil
}
