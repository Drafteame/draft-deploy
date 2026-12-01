package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

type ServiceConfig struct {
	Stage         string                    `json:"stage"`
	Region        string                    `json:"region"`
	Name          string                    `json:"name"`
	Type          string                    `json:"type"`
	Role          string                    `json:"role"`
	Observability string                    `json:"observability"`
	Runtime       string                    `json:"runtime"`
	Architecture  string                    `json:"architecture"`
	Timeout       int                       `json:"timeout"`
	MemorySize    int                       `json:"memorySize"`
	BuildTags     string                    `json:"buildTags"`
	Environment   map[string]string         `json:"environment"`
	Layers        []string                  `json:"layers"`
	VPC           *VPCConfig                `json:"vpc"`
	Tags          map[string]string         `json:"tags"`
	LogRetention  int                       `json:"logRetentionDays,omitempty"`
	Alias         string                    `json:"alias"`
	HTTPAPI       *HTTPAPIConfig            `json:"httpApi"`
	Functions     map[string]FunctionConfig `json:"functions"`
	Resources     *ResourcesConfig          `json:"resources,omitempty"`
	// Rollout is read by the recoverable mode only (the classic deploy refuses it).
	Rollout *RolloutSettings `json:"rollout,omitempty"`
}

// RolloutSettings are the deploy-wide settings of a service that the recoverable mode reads.
type RolloutSettings struct {
	// ParallelDeploys is how many deploys of the release (the CI matrix size) share the
	// Lambda API quota of the account at once; it sets the rate each process starts at.
	// 0 (absent) means 1, the right value for a deploy of one service. The flag
	// --parallel-deploys and DRAFT_DEPLOY_PARALLEL_DEPLOYS take precedence.
	ParallelDeploys int `json:"parallelDeploys,omitempty"`
	// Concurrency is the size of the worker pool of the recoverable deploy (1 to 25; nil: the default, 10).
	Concurrency *int `json:"concurrency,omitempty"`
}

const ManagedBy = "draft-deploy"

// ResourceSpec makes ownership explicit. A matching name is never enough to
// make draft-deploy adopt an existing resource.
type ResourceSpec struct {
	ManagedBy       string `json:"managedBy,omitempty"`
	Name            string `json:"name,omitempty"`
	Ref             string `json:"ref,omitempty"`
	ReplaceOnChange bool   `json:"replaceOnChange,omitempty"`
}

type ResourcesConfig struct {
	Role     *RoleConfig             `json:"role,omitempty"`
	Policies map[string]PolicyConfig `json:"policies,omitempty"`
	Queues   map[string]QueueConfig  `json:"queues,omitempty"`
	HTTPAPI  *ResourceSpec           `json:"httpApi,omitempty"`
}

type RoleConfig struct {
	Resource      ResourceSpec `json:"resource"`
	TrustServices []string     `json:"trustServices,omitempty"`
	PolicyNames   []string     `json:"policyNames,omitempty"`
}

type PolicyConfig struct {
	Document map[string]any `json:"document"`
}

type QueueConfig struct {
	Resource        ResourceSpec `json:"resource"`
	DeadLetterQueue string       `json:"deadLetterQueue,omitempty"`
}

// HTTPAPIConfig holds service-level API Gateway settings. Routes themselves
// are declared by function httpApi events.
type HTTPAPIConfig struct {
	APIID       string         `json:"apiId,omitempty"`
	DomainName  string         `json:"domainName,omitempty"`
	MappingKey  string         `json:"mappingKey,omitempty"`
	Stage       string         `json:"stage,omitempty"`
	CORS        map[string]any `json:"cors,omitempty"`
	Metrics     bool           `json:"metrics"`
	BasePath    string         `json:"basePath,omitempty"`
	RouteHealth bool           `json:"routeHealth"`
}

func (h *HTTPAPIConfig) EffectiveMappingKey() string {
	if h.MappingKey != "" {
		return h.MappingKey
	}
	return h.BasePath
}

// logRetention returns how many days a function's logs are kept: its own
// value, else the service's. Zero means the config sets none.
func (s *ServiceConfig) logRetention(fn FunctionConfig) int {
	if fn.LogRetention != nil {
		return *fn.LogRetention
	}
	return s.LogRetention
}

type VPCConfig struct {
	SecurityGroupIDs []string `json:"securityGroupIds"`
	SubnetIDs        []string `json:"subnetIds"`
}

type FunctionConfig struct {
	MemorySize             *int              `json:"memorySize,omitempty"`
	Timeout                *int              `json:"timeout,omitempty"`
	Concurrency            *int              `json:"concurrency,omitempty"`
	ProvisionedConcurrency *int              `json:"provisionedConcurrency,omitempty"`
	Role                   string            `json:"role,omitempty"`
	Environment            map[string]string `json:"environment,omitempty"`
	Destinations           *Destinations     `json:"destinations,omitempty"`
	AllowUnsafeDeploy      bool              `json:"allowUnsafeDeploy,omitempty"`
	LogRetention           *int              `json:"logRetentionDays,omitempty"`
	Events                 []map[string]any  `json:"events,omitempty"`
}

