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
	// Scope is the function key of a `--function` package: the package holds only that
	// function, and the run deploys it without touching, deleting or pruning the rest of
	// the service (the other functions stay as the baseline has them). Empty: the package
	// is the whole service. It is part of the hash only when set.
	Scope string `json:"scope,omitempty"`
	// Skipped lists the function keys the service config disables for the stage: they
	// are not in Functions, and the run neither reads, compares, deletes nor prunes
	// them (a function that exists in AWS stays as it is) and carries their previous
	// baseline entries over. Empty on a --function package. Sorted. It is part of the
	// hash only when set.
	Skipped []string `json:"skipped,omitempty"`
	// Hash identifies the package: same code and config give the same hash.
	Hash string `json:"hash"`
	// BaseGeneration is STATE.generation read by prepare (read-only GetItem)
	// when --state-table is set. A new OP takes it as its baseGeneration, so a
	// package prepared before another deploy is rejected (StalePackageError)
	// unless reauthorized. nil = prepare had no table or an older executor:
	// the OP takes the generation current at its start. It is NOT part of
	// Hash: the same code and config keep the same hash.
	BaseGeneration *int64 `json:"baseGeneration,omitempty"`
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
