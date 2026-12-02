package isobmff

import (
	"bytes"
	"fmt"
	"sort"
)

// This file implements the restricted metadata mutation API: replace,
// remove and add of the Exif/XMP mime items linked to the primary image
// via cdsc references.
//
// Safety model
//
// Every mutation is staged in full before the container is touched:
// payload validation, reference resolution, new item IDs and the complete
// replacement mdat/iloc layout are computed first, and only then applied
// in a handful of slice assignments. A failing mutation returns an error
// and leaves the container byte-identical, so a later Encode can never
// emit a half-edited file. Encode itself serializes into a fresh buffer,
// so a write error cannot leave partial output at the caller either.
//
// The mdat is rebuilt as the tight concatenation of every iloc item's
// payload in iloc order. Unknown items keep their original bytes and
// order; only the targeted metadata payload changes (or is dropped).

// ReplaceExifMetadata replaces the payload of the Exif item currently
// linked to the primary image.
//
// tiffBlock is the raw Exif/TIFF block beginning with the "II" or "MM"
// byte-order mark; the required 4-byte offset prefix is added
// automatically. It returns [ErrMetadataNotFound] when no valid Exif
// item is linked; use [Container.AddExifMetadata] to create one.
func (ct *Container) ReplaceExifMetadata(tiffBlock []byte) error {
	block, err := buildExifBlock(tiffBlock)
	if err != nil {
		return err
	}
	return ct.replaceMetadata(MimeExif, block)
}

// ReplaceXMPMetadata replaces the payload of the XMP item currently linked
// to the primary image. data must be a non-empty, valid UTF-8 XMP packet
// containing an rdf:RDF root. It returns [ErrMetadataNotFound] when no
// valid XMP item is linked; use [Container.AddXMPMetadata] to create one.
func (ct *Container) ReplaceXMPMetadata(data []byte) error {
	if err := validateXMP(data); err != nil {
		return err
	}
	return ct.replaceMetadata(MimeXMP, bytes.Clone(data))
}

// RemoveExifMetadata removes every Exif item linked to the primary image,
// including its cdsc reference(s), infe and iloc entries, and payload
// bytes. It returns [ErrMetadataNotFound] when no Exif item is linked.
// Duplicate/illegal Exif entries are removed as well.
func (ct *Container) RemoveExifMetadata() error {
	return ct.removeMetadata(MimeExif)
}

// RemoveXMPMetadata is the XMP counterpart of [Container.RemoveExifMetadata].
func (ct *Container) RemoveXMPMetadata() error {
	return ct.removeMetadata(MimeXMP)
}

// AddExifMetadata creates a new Exif item from tiffBlock (a raw TIFF block
// starting with "II"/"MM"; the offset prefix is added), appends it to the
// mdat and links it to the primary image with a cdsc reference. It returns
// [ErrMetadataExists] when an Exif item is already linked.
func (ct *Container) AddExifMetadata(tiffBlock []byte) error {
	block, err := buildExifBlock(tiffBlock)
	if err != nil {
		return err
	}
	return ct.addMetadata(MimeExif, block)
}

// AddXMPMetadata creates a new XMP item carrying data and links it to the
// primary image with a cdsc reference. It returns [ErrMetadataExists] when
// an XMP item is already linked.
func (ct *Container) AddXMPMetadata(data []byte) error {
	if err := validateXMP(data); err != nil {
		return err
	}
	return ct.addMetadata(MimeXMP, bytes.Clone(data))
}

// replaceMetadata swaps the payload bytes of the canonical item for mime
// while leaving every other item, reference and box untouched.
func (ct *Container) replaceMetadata(mime string, payload []byte) error {
	if ct == nil || ct.Meta == nil || ct.Mdat == nil {
		return fmt.Errorf("%w: container has no meta/mdat to mutate", ErrMetadataInvalid)
	}
	primaryID := ct.PrimaryItemID()
	if primaryID == 0 {
		return fmt.Errorf("%w: no primary item", ErrMetadataInvalid)
	}
	plan, err := ct.buildMutationPlan(primaryID)
	if err != nil {
		return err
	}
	targetID, ok := plan.canonicalID(mime)
	if !ok {
		return fmt.Errorf("%w: no %s item linked to primary item %d", ErrMetadataNotFound, mime, primaryID)
	}
	plan.payloads[targetID] = payload
	return plan.apply(ct)
}

