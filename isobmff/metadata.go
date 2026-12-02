package isobmff

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"unicode/utf8"
)

// MIME types used by AVIF/HEIF metadata items (HEIF §B.2). Metadata items
// are ordinary mime items (item_type "mime") whose infe ContentType carries
// one of these strings; they are linked to the image they describe with a
// "cdsc" item reference.
const (
	// MimeExif is the content type of an Exif metadata item.
	MimeExif = "application/Exif"
	// MimeXMP is the content type of an XMP metadata item.
	MimeXMP = "application/rdf+xml"
)

// Sentinel errors surfaced by the restricted metadata read/write API. Callers
// can use errors.Is to distinguish structural rejection from ordinary
// "nothing to do" conditions. Per-item problems that do not make the whole
// container unsafe are collected on PrimaryMetadata.Problems instead.
var (
	// ErrMetadataInvalid is the umbrella error for malformed metadata
	// structure or payloads (bad MIME, dangling references, out-of-range
	// offsets, truncation, invalid Exif, invalid XMP).
	ErrMetadataInvalid = errors.New("isobmff: invalid metadata")
	// ErrMetadataNotFound is returned when a replace/remove targets a
	// metadata type that no cdsc-linked item carries.
	ErrMetadataNotFound = errors.New("isobmff: metadata item not found")
	// ErrMetadataExists is returned when an add targets a metadata type
	// already linked to the primary image. Use Replace instead.
	ErrMetadataExists = errors.New("isobmff: metadata item already exists")
	// ErrMetadataUnsupported is returned when a metadata item's bytes are
	// stored with an unsupported construction method (only file-offset
	// mdat items can be rewritten safely).
	ErrMetadataUnsupported = errors.New("isobmff: metadata item uses unsupported construction")
)

// MetadataItem is one Exif or XMP item associated with the primary image.
// Payload is always a fresh copy of the item bytes, safe to retain.
type MetadataItem struct {
	// ItemID is the item identifier inside iinf/iloc/iref.
	ItemID uint32
	// MIME is the infe ContentType (MimeExif or MimeXMP).
	MIME string

	// Exif fields (zero for XMP items).

	// ExifBlock is the complete item payload: the 4-byte TIFF header
	// offset prefix followed by the Exif/TIFF block, exactly as stored
	// in the item (HEIF §B.2.1).
	ExifBlock []byte
	// TiffHeaderOffset is the offset from the start of ExifBlock to the
	// TIFF header ("II"/"MM" + 42). It is the value carried by the
	// 4-byte big-endian prefix; valid Exif stores it as 4.
	TiffHeaderOffset uint32

	// XMP fields (nil for Exif items).

	// XMPData is the XMP packet bytes (the whole mime item payload).
	XMPData []byte
}

// Payload returns the raw item bytes (identical to what ItemData would
// resolve for ItemID): ExifBlock for Exif items, XMPData for XMP items.
func (m *MetadataItem) Payload() []byte {
	if m == nil {
		return nil
	}
	if m.MIME == MimeExif {
		return m.ExifBlock
	}
	return m.XMPData
}

// MetadataProblem records one rejected or suspect metadata item found while
// scanning the cdsc references. The offending item, if any, is still
// preserved verbatim in the container and on every round-trip; problems
// never cause valid items to be dropped.
type MetadataProblem struct {
	// ItemID is the referenced item ID (0 when the problem is a
	// reference to an ID that does not exist).
	ItemID uint32
	// MIME is the content type when an infe entry exists, else "".
	MIME string
	// Err wraps one of the ErrMetadata* sentinels.
	Err error
}

// Error implements error.
func (p MetadataProblem) Error() string {
	if p.ItemID != 0 {
		return fmt.Sprintf("isobmff: metadata item %d (%q): %v", p.ItemID, p.MIME, p.Err)
	}
	return fmt.Sprintf("isobmff: metadata: %v", p.Err)
}

// Unwrap exposes the wrapped sentinel for errors.Is.
func (p MetadataProblem) Unwrap() error { return p.Err }

