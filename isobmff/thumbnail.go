package isobmff

import "sort"

// FindThumbnailItemIDs returns the item IDs associated with primaryID
// through a "thmb" item reference (HEIF §6.8.3), in a stable order.
//
// In the iref model a thumbnail relation is stored as
//
//	thmb: from_item_ID = primary item, to_item_ID = thumbnail item
//
// so only entries whose Type is [TypeThmb] and whose FromID equals
// primaryID are considered. Other reference kinds ("auxl", "dimg",
// "cdsc", …) never qualify, which keeps alpha auxiliary items, grid
// tiles and unrelated derived images out of the result even when they
// share an iref box with the thumbnail entries.
//
// The result is de-duplicated and sorted ascending so callers get
// deterministic selection across repeated parses of the same file;
// reference order inside the container is not relied upon. Invalid
// targets (ID 0, self-reference, items absent from iinf, cycles that
// lead back to primaryID) are skipped. Returns nil (with no error) when
// no thumbnail reference exists.
func (ct *Container) FindThumbnailItemIDs(primaryID uint32) []uint32 {
	if ct == nil || ct.Meta == nil || primaryID == 0 {
		return nil
	}
	known := ct.knownItemIDs()
	seen := make(map[uint32]struct{})
	var out []uint32
	for _, ch := range ct.Meta.Children {
		iref, ok := ch.(*Iref)
		if !ok {
			continue
		}
		for _, e := range iref.Entries {
			if e.Type != TypeThmb || e.FromID != primaryID {
				continue
			}
			for _, id := range e.ToIDs {
				if id == 0 || id == primaryID {
					continue
				}
				if _, ok := known[id]; !ok {
					// Dangling reference: target is not declared in iinf.
					continue
				}
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
				out = append(out, id)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// knownItemIDs returns the set of every item ID declared in iinf. A
// thumbnail target missing from this set is a dangling reference and
// can never be decoded.
func (ct *Container) knownItemIDs() map[uint32]struct{} {
	iinf := ct.findIinf()
	if iinf == nil {
		return nil
	}
	known := make(map[uint32]struct{}, len(iinf.Entries))
	for _, e := range iinf.Entries {
		known[e.ItemID] = struct{}{}
	}
	return known
}

// ItemSpatialExtents returns the width/height declared by the ispe
// property associated with itemID. The third return value is false when
// the item has no ipma entry, no ispe association, or a zero-valued
// ispe box. Property indices that point outside ipco are ignored.
func (ct *Container) ItemSpatialExtents(itemID uint32) (width, height uint32, ok bool) {
	iprp := ct.findIprp()
	if iprp == nil || iprp.Ipco == nil {
		return 0, 0, false
	}
	for _, m := range iprp.Ipma {
		for _, e := range m.Entries {
			if e.ItemID != itemID {
				continue
			}
			for _, a := range e.Associations {
				if a.PropertyIndex == 0 || int(a.PropertyIndex) > len(iprp.Ipco.Properties) {
					continue
				}
				if ispe, isIspe := iprp.Ipco.Properties[a.PropertyIndex-1].(*Ispe); isIspe {
					if ispe.Width > 0 && ispe.Height > 0 {
						return ispe.Width, ispe.Height, true
					}
				}
			}
		}
	}
	return 0, 0, false
}