// removeMetadata drops every cdsc-linked item carrying mime (canonical,
// duplicate and illegal entries alike), then rebuilds mdat/iloc.
func (ct *Container) removeMetadata(mime string) error {
	if ct == nil || ct.Meta == nil || ct.Mdat == nil {
		return fmt.Errorf("%w: container has no meta/mdat to mutate", ErrMetadataInvalid)
	}
	primaryID := ct.PrimaryItemID()
	if primaryID == 0 {
		return fmt.Errorf("%w: no primary item", ErrMetadataInvalid)
	}
	plan, err := ct.buildMutationPlan(primaryID)
	if err != nil {
		return err
	}
	drop := map[uint32]bool{}
	for id, m := range plan.linkedMIME {
		if m == mime {
			drop[id] = true
		}
	}
	// Illegal cdsc targets that iinf does not resolve cannot carry a MIME;
	// they are handled through linkedProblems, but removeMetadata only
	// removes items of the requested MIME, so they stay.
	if len(drop) == 0 {
		return fmt.Errorf("%w: no %s item linked to primary item %d", ErrMetadataNotFound, mime, primaryID)
	}
	plan.drop = drop
	return plan.apply(ct)
}

// addMetadata creates a brand-new mime item and cdsc-links it to the
// primary image.
func (ct *Container) addMetadata(mime string, payload []byte) error {
	if ct == nil || ct.Meta == nil || ct.Mdat == nil {
		return fmt.Errorf("%w: container has no meta/mdat to mutate", ErrMetadataInvalid)
	}
	primaryID := ct.PrimaryItemID()
	if primaryID == 0 {
		return fmt.Errorf("%w: no primary item", ErrMetadataInvalid)
	}
	plan, err := ct.buildMutationPlan(primaryID)
	if err != nil {
		return err
	}
	if _, exists := plan.canonicalID(mime); exists {
		return fmt.Errorf("%w: a %s item is already linked to primary item %d",
			ErrMetadataExists, mime, primaryID)
	}
	newID, err := plan.nextItemID()
	if err != nil {
		return err
	}
	if err := plan.checkIDFits(newID); err != nil {
		return err
	}
	plan.addID = newID
	plan.addMIME = mime
	plan.payloads[newID] = payload
	return plan.apply(ct)
}

// mutationPlan is the fully-resolved result of a mutation. apply is the
// only piece that modifies the container.
type mutationPlan struct {
	iloc *Iloc
	iinf *Iinf
	pitm *Pitm // nil when the meta has no pitm (not expected for AVIF)
	iref *Iref // nil when the meta currently has no iref box

	// iloc order of every item and its current mdat-relative extent.
	order    []uint32
	extentOf map[uint32]ilocExtentPos
	// Original payload of every iloc item (copied), keyed by item ID.
	payloads map[uint32][]byte
	// Original data_reference_index of every iloc item, keyed by item ID.
	dataRefIndex map[uint32]uint16
	// MIME of each cdsc-linked item that resolves to a mime infe entry.
	linkedMIME map[uint32]string
	// cdsc target IDs in association order (including illegal ones).
	cdscOrder []uint32

	// Mutation parameters.
	drop    map[uint32]bool
	addID   uint32
	addMIME string
}

// ilocExtentPos is the resolved position of a single-extent item inside
// the source mdat, relative to the mdat payload.
type ilocExtentPos struct {
	offset uint64
	length uint64
}

// canonicalID returns the first cdsc-linked item carrying mime in
// association order.
func (p *mutationPlan) canonicalID(mime string) (uint32, bool) {
	for _, id := range p.cdscOrder {
		if p.linkedMIME[id] == mime && !p.drop[id] {
			return id, true
		}
	}
	return 0, false
}

// nextItemID picks an ID greater than every ID currently used in iinf or
// iloc. The 16-bit ceilings of v0 pitm/iloc/iinf/iref are respected: a
// container still on 16-bit IDs cannot grow past 65535 without a
// coordinated version upgrade this restricted API deliberately avoids.
func (p *mutationPlan) nextItemID() (uint32, error) {
	var max uint32
	seen := map[uint32]bool{}
	for _, e := range p.iinf.Entries {
		seen[e.ItemID] = true
		if e.ItemID > max {
			max = e.ItemID
		}
	}
	for _, it := range p.iloc.Items {
		seen[it.ItemID] = true
		if it.ItemID > max {
			max = it.ItemID
		}
	}
	if p.iref != nil {
		for _, e := range p.iref.Entries {
			ids := append(append([]uint32{}, e.FromID), e.ToIDs...)
			for _, id := range ids {
				if !seen[id] && id > max {
					max = id
				}
				seen[id] = true
			}
		}
	}
	next := max + 1
	if next == 0 {
		return 0, fmt.Errorf("%w: item ID space exhausted", ErrMetadataInvalid)
	}
	if p.iloc.Version <= 1 && next > 0xffff {
		return 0, fmt.Errorf("%w: item ID %d exceeds 16-bit iloc v%d range",
			ErrMetadataInvalid, next, p.iloc.Version)
	}
	return next, nil
}