// PrimaryMetadata is the restricted view of the metadata items linked to the
// primary image through "cdsc" references. Exif and XMP hold the first
// valid item of each type in iref/association order; any further items of
// the same type (duplicates), items with wrong MIME, dangling references and
// malformed payloads are reported on Problems.
type PrimaryMetadata struct {
	// Exif is the first valid Exif item, or nil.
	Exif *MetadataItem
	// XMP is the first valid XMP item, or nil.
	XMP *MetadataItem
	// Problems lists every rejected or duplicate item in scan order.
	// It includes duplicates of Exif/XMP so callers can detect files
	// that carry more than one item of a given type.
	Problems []MetadataProblem
}

// PrimaryMetadata reads the Exif and XMP mime items associated with the
// current primary image (pitm) through "cdsc" item references.
//
// Structural failures that make the metadata tree unsafe to walk (missing
// meta/pitm/iinf/iloc, duplicate iinf entries, unreadable iloc payloads)
// return an error. Per-item defects — wrong MIME, references to unknown
// items, items outside mdat, truncated or malformed Exif, duplicate or
// otherwise irrelevant items — do not abort the scan: the valid items are
// still returned and every defect is recorded on Problems.
func (ct *Container) PrimaryMetadata() (*PrimaryMetadata, error) {
	if ct == nil || ct.Meta == nil {
		return nil, fmt.Errorf("%w: no meta box", ErrMetadataInvalid)
	}
	primaryID := ct.PrimaryItemID()
	if primaryID == 0 {
		return nil, fmt.Errorf("%w: no primary item", ErrMetadataInvalid)
	}
	iinf := ct.findIinf()
	if iinf == nil {
		return nil, fmt.Errorf("%w: no iinf box", ErrMetadataInvalid)
	}
	iloc := ct.findIloc()
	if iloc == nil {
		return nil, fmt.Errorf("%w: no iloc box", ErrMetadataInvalid)
	}

	// Index infe entries by item ID. Duplicate IDs are a structural
	// defect: the item's identity becomes ambiguous.
	infeByID := make(map[uint32]*Infe, len(iinf.Entries))
	for _, e := range iinf.Entries {
		if _, dup := infeByID[e.ItemID]; dup {
			return nil, fmt.Errorf("%w: duplicate infe entry for item %d", ErrMetadataInvalid, e.ItemID)
		}
		infeByID[e.ItemID] = e
	}

	out := &PrimaryMetadata{}
	addProblem := func(id uint32, mime string, err error) {
		out.Problems = append(out.Problems, MetadataProblem{ItemID: id, MIME: mime, Err: err})
	}

	seenExif, seenXMP := false, false
	for _, targetID := range ct.cdscTargets(primaryID) {
		infe := infeByID[targetID]
		if infe == nil {
			// Illegal reference: points at an item iinf does not know.
			addProblem(targetID, "", fmt.Errorf("%w: cdsc references unknown item %d", ErrMetadataInvalid, targetID))
			continue
		}
		if !infe.ItemType.Equal("mime") {
			// Irrelevant item (e.g. an av01/grid item linked via cdsc).
			addProblem(targetID, infe.ContentType, fmt.Errorf("%w: item %d is not a mime item (type %q)",
				ErrMetadataInvalid, targetID, infe.ItemType))
			continue
		}
		mime := infe.ContentType
		switch mime {
		case MimeExif, MimeXMP:
		default:
			// Wrong/unknown MIME — preserve but do not expose.
			addProblem(targetID, mime, fmt.Errorf("%w: item %d has unsupported MIME %q",
				ErrMetadataInvalid, targetID, mime))
			continue
		}

		item, err := ct.loadMetadataItem(targetID, mime, iloc)
		if err != nil {
			addProblem(targetID, mime, err)
			continue
		}

		switch mime {
		case MimeExif:
			if seenExif {
				addProblem(targetID, mime, fmt.Errorf("%w: duplicate Exif item %d", ErrMetadataInvalid, targetID))
				continue
			}
			if err := validateExifBlock(item.ExifBlock, &item.TiffHeaderOffset); err != nil {
				addProblem(targetID, mime, err)
				continue
			}
			seenExif = true
			out.Exif = item
		case MimeXMP:
			if seenXMP {
				addProblem(targetID, mime, fmt.Errorf("%w: duplicate XMP item %d", ErrMetadataInvalid, targetID))
				continue
			}
			if err := validateXMP(item.XMPData); err != nil {
				addProblem(targetID, mime, err)
				continue
			}
			seenXMP = true
			out.XMP = item
		}
	}
	return out, nil
}

