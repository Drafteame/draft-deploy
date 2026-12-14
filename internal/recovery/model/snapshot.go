package model

// Snapshot is a photo of AWS for one service, produced by observe (L1) and
// consumed by the planner, drift detection, baseline and adopt. It carries no
// secret values, only references (name and version in SSM or Secrets Manager).
type Snapshot struct {
	Functions map[string]FunctionSnapshot `json:"functions"` // key: function key
}

// Only returns a copy of the snapshot with the functions of keep: the view of a
// --function run (the other functions are out of its scope).
func (s Snapshot) Only(keep func(key string) bool) Snapshot {
	out := Snapshot{Functions: map[string]FunctionSnapshot{}}
	for k, f := range s.Functions {
		if keep(k) {
			out.Functions[k] = f
		}
	}
	return out
}

// CarryOver returns a copy of s with the functions of base that keep rejects added
// as they are: the new baseline of a --function run is the observation of its scope
// plus the rest of the previous baseline, carried over untouched.
func (s Snapshot) CarryOver(base Snapshot, keep func(key string) bool) Snapshot {
	out := Snapshot{Functions: make(map[string]FunctionSnapshot, len(s.Functions))}
	for k, f := range base.Functions {
		if !keep(k) {
			out.Functions[k] = f
		}
	}
	for k, f := range s.Functions {
		out.Functions[k] = f
	}
	return out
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
	// Latest is the configuration of $LATEST (Published is the one of the
	// version the alias points to). omitzero keeps a snapshot without it
	// byte-identical to the old encoding (S4 Put idempotency). Nobody fills it yet: L1 does (see CONTRACTS).
	Latest PublishedConfig `json:"latest,omitzero"`
	// VersionCodeSHA256 maps a published version number to its code hash. Filled
	// by L1; lets a verifier check any version, not only the alias target.
	VersionCodeSHA256 map[string]string `json:"versionCodeSha256,omitempty"`
	// State and LastUpdateStatus come from the function configuration (for
	// example Active, and Successful, InProgress or Failed). A photo taken in the
	// middle of an update must not read as stable (L2, L3, X2).
	State            string `json:"state,omitempty"`
	LastUpdateStatus string `json:"lastUpdateStatus,omitempty"`
	CodeSHA256       string `json:"codeSha256,omitempty"` // $LATEST
	// PublishedCodeSHA256 is the code hash of the version the alias points to,
	// for drift detection (L3) and for verifying a publish (X2, X3).
	PublishedCodeSHA256 string `json:"publishedCodeSha256,omitempty"`
	// Fields that live outside the version.
	ReservedConcurrency    *int32 `json:"reservedConcurrency,omitempty"`
	ProvisionedConcurrency *int32 `json:"provisionedConcurrency,omitempty"`
	// ProvisionedStatus is IN_PROGRESS, READY or FAILED (empty when there is no
	// provisioned concurrency); ProvisionedReason carries AWS's StatusReason.
	ProvisionedStatus string            `json:"provisionedStatus,omitempty"`
	ProvisionedReason string            `json:"provisionedReason,omitempty"`
	AsyncInvoke       map[string]string `json:"asyncInvoke,omitempty"`
	Tags              map[string]string `json:"tags,omitempty"`
}

// PublishedConfig holds the fields that travel inside a published version, so
// moving the live alias restores them.
type PublishedConfig struct {
	Runtime    string   `json:"runtime,omitempty"`
	Handler    string   `json:"handler,omitempty"`
	MemoryMB   int32    `json:"memoryMb,omitempty"`
	TimeoutSec int32    `json:"timeoutSec,omitempty"`
	Layers     []string `json:"layers,omitempty"`
	// Env holds the variable VALUES of the observed configuration, in memory
	// only: it is NEVER serialized (json:"-", dynamodbav:"-"), so the type itself
	// keeps values out of the baseline (S3), DynamoDB, spans and logs. X3 and the
	// current deploy use it to compare $LATEST against what is expected. What is
	// persisted is EnvKeys and RevisionID (see "Política de env en el baseline").
	Env map[string]string `json:"-" dynamodbav:"-"`
	// EnvKeys are the variable NAMES, sorted. Persisted instead of the values.
	EnvKeys []string `json:"envKeys,omitempty"`
	// RevisionID is the RevisionId of the published configuration, the version
	// the alias points to. A change in it, or in EnvKeys, is env drift.
	RevisionID string `json:"revisionId,omitempty"`
	SnapStart  string `json:"snapStart,omitempty"`
	Role       string `json:"role,omitempty"`
	// Architectures, e.g. ["arm64"]. Draft-deploy writes it, so drift and
	// rollback must see it.
	Architectures []string `json:"architectures,omitempty"`
	// VPC placement; both lists sorted. Empty means the function is not in a VPC.
	VPCSubnetIDs        []string `json:"vpcSubnetIds,omitempty"`
	VPCSecurityGroupIDs []string `json:"vpcSecurityGroupIds,omitempty"`
	// VPCIPv6AllowedForDualStack is the IPv6 flag of the VPC config.
	VPCIPv6AllowedForDualStack bool `json:"vpcIpv6AllowedForDualStack,omitempty"`
	// Further version-level settings (contract-9; L1 reads them in a later round).
	EphemeralStorageMB int32  `json:"ephemeralStorageMb,omitempty"`
	Tracing            string `json:"tracing,omitempty"`    // Active or PassThrough
	DeadLetter         string `json:"deadLetter,omitempty"` // target ARN
	KMSKeyArn          string `json:"kmsKeyArn,omitempty"`
	// FileSystemConfigs is sorted by ARN.
	FileSystemConfigs []FileSystemConfig `json:"fileSystemConfigs,omitempty"`
	Logging           *LoggingConfig     `json:"logging,omitempty"`
}

// FileSystemConfig is one EFS access point mounted by the function.
type FileSystemConfig struct {
	ARN            string `json:"arn"`
	LocalMountPath string `json:"localMountPath"`
}

// LoggingConfig is the advanced logging configuration of a function.
type LoggingConfig struct {
	LogFormat           string `json:"logFormat,omitempty"`
	LogGroup            string `json:"logGroup,omitempty"`
	ApplicationLogLevel string `json:"applicationLogLevel,omitempty"`
	SystemLogLevel      string `json:"systemLogLevel,omitempty"`
}
