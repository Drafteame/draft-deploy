package model

// Manifest is the document that says what a package deploys. It is written to
// S3 next to the ZIPs by prepare (P1), never overwritten, and verified by hash
// before any deploy uses it (P2). A retry always uses exactly this package.
type Manifest struct {
	Version   int                         `json:"version"` // format version; unknown -> INCOMPATIBLE_EXECUTOR
	Service   string                      `json:"service"`
	Stage     string                      `json:"stage"`
	Account   string                      `json:"account"`
	Region    string                      `json:"region"`
	ReleaseID string                      `json:"releaseId,omitempty"` // CI release that originated it
	Functions map[string]ManifestFunction `json:"functions"`
	// Hash identifies the package: same code and config give the same hash.
	Hash string `json:"hash"`
}

// ManifestFunction is the desired state of one function.
type ManifestFunction struct {
	Name      string                   `json:"name"`
	ZipKey    string                   `json:"zipKey"`
	ZipSHA256 string                   `json:"zipSha256"`
	Config    map[string]ManifestField `json:"config"`
}

// ManifestField is one configuration field with its action. Secrets are never
// stored: Ref points at SSM or Secrets Manager (name and version).
type ManifestField struct {
	Action FieldAction `json:"action"`
	Value  any         `json:"value,omitempty"`
	Ref    string      `json:"ref,omitempty"`
}

// ManifestVersion is the manifest format version this build understands.
const ManifestVersion = 1