// cdscTargets returns the item IDs referenced by cdsc entries whose
// from_item is primaryID, in iref/association order. Multiple cdsc entries
// (one per metadata item, as emitted by libavif) and combined entries are
// both handled.
func (ct *Container) cdscTargets(primaryID uint32) []uint32 {
	var out []uint32
	if ct == nil || ct.Meta == nil {
		return nil
	}
	for _, ch := range ct.Meta.Children {
		iref, ok := ch.(*Iref)
		if !ok {
			continue
		}
		for _, e := range iref.Entries {
			if e.Type == TypeCdsc && e.FromID == primaryID {
				out = append(out, e.ToIDs...)
			}
		}
	}
	return out
}

// loadMetadataItem resolves one iloc item into a MetadataItem with copied
// bytes. Only single-extent, file-offset (construction_method 0) items are
// accepted: idat/item-relative storage cannot be rewritten with this API,
// and a multi-extent metadata item is malformed for Exif/XMP.
func (ct *Container) loadMetadataItem(itemID uint32, mime string, iloc *Iloc) (*MetadataItem, error) {
	var item *IlocItem
	for i := range iloc.Items {
		if iloc.Items[i].ItemID == itemID {
			item = &iloc.Items[i]
			break
		}
	}
	if item == nil {
		return nil, fmt.Errorf("%w: item %d missing from iloc", ErrMetadataInvalid, itemID)
	}
	if item.ConstructionMethod != ConstructionFileOffset {
		return nil, fmt.Errorf("%w: item %d uses construction_method %d",
			ErrMetadataUnsupported, itemID, item.ConstructionMethod)
	}
	if len(item.Extents) == 0 {
		return nil, fmt.Errorf("%w: item %d has no iloc extents", ErrMetadataInvalid, itemID)
	}
	if len(item.Extents) != 1 {
		return nil, fmt.Errorf("%w: item %d has %d extents, metadata items must have exactly one",
			ErrMetadataInvalid, itemID, len(item.Extents))
	}
	data, err := ct.ItemData(itemID)
	if err != nil {
		// ItemData already rejects offsets/lengths outside mdat with
		// ErrInvalid; normalize the message through our sentinel.
		return nil, fmt.Errorf("%w: item %d unreadable: %v", ErrMetadataInvalid, itemID, err)
	}
	data = bytes.Clone(data)
	mi := &MetadataItem{ItemID: itemID, MIME: mime}
	if mime == MimeExif {
		mi.ExifBlock = data
	} else {
		mi.XMPData = data
	}
	return mi, nil
}