// checkIDFits verifies that id can be encoded in every existing v0 box
// carrying item IDs (iloc, iinf, pitm, iref). It runs before any
// mutation, so an oversized ID fails the whole operation without
// touching the container. This restricted API never upgrades box
// versions itself; a v0 file simply cannot grow past 16-bit item IDs.
func (p *mutationPlan) checkIDFits(id uint32) error {
	if id <= 0xffff {
		return nil
	}
	if p.iloc.Version <= 1 {
		return fmt.Errorf("%w: item ID %d exceeds 16-bit iloc v%d range",
			ErrMetadataInvalid, id, p.iloc.Version)
	}
	if p.iinf.Version == 0 {
		return fmt.Errorf("%w: item ID %d exceeds 16-bit iinf v0 range",
			ErrMetadataInvalid, id)
	}
	if p.pitm != nil && p.pitm.Version == 0 {
		return fmt.Errorf("%w: item ID %d exceeds 16-bit pitm v0 range",
			ErrMetadataInvalid, id)
	}
	if p.iref != nil && p.iref.Version == 0 {
		return fmt.Errorf("%w: item ID %d exceeds 16-bit iref v0 range",
			ErrMetadataInvalid, id)
	}
	return nil
}

// buildMutationPlan snapshots everything a mutation needs and verifies the
// source layout is safe to rewrite: every iloc item must be a single-extent
// file-offset item whose extent lies inside the mdat, and the extents must
// tile the mdat without overlap or uncovered gaps. Tight tiling is what
// lets the rewrite preserve unknown items byte-for-byte.
func (ct *Container) buildMutationPlan(primaryID uint32) (*mutationPlan, error) {
	iloc := ct.findIloc()
	if iloc == nil {
		return nil, fmt.Errorf("%w: no iloc box", ErrMetadataInvalid)
	}
	iinf := ct.findIinf()
	if iinf == nil {
		return nil, fmt.Errorf("%w: no iinf box", ErrMetadataInvalid)
	}
	if ct.Mdat == nil {
		return nil, fmt.Errorf("%w: no mdat box", ErrMetadataInvalid)
	}

	plan := &mutationPlan{
		iloc:         iloc,
		iinf:         iinf,
		extentOf:     make(map[uint32]ilocExtentPos),
		payloads:     make(map[uint32][]byte),
		dataRefIndex: make(map[uint32]uint16),
		linkedMIME:   make(map[uint32]string),
		drop:         map[uint32]bool{},
	}
	for _, ch := range ct.Meta.Children {
		switch box := ch.(type) {
		case *Iref:
			plan.iref = box
		case *Pitm:
			plan.pitm = box
		}
	}

	mdatLen := uint64(len(ct.Mdat.Data))
	// Snapshot every item and its extent.
	for i := range iloc.Items {
		it := &iloc.Items[i]
		if it.ConstructionMethod != ConstructionFileOffset {
			return nil, fmt.Errorf("%w: item %d uses construction_method %d",
				ErrMetadataUnsupported, it.ItemID, it.ConstructionMethod)
		}
		if len(it.Extents) != 1 {
			return nil, fmt.Errorf("%w: item %d has %d extents; restricted metadata rewrite needs exactly one",
				ErrMetadataInvalid, it.ItemID, len(it.Extents))
		}
		if it.BaseOffset != 0 {
			return nil, fmt.Errorf("%w: item %d uses base_offset, unsupported by metadata rewrite",
				ErrMetadataInvalid, it.ItemID)
		}
		ex := it.Extents[0]
		// Parse-time iloc offsets are absolute file offsets; convert to
		// mdat-relative using the offset captured at parse time.
		if ex.Offset < ct.MdatOffset {
			return nil, fmt.Errorf("%w: item %d extent offset %d precedes mdat %d",
				ErrMetadataInvalid, it.ItemID, ex.Offset, ct.MdatOffset)
		}
		rel := ex.Offset - ct.MdatOffset
		end := rel + ex.Length
		if end > mdatLen {
			return nil, fmt.Errorf("%w: item %d extent %d..%d runs past mdat of %d bytes",
				ErrMetadataInvalid, it.ItemID, rel, end, mdatLen)
		}
		if _, dup := plan.extentOf[it.ItemID]; dup {
			return nil, fmt.Errorf("%w: duplicate iloc entry for item %d", ErrMetadataInvalid, it.ItemID)
		}
		plan.extentOf[it.ItemID] = ilocExtentPos{offset: rel, length: ex.Length}
		plan.payloads[it.ItemID] = bytes.Clone(ct.Mdat.Data[rel:end])
		plan.dataRefIndex[it.ItemID] = it.DataReferenceIndex
		plan.order = append(plan.order, it.ItemID)
	}

	// Verify the extents tile the mdat. Sorting a copy of positions keeps
	// the check O(n log n) in the number of items rather than O(mdat size).
	type span struct {
		itemID      uint32
		off, length uint64
	}
	spans := make([]span, 0, len(plan.extentOf))
	for id, pos := range plan.extentOf {
		spans = append(spans, span{id, pos.offset, pos.length})
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].off < spans[j].off })
	var coverEnd uint64
	for _, s := range spans {
		if s.off < coverEnd {
			return nil, fmt.Errorf("%w: overlapping iloc extents at mdat offset %d (item %d)",
				ErrMetadataInvalid, s.off, s.itemID)
		}
		if s.off != coverEnd {
			return nil, fmt.Errorf("%w: mdat bytes %d..%d are not covered by any iloc item",
				ErrMetadataInvalid, coverEnd, s.off)
		}
		coverEnd = s.off + s.length
	}
	if coverEnd != mdatLen {
		return nil, fmt.Errorf("%w: iloc extents cover %d of %d mdat bytes",
			ErrMetadataInvalid, coverEnd, mdatLen)
	}

	// Resolve cdsc-linked MIME items against iinf.
	infeByID := make(map[uint32]*Infe, len(iinf.Entries))
	for _, e := range iinf.Entries {
		infeByID[e.ItemID] = e
	}
	plan.cdscOrder = ct.cdscTargets(primaryID)
	for _, id := range plan.cdscOrder {
		e := infeByID[id]
		if e == nil || !e.ItemType.Equal("mime") {
			continue // illegal/irrelevant; not a MIME we manage
		}
		if e.ContentType == MimeExif || e.ContentType == MimeXMP {
			plan.linkedMIME[id] = e.ContentType
		}
	}
	return plan, nil
}

