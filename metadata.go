package goavif

import (
	"bytes"
	"io"

	"github.com/KarpelesLab/goavif/isobmff"
)

// Metadata is the restricted view of the Exif/XMP metadata carried by an
// AVIF file and linked to its primary image through "cdsc" item
// references. ExifBlock is the full on-wire Exif item (4-byte TIFF header
// offset prefix plus the TIFF block); TiffHeaderOffset is the offset
// within it at which the TIFF header begins (4 in conforming files).
// XMPData is the raw XMP packet. Either field is nil when absent.
//
// Problems lists per-item defects that did not prevent reading the valid
// metadata: duplicate or irrelevant items, wrong MIME types, dangling
// references, out-of-range or truncated payloads. The underlying items
// are preserved regardless.
type Metadata struct {
	ExifBlock        []byte
	TiffHeaderOffset uint32
	XMPData          []byte
	Problems         []isobmff.MetadataProblem
}

// ReadMetadata parses an AVIF stream and returns the Exif/XMP items
// associated with the primary image. It never decodes pixels.
func ReadMetadata(r io.Reader) (*Metadata, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	ct, err := isobmff.ParseContainer(data)
	if err != nil {
		return nil, err
	}
	pm, err := ct.PrimaryMetadata()
	if err != nil {
		return nil, err
	}
	out := &Metadata{Problems: pm.Problems}
	if pm.Exif != nil {
		out.ExifBlock = bytes.Clone(pm.Exif.ExifBlock)
		out.TiffHeaderOffset = pm.Exif.TiffHeaderOffset
	}
	if pm.XMP != nil {
		out.XMPData = bytes.Clone(pm.XMP.XMPData)
	}
	return out, nil
}

// ReplaceExifMetadata reads an AVIF stream, replaces the Exif item linked
// to its primary image and writes the complete rewritten file to w.
//
// tiffBlock is the raw Exif/TIFF block beginning with the "II" or "MM"
// byte-order mark; the required 4-byte offset prefix is added
// automatically. The pixel-coded items, properties and every unknown item
// are preserved byte-for-byte. The output is fully assembled in memory
// before w is touched, so a failure never leaves a partial file.
func ReplaceExifMetadata(r io.Reader, w io.Writer, tiffBlock []byte) error {
	return mutateMetadata(r, w, func(ct *isobmff.Container) error {
		return ct.ReplaceExifMetadata(tiffBlock)
	})
}

// ReplaceXMPMetadata reads an AVIF stream, replaces the XMP item linked to
// its primary image and writes the complete rewritten file to w. data must
// be a non-empty valid UTF-8 XMP packet containing an rdf:RDF root.
func ReplaceXMPMetadata(r io.Reader, w io.Writer, data []byte) error {
	return mutateMetadata(r, w, func(ct *isobmff.Container) error {
		return ct.ReplaceXMPMetadata(data)
	})
}

// RemoveExifMetadata reads an AVIF stream, removes every Exif item linked
// to its primary image (including the cdsc reference, infe, iloc entry
// and payload bytes) and writes the complete rewritten file to w.
func RemoveExifMetadata(r io.Reader, w io.Writer) error {
	return mutateMetadata(r, w, func(ct *isobmff.Container) error {
		return ct.RemoveExifMetadata()
	})
}

// RemoveXMPMetadata is the XMP counterpart of [RemoveExifMetadata].
func RemoveXMPMetadata(r io.Reader, w io.Writer) error {
	return mutateMetadata(r, w, func(ct *isobmff.Container) error {
		return ct.RemoveXMPMetadata()
	})
}

// AddExifMetadata reads an AVIF stream that currently has no Exif item,
// creates one from tiffBlock and writes the rewritten file to w. It fails
// when an Exif item is already linked; use [ReplaceExifMetadata] then.
func AddExifMetadata(r io.Reader, w io.Writer, tiffBlock []byte) error {
	return mutateMetadata(r, w, func(ct *isobmff.Container) error {
		return ct.AddExifMetadata(tiffBlock)
	})
}

// AddXMPMetadata reads an AVIF stream that currently has no XMP item,
// creates one carrying data and writes the rewritten file to w. It fails
// when an XMP item is already linked; use [ReplaceXMPMetadata] then.
func AddXMPMetadata(r io.Reader, w io.Writer, data []byte) error {
	return mutateMetadata(r, w, func(ct *isobmff.Container) error {
		return ct.AddXMPMetadata(data)
	})
}

// mutateMetadata runs one in-place container mutation and serializes the
// result. Encode builds the whole output before w.Write, so any error
// leaves the destination untouched.
func mutateMetadata(r io.Reader, w io.Writer, fn func(*isobmff.Container) error) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	ct, err := isobmff.ParseContainer(data)
	if err != nil {
		return err
	}
	if err := fn(ct); err != nil {
		return err
	}
	out, err := ct.Encode()
	if err != nil {
		return err
	}
	_, err = w.Write(out)
	return err
}
