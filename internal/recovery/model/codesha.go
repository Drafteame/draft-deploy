package model

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
)

// SameCodeSHA256 reports whether a and b are the same SHA-256 digest when each is
// either hex (the manifest's ZipSHA256) or base64 (what Lambda reports in
// CodeSha256). A value that is neither form only matches an identical, non-empty
// string.
func SameCodeSHA256(a, b string) bool {
	x, y := decodeCodeSHA256(a), decodeCodeSHA256(b)
	if x == nil || y == nil {
		return a == b && a != ""
	}
	return bytes.Equal(x, y)
}

func decodeCodeSHA256(s string) []byte {
	if len(s) == 64 {
		if b, err := hex.DecodeString(s); err == nil {
			return b
		}
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == 32 {
		return b
	}
	return nil
}
