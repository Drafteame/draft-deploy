package pkgstore

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"maps"
	"slices"
	"strconv"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// hashDomain versions the hash formula. Change it with the formula.
const hashDomain = "draft-deploy/package/v1"

// writeField feeds one field into h as uvarint(len) + bytes, so no value can
// shift into its neighbour (a name containing a newline cannot collide).
func writeField(h hash.Hash, v string) {
	var n [binary.MaxVarintLen64]byte
	_, _ = h.Write(n[:binary.PutUvarint(n[:], uint64(len(v)))])
	_, _ = h.Write([]byte(v))
}

// ComputeHash returns the package hash of a manifest: the sha256 of these
// fields, each written as uvarint(byte length) followed by its bytes:
//
//	hashDomain, version (decimal), service, stage, account, region,
//	then, only for a --function package, "scope" and the key,
//	then for each function key in lexicographic order:
//	  key, name, zipSha256, json(config)
//
// json(config) is encoding/json output of ManifestFunction.Config (object keys
// sorted by the encoder). ReleaseID, ZipKey and Hash itself are excluded: the
// same code and configuration give the same hash whichever CI release produced
// them and wherever the files are stored.
//
// The hash covers zipSha256, which is the hash of the normalized ZIP bytes.
// Those depend on the Go toolchain (compiler output, compress/flate), so the
// same source built with another Go version yields a new hash. That is safe:
// it only means a new package, never a wrong one.
func ComputeHash(m model.Manifest) (string, error) {
	h := sha256.New()
	for _, v := range []string{hashDomain, strconv.Itoa(m.Version), m.Service, m.Stage, m.Account, m.Region} {
		writeField(h, v)
	}
	if m.Scope != "" { // only a --function package: the hash of a whole-service one does not move
		writeField(h, "scope")
		writeField(h, m.Scope)
	}
	if len(m.Skipped) > 0 { // an executor that ignores the field fails the hash instead of deleting them
		writeField(h, "skipped")
		for _, key := range slices.Sorted(slices.Values(m.Skipped)) {
			writeField(h, key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(m.Functions)) {
		fn := m.Functions[key]
		cfg, err := json.Marshal(fn.Config)
		if err != nil {
			return "", fmt.Errorf("encoding config of %s: %w", key, err)
		}
		for _, v := range []string{key, fn.Name, fn.ZipSHA256, string(cfg)} {
			writeField(h, v)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// SHA256Hex returns the hex sha256 of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
