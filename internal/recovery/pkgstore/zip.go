package pkgstore

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"slices"
	"time"
)

// fixedMTime is the modification time of every entry (the ZIP epoch).
var fixedMTime = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

// Normalize rewrites a ZIP so that equal contents give equal bytes: entries
// sorted by name, fixed mtime, mode 0755 for every file and no comments.
// Setting Modified makes archive/zip write the Extended Timestamp extra field,
// but always with the same fixed value, so the output stays deterministic.
// Directories and non-regular entries (symlinks) are dropped: Lambda bundles
// here only hold regular files.
//
// The bytes also depend on the Go toolchain (compress/flate with Deflate): a
// different Go version may produce a different ZIP for the same input, hence a
// new package hash. That is accepted, see ComputeHash.
//
// A deflated entry keeps its compressed stream: only the header is rewritten, so a normalization costs a copy and
// not an inflate plus a deflate (0.5 s of CPU for a 50 MB binary). The stream is the one build.createZip wrote with
// the default level, which is what a recompression here would produce, byte for byte (see
// TestNormalizeKeepsTheBytesOfARecompression). Any other method is recompressed.
func Normalize(src []byte) ([]byte, error) {
	r, err := zip.NewReader(bytes.NewReader(src), int64(len(src)))
	if err != nil {
		return nil, fmt.Errorf("reading zip: %w", err)
	}
	files := slices.Clone(r.File)
	slices.SortFunc(files, func(a, b *zip.File) int {
		switch {
		case a.Name < b.Name:
			return -1
		case a.Name > b.Name:
			return 1
		}
		return 0
	})

	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, f := range files {
		if !f.Mode().IsRegular() {
			continue
		}
		h := &zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: fixedMTime}
		h.SetMode(0o755)
		var err error
		if f.Method == zip.Deflate {
			err = copyRaw(w, f, h)
		} else {
			err = recompress(w, f, h)
		}
		if err != nil {
			return nil, fmt.Errorf("writing %s: %w", f.Name, err)
		}
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("finalizing zip: %w", err)
	}
	return buf.Bytes(), nil
}

// copyRaw writes f into w under header h with the compressed stream of f as it is. The sizes and the CRC come
// from f, and the data descriptor flag is set as CreateHeader sets it, so the bytes are those of a recompression.
func copyRaw(w *zip.Writer, f *zip.File, h *zip.FileHeader) error {
	raw, err := f.OpenRaw()
	if err != nil {
		return fmt.Errorf("opening %s: %w", f.Name, err)
	}
	h.CRC32, h.CompressedSize64, h.UncompressedSize64 = f.CRC32, f.CompressedSize64, f.UncompressedSize64
	h.Flags |= dataDescriptorFlag
	h.CreatorVersion = h.CreatorVersion&0xff00 | zipVersion20 // what CreateHeader sets, keeping the host byte of SetMode
	h.ReaderVersion = zipVersion20
	// CreateHeader derives the MS-DOS time fields and the extended timestamp field from Modified; CreateRaw does not.
	t := h.Modified.UTC()
	h.ModifiedDate = uint16(t.Year()-1980)<<9 | uint16(t.Month())<<5 | uint16(t.Day())
	h.ModifiedTime = uint16(t.Hour())<<11 | uint16(t.Minute())<<5 | uint16(t.Second()/2)
	var ext [9]byte
	binary.LittleEndian.PutUint16(ext[0:], 0x5455) // extended timestamp
	binary.LittleEndian.PutUint16(ext[2:], 5)      // size: flags byte and one uint32
	ext[4] = 1                                     // flags: modification time
	binary.LittleEndian.PutUint32(ext[5:], uint32(t.Unix()))
	h.Extra = append(h.Extra, ext[:]...)
	fw, err := w.CreateRaw(h)
	if err != nil {
		return err
	}
	_, err = io.Copy(fw, raw)
	return err
}

// recompress inflates f and deflates it again under header h.
func recompress(w *zip.Writer, f *zip.File, h *zip.FileHeader) error {
	rc, err := f.Open()
	if err != nil {
		return fmt.Errorf("opening %s: %w", f.Name, err)
	}
	defer func() { _ = rc.Close() }()
	fw, err := w.CreateHeader(h)
	if err != nil {
		return err
	}
	_, err = io.Copy(fw, rc) //nolint:gosec // Lambda bundles are trusted build output.
	return err
}

// dataDescriptorFlag is bit 3 of the general purpose flags: sizes and CRC follow the data.
const dataDescriptorFlag = 0x8

// zipVersion20 is the version needed to extract a deflated entry (2.0).
const zipVersion20 = 20