type Destinations struct {
	OnFailure string `json:"onFailure,omitempty"`
	OnSuccess string `json:"onSuccess,omitempty"`
}

type ResolvedFunction struct {
	AWSName                string
	Alias                  string
	SourceDir              string
	Timeout                int
	MemorySize             int
	Role                   string
	Environment            map[string]string
	Layers                 []string
	VPC                    *VPCConfig
	Concurrency            *int
	ProvisionedConcurrency *int
	Destinations           *Destinations
	AllowUnsafeDeploy      bool
	LogRetentionDays       int
	Architecture           string
	Runtime                string
	BuildTags              string
	Events                 []map[string]any
}

// Parse decodes the JSON rendered from service.pkl.
func Parse(data []byte) (*ServiceConfig, error) {
	var cfg ServiceConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parsing service config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validating service config: %w", err)
	}

	return &cfg, nil
}

func (s *ServiceConfig) FunctionAWSName(funcKey string) string {
	return fmt.Sprintf("%s-%s-%s", s.Name, s.Stage, funcKey)
}

// Environments returns the service environment followed by the environment
// of each function in keys, or of every function when keys is empty. The maps
// are shared, so in-place edits reach the config.
func (s *ServiceConfig) Environments(keys ...string) []map[string]string {
	envs := []map[string]string{s.Environment}
	if len(keys) == 0 {
		for _, fn := range s.Functions {
			envs = append(envs, fn.Environment)
		}
		return envs
	}
	for _, key := range keys {
		envs = append(envs, s.Functions[key].Environment)
	}
	return envs
}

func (s *ServiceConfig) ResolveFunction(funcKey string) (ResolvedFunction, error) {
	fn, ok := s.Functions[funcKey]
	if !ok {
		return ResolvedFunction{}, fmt.Errorf("function %q not found in service config", funcKey)
	}

	// Triggers, permissions and provisioned concurrency all hang off the alias.
	if s.Alias == "" {
		return ResolvedFunction{}, fmt.Errorf("function %q has no alias: `alias` is missing in service.pkl", funcKey)
	}

	resolved := ResolvedFunction{
		AWSName:           s.FunctionAWSName(funcKey),
		Alias:             s.Alias,
		Timeout:           s.Timeout,
		MemorySize:        s.MemorySize,
		Role:              s.Role,
		Architecture:      s.Architecture,
		Runtime:           s.Runtime,
		BuildTags:         s.BuildTags,
		VPC:               s.VPC,
		AllowUnsafeDeploy: fn.AllowUnsafeDeploy,
		LogRetentionDays:  s.logRetention(fn),
	}

	env := make(map[string]string, len(s.Environment))
	for k, v := range s.Environment {
		env[k] = v
	}
	resolved.Environment = env

	if fn.Timeout != nil {
		resolved.Timeout = *fn.Timeout
	}
	if fn.MemorySize != nil {
		resolved.MemorySize = *fn.MemorySize
	}
	if fn.Role != "" {
		resolved.Role = fn.Role
	}
	if fn.Concurrency != nil {
		resolved.Concurrency = fn.Concurrency
	}
	if fn.ProvisionedConcurrency != nil {
		resolved.ProvisionedConcurrency = fn.ProvisionedConcurrency
	}
	if fn.Destinations != nil {
		resolved.Destinations = fn.Destinations
	}

	for k, v := range fn.Environment {
		resolved.Environment[k] = v
	}

	resolved.Layers = s.Layers
	events, err := s.resolveEvents(fn.Events)
	if err != nil {
		return ResolvedFunction{}, fmt.Errorf("function %q events: %w", funcKey, err)
	}
	resolved.Events = events

	return resolved, nil
}

func (s *ServiceConfig) resolveEvents(events []map[string]any) ([]map[string]any, error) {
	resolved := make([]map[string]any, len(events))
	for i, event := range events {
		copyEvent := make(map[string]any, len(event))
		for key, value := range event {
			copyEvent[key] = value
		}
		if raw, ok := event["sqs"].(map[string]any); ok {
			if queue, ok := raw["queue"].(string); ok && raw["arn"] == nil {
				arn, err := s.QueueARN(queue)
				if err != nil {
					return nil, err
				}
				copySQS := make(map[string]any, len(raw)+1)
				for key, value := range raw {
					copySQS[key] = value
				}
				copySQS["arn"] = arn
				copyEvent["sqs"] = copySQS
			}
		}
		resolved[i] = copyEvent
	}
	return resolved, nil
}

func FindSourceDir(serviceDir, funcKey string) (string, error) {
	cmdDir := filepath.Join(serviceDir, "cmd")

	var found string

	err := filepath.WalkDir(cmdDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() && d.Name() == funcKey {
			mainPath := filepath.Join(path, "main.go")
			if _, statErr := os.Stat(mainPath); statErr == nil {
				found = path
				return filepath.SkipAll
			}
		}

		return nil
	})

	if err != nil {
		return "", fmt.Errorf("searching for function source: %w", err)
	}

	if found == "" {
		return "", fmt.Errorf("source directory for function %q not found under %s", funcKey, cmdDir)
	}

	return found, nil
}
