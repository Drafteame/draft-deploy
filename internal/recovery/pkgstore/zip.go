package pkgstore

import (
	"archive/zip"
	"bytes"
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
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("opening %s: %w", f.Name, err)
		}
		h := &zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: fixedMTime}
		h.SetMode(0o755)
		fw, err := w.CreateHeader(h)
		if err == nil {
			_, err = io.Copy(fw, rc) //nolint:gosec // Lambda bundles are trusted build output.
		}
		_ = rc.Close()
		if err != nil {
			return nil, fmt.Errorf("writing %s: %w", f.Name, err)
		}
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("finalizing zip: %w", err)
	}
	return buf.Bytes(), nil
}
