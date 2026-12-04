package commands

import (
	"runtime/debug"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Every run of the recoverable deploy reports the build as deploy.tool.version
// (version and short commit, "v0.12.0+89bc89e"): the replay of the trace to CI
// Visibility does not carry the resource's service.version.
func init() { telemetry.SetToolVersion(toolVersion(Version, Commit, debug.ReadBuildInfo)) }

// toolVersion is version plus "+commit". The commit comes from the build flags
// and, without them, from the VCS data go build stamps into the binary.
func toolVersion(version, commit string, info func() (*debug.BuildInfo, bool)) string {
	if commit == "" {
		if bi, ok := info(); ok {
			for _, s := range bi.Settings {
				if s.Key == "vcs.revision" && len(s.Value) >= 7 {
					commit = s.Value[:7]
				}
			}
		}
	}
	if commit == "" {
		return version
	}
	return version + "+" + commit
}
