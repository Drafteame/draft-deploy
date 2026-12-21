package config

import (
	"fmt"
	"strings"
)

// IsProd accepts the stage names used by service configuration and CI.
func IsProd(stage string) bool {
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case "prod", "production":
		return true
	default:
		return false
	}
}

func IsDev(stage string) bool {
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case "dev", "development":
		return true
	default:
		return false
	}
}

func IsProductive(stage string) bool { return IsProd(stage) }

type DeploySource string

const (
	DeploySourceUnknown DeploySource = "unknown"
	DeploySourceLocal   DeploySource = "local"
	DeploySourceCI      DeploySource = "ci"
)

func IsCI(source DeploySource) bool { return source == DeploySourceCI }

func ParseDeploySource(value string) (DeploySource, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "local", "":
		return DeploySourceLocal, nil
	case "ci":
		return DeploySourceCI, nil
	default:
		return DeploySourceUnknown, fmt.Errorf("unsupported deploy source %q: use local or CI", value)
	}
}

// ReleaseMetadataVars are the environment variables that carry the release (the commit) and nothing the function reads
// to behave. The list is fixed (DEV-1015): make it configurable only if a service needs it. The deploy keeps the deployed
// values for a function whose code did not change, and plan does not report them (DEV-1366).
var ReleaseMetadataVars = []string{"APP_VERSION", "DD_VERSION", "DD_GIT_COMMIT_SHA"}
