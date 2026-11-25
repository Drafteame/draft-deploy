package model

// Snapshot is a photo of AWS for one service, produced by observe (L1) and
// consumed by the planner, drift detection, baseline and adopt. It carries no
// secret values, only references (name and version in SSM or Secrets Manager).
type Snapshot struct {
	Functions map[string]FunctionSnapshot `json:"functions"` // key: function key
}

// FunctionSnapshot is the observed state of one Lambda function.
type FunctionSnapshot struct {
	Name         string             `json:"name"`
	Exists       bool               `json:"exists"`
	RevisionID   string             `json:"revisionId,omitempty"` // function-level, for RevisionId guards
	AliasName    string             `json:"aliasName,omitempty"`
	AliasRevID   string             `json:"aliasRevisionId,omitempty"`
	AliasRouting map[string]float64 `json:"aliasRouting,omitempty"` // version -> weight, e.g. {"42":1}
	Versions     []string           `json:"versions,omitempty"`
	Published    PublishedConfig    `json:"published"`
	// State and LastUpdateStatus come from the function configuration (for
	// example Active, and Successful, InProgress or Failed). A photo taken in the
	// middle of an update must not read as stable (L2, L3, X2).
	State            string `json:"state,omitempty"`
	LastUpdateStatus string `json:"lastUpdateStatus,omitempty"`
	CodeSHA256   string             `json:"codeSha256,omitempty"` // $LATEST
	// PublishedCodeSHA256 is the code hash of the version the alias points to,
	// for drift detection (L3) and for verifying a publish (X2, X3).
	PublishedCodeSHA256 string `json:"publishedCodeSha256,omitempty"`
	// Fields that live outside the version.
	ReservedConcurrency    *int32            `json:"reservedConcurrency,omitempty"`
	ProvisionedConcurrency *int32            `json:"provisionedConcurrency,omitempty"`
	// ProvisionedStatus is IN_PROGRESS, READY or FAILED (empty when there is no
	// provisioned concurrency); ProvisionedReason carries AWS's StatusReason.
	ProvisionedStatus string `json:"provisionedStatus,omitempty"`
	ProvisionedReason string `json:"provisionedReason,omitempty"`
	AsyncInvoke            map[string]string `json:"asyncInvoke,omitempty"`
	Tags                   map[string]string `json:"tags,omitempty"`
}

// PublishedConfig holds the fields that travel inside a published version, so
// moving the live alias restores them.
type PublishedConfig struct {
	Runtime    string            `json:"runtime,omitempty"`
	Handler    string            `json:"handler,omitempty"`
	MemoryMB   int32             `json:"memoryMb,omitempty"`
	TimeoutSec int32             `json:"timeoutSec,omitempty"`
	Layers     []string          `json:"layers,omitempty"`
	Env        map[string]string `json:"env,omitempty"` // secrets as references only
	SnapStart  string            `json:"snapStart,omitempty"`
	Role       string            `json:"role,omitempty"`
	// Architectures, e.g. ["arm64"]. Draft-deploy writes it, so drift and
	// rollback must see it.
	Architectures []string `json:"architectures,omitempty"`
	// VPC placement; both lists sorted. Empty means the function is not in a VPC.
	VPCSubnetIDs        []string `json:"vpcSubnetIds,omitempty"`
	VPCSecurityGroupIDs []string `json:"vpcSecurityGroupIds,omitempty"`
}