// validateExifBlock checks the Exif item payload layout defined by
// HEIF §B.2.1 without attempting a full TIFF parse:
//
//   - at least 8 bytes (4-byte offset prefix + minimal TIFF header);
//   - the big-endian offset prefix points inside the block and leaves room
//     for a TIFF header;
//   - the bytes at that offset start with a valid TIFF byte-order mark
//     ("II" little-endian or "MM" big-endian) followed by magic 42;
//   - the TIFF IFD0 offset that follows is itself in range.
//
// The resolved offset is written back to *off so callers do not have to
// re-decode the prefix. Truncated blocks and out-of-range offsets are
// rejected explicitly rather than read past the end.
func validateExifBlock(block []byte, off *uint32) error {
	const minExifBlock = 4 + 8 // prefix + byte order(2) + magic(2) + ifd0 offset(4)
	if len(block) < minExifBlock {
		return fmt.Errorf("%w: Exif block %d bytes < minimum %d (truncated)",
			ErrMetadataInvalid, len(block), minExifBlock)
	}
	tiffOff := binary.BigEndian.Uint32(block[0:4])
	if uint64(tiffOff)+8 > uint64(len(block)) {
		return fmt.Errorf("%w: Exif TIFF header offset %d out of range for %d-byte block",
			ErrMetadataInvalid, tiffOff, len(block))
	}
	hdr := block[tiffOff:]
	var order binary.ByteOrder = binary.LittleEndian
	switch {
	case hdr[0] == 'I' && hdr[1] == 'I':
		order = binary.LittleEndian
	case hdr[0] == 'M' && hdr[1] == 'M':
		order = binary.BigEndian
	default:
		return fmt.Errorf("%w: Exif TIFF byte-order mark %q %q invalid (want II/MM)",
			ErrMetadataInvalid, hdr[0], hdr[1])
	}
	if order.Uint16(hdr[2:4]) != 42 {
		return fmt.Errorf("%w: Exif TIFF magic %d, want 42", ErrMetadataInvalid, order.Uint16(hdr[2:4]))
	}
	ifd0 := order.Uint32(hdr[4:8])
	if uint64(ifd0)+2 > uint64(len(hdr)) {
		return fmt.Errorf("%w: Exif IFD0 offset %d out of range", ErrMetadataInvalid, ifd0)
	}
	if off != nil {
		*off = tiffOff
	}
	return nil
}

// validateXMP performs a conservative structural check of an XMP metadata
// item: the packet must be non-empty, valid UTF-8 and contain an RDF root
// element. Full XML parsing is intentionally out of scope — the container
// only needs to reject truncated/garbage writes.
func validateXMP(data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: empty XMP packet", ErrMetadataInvalid)
	}
	if !utf8.Valid(data) {
		return fmt.Errorf("%w: XMP packet is not valid UTF-8", ErrMetadataInvalid)
	}
	if !bytes.Contains(data, []byte("<rdf:RDF")) {
		return fmt.Errorf("%w: XMP packet has no <rdf:RDF> root element", ErrMetadataInvalid)
	}
	return nil
}

// buildExifBlock wraps a raw Exif/TIFF block (beginning with "II" or "MM")
// into the on-wire Exif item form: a 4-byte big-endian TIFF header offset
// prefix set to 4, followed by the TIFF block. The input block is copied.
func buildExifBlock(tiffBlock []byte) ([]byte, error) {
	if len(tiffBlock) < 8 {
		return nil, fmt.Errorf("%w: Exif TIFF block %d bytes < 8 (truncated)",
			ErrMetadataInvalid, len(tiffBlock))
	}
	var order binary.ByteOrder
	switch {
	case tiffBlock[0] == 'I' && tiffBlock[1] == 'I':
		order = binary.LittleEndian
	case tiffBlock[0] == 'M' && tiffBlock[1] == 'M':
		order = binary.BigEndian
	default:
		return nil, fmt.Errorf("%w: Exif TIFF byte-order mark %q %q invalid (want II/MM)",
			ErrMetadataInvalid, tiffBlock[0], tiffBlock[1])
	}
	if order.Uint16(tiffBlock[2:4]) != 42 {
		return nil, fmt.Errorf("%w: Exif TIFF magic %d, want 42",
			ErrMetadataInvalid, order.Uint16(tiffBlock[2:4]))
	}
	ifd0 := order.Uint32(tiffBlock[4:8])
	if uint64(ifd0)+2 > uint64(len(tiffBlock)) {
		return nil, fmt.Errorf("%w: Exif IFD0 offset %d out of range", ErrMetadataInvalid, ifd0)
	}
	out := make([]byte, 0, 4+len(tiffBlock))
	out = binary.BigEndian.AppendUint32(out, 4) // TIFF header starts right after the prefix
	out = append(out, tiffBlock...)
	return out, nil
}