// apply commits a fully validated plan to the container. All failure modes
// were rejected while building the plan, so this stage does not error.
func (p *mutationPlan) apply(ct *Container) error {
	iloc := p.iloc
	iinf := p.iinf

	// 1. Rebuild the mdat payload in iloc order with the new payloads.
	var mdat bytes.Buffer
	newOffsets := make(map[uint32]uint64, len(p.order)+1)
	newLengths := make(map[uint32]uint64, len(p.order)+1)
	keptOrder := make([]uint32, 0, len(p.order)+1)
	for _, id := range p.order {
		if p.drop[id] {
			continue
		}
		payload := p.payloads[id]
		newOffsets[id] = uint64(mdat.Len())
		newLengths[id] = uint64(len(payload))
		mdat.Write(payload)
		keptOrder = append(keptOrder, id)
	}
	if p.addID != 0 {
		payload := p.payloads[p.addID]
		newOffsets[p.addID] = uint64(mdat.Len())
		newLengths[p.addID] = uint64(len(payload))
		mdat.Write(payload)
		keptOrder = append(keptOrder, p.addID)
	}

	// 2. Rewrite iloc items in their original order (new item appended),
	// with mdat-relative single extents.
	newItems := make([]IlocItem, 0, len(keptOrder))
	for _, id := range keptOrder {
		newItems = append(newItems, IlocItem{
			ItemID:             id,
			ConstructionMethod: ConstructionFileOffset,
			DataReferenceIndex: p.dataRefIndexFor(id),
			BaseOffset:         0,
			Extents: []IlocExtent{{
				Offset: newOffsets[id],
				Length: newLengths[id],
			}},
		})
	}
	iloc.Items = newItems
	iloc.BaseOffsetSize = 0
	// Width 8 keeps the iloc size stable under WriteTo's absolute-offset
	// patch step regardless of the final file size.
	iloc.OffsetSize = 8
	iloc.LengthSize = 8

	// 3. iinf: drop removed entries, append the new mime infe.
	newEntries := make([]*Infe, 0, len(iinf.Entries)+1)
	for _, e := range iinf.Entries {
		if !p.drop[e.ItemID] {
			newEntries = append(newEntries, e)
		}
	}
	if p.addID != 0 {
		infe := &Infe{
			FullBoxHeader: FullBoxHeader{Version: 2, Flags: 0},
			ItemID:        p.addID,
			ItemType:      FourCCOf("mime"),
			ItemName:      p.addMIME,
			ContentType:   p.addMIME,
		}
		newEntries = append(newEntries, infe)
	}
	iinf.Entries = newEntries

	// 4. iref: prune dropped targets, append the new cdsc link.
	p.applyIref(ct)

	// 5. Swap the mdat and reset the parse-time offset bookkeeping so the
	// container is immediately re-readable after the mutation.
	ct.Mdat = &Mdat{Data: mdat.Bytes()}
	ct.MdatOffset = 0
	ct.ResetIlocOffsets()
	return nil
}

