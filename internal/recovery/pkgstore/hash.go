package pkgstore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// hashDomain versions the hash formula. Change it with the formula.
const hashDomain = "draft-deploy/package/v1"

// SHA256Hex returns the hex sha256 of data.
func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ComputeHash returns the package hash of a manifest:
//
//	sha256( hashDomain \n version \n service \n stage \n account \n region \n
//	        for each function key in lexicographic order:
//	          key \n name \n zipSha256 \n json(config) \n )
//
// where json(config) is encoding/json output of ManifestFunction.Config
// (object keys sorted by the encoder). ReleaseID, ZipKey and Hash itself are
// excluded: the same code and configuration give the same hash whichever CI
// release produced them and wherever the files are stored.
func ComputeHash(m model.Manifest) (string, error) {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\n%d\n%s\n%s\n%s\n%s\n", hashDomain, m.Version, m.Service, m.Stage, m.Account, m.Region)
	for _, key := range slices.Sorted(maps.Keys(m.Functions)) {
		fn := m.Functions[key]
		cfg, err := json.Marshal(fn.Config)
		if err != nil {
			return "", fmt.Errorf("encoding config of %s: %w", key, err)
		}
		_, _ = fmt.Fprintf(h, "%s\n%s\n%s\n%s\n", key, fn.Name, fn.ZipSHA256, cfg)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