// dataRefIndexFor preserves the source item's data_reference_index (zero
// in every AVIF this package builds); newly added items default to zero.
func (p *mutationPlan) dataRefIndexFor(id uint32) uint16 {
	return p.dataRefIndex[id]
}

// applyIref prunes removed item IDs from every cdsc entry targeting the
// primary image and appends the newly added item. Empty cdsc entries are
// deleted; an iref box that becomes empty is removed from the meta.
func (p *mutationPlan) applyIref(ct *Container) {
	primaryID := ct.PrimaryItemID()
	var iref *Iref
	for _, ch := range ct.Meta.Children {
		if ir, ok := ch.(*Iref); ok {
			iref = ir
			break
		}
	}

	if iref == nil {
		if p.addID == 0 {
			return
		}
		iref = &Iref{FullBoxHeader: FullBoxHeader{Version: 0}}
		if p.addID > 0xffff {
			iref.Version = 1
		}
		iref.Entries = []IrefEntry{{
			Type:   TypeCdsc,
			FromID: primaryID,
			ToIDs:  []uint32{p.addID},
		}}
		p.insertIref(ct, iref)
		return
	}

	newEntries := make([]IrefEntry, 0, len(iref.Entries)+1)
	added := false
	for _, e := range iref.Entries {
		if e.Type == TypeCdsc && e.FromID == primaryID {
			kept := make([]uint32, 0, len(e.ToIDs)+1)
			for _, to := range e.ToIDs {
				if !p.drop[to] {
					kept = append(kept, to)
				}
			}
			if p.addID != 0 && !added {
				kept = append(kept, p.addID)
				added = true
			}
			if len(kept) > 0 {
				e.ToIDs = kept
				newEntries = append(newEntries, e)
			}
			continue
		}
		// References of other kinds (auxl/dimg/...): drop only the
		// removed IDs if they happen to appear, keep the entry.
		if len(p.drop) > 0 {
			kept := e.ToIDs[:0:0]
			for _, to := range e.ToIDs {
				if !p.drop[to] {
					kept = append(kept, to)
				}
			}
			e.ToIDs = kept
		}
		if len(e.ToIDs) > 0 {
			newEntries = append(newEntries, e)
		}
	}
	if p.addID != 0 && !added {
		newEntries = append(newEntries, IrefEntry{
			Type:   TypeCdsc,
			FromID: primaryID,
			ToIDs:  []uint32{p.addID},
		})
		added = true
	}
	if iref.Version == 0 {
		for _, e := range newEntries {
			if e.FromID > 0xffff {
				iref.Version = 1
				break
			}
			for _, to := range e.ToIDs {
				if to > 0xffff {
					iref.Version = 1
					break
				}
			}
		}
	}
	if len(newEntries) == 0 {
		p.removeIrefBox(ct)
		return
	}
	iref.Entries = newEntries
}

// insertIref places a new iref box at the conventional position: after
// iinf, before iprp when present, else at the end of the meta children.
func (p *mutationPlan) insertIref(ct *Container, iref *Iref) {
	children := ct.Meta.Children
	for i, ch := range children {
		if ch.BoxType() == TypeIprp {
			out := make([]Box, 0, len(children)+1)
			out = append(out, children[:i]...)
			out = append(out, iref)
			out = append(out, children[i:]...)
			ct.Meta.Children = out
			return
		}
	}
	ct.Meta.Children = append(children, iref)
}

// removeIrefBox drops the (now empty) iref box from the meta children.
func (p *mutationPlan) removeIrefBox(ct *Container) {
	children := ct.Meta.Children
	out := children[:0:0]
	for _, ch := range children {
		if ch.BoxType() != TypeIref {
			out = append(out, ch)
		}
	}
	ct.Meta.Children = out
}
