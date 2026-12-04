package run

import (
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
)

// ReleaseMetadataVars are the environment variables that carry the release (the commit) and nothing the function reads
// to behave. The list is fixed (DEV-1015): make it configurable only if a service needs it.
var ReleaseMetadataVars = []string{"APP_VERSION", "DD_VERSION", "DD_GIT_COMMIT_SHA"}

// keepDeployedReleaseMetadata is the manifest the run plans with: for a function whose package has the same code as the
// version the alias serves, the release metadata variables keep the values that are deployed, so a commit that did not
// touch the function does not change its configuration (no new version, no alias move, no cold start). A function whose
// code changed, that is new, whose live environment was not read, or that does not declare a variable, is left as it is.
// Any other change of the function still publishes, and the variables then keep the deployed values too.
// It returns a copy: the manifest of the package is never modified.
func keepDeployedReleaseMetadata(m model.Manifest, observed model.Snapshot) model.Manifest {
	var out model.Manifest
	copied := false
	for key, f := range m.Functions {
		o, ok := observed.Functions[key]
		if !ok || !o.Exists || o.PublishedCodeSHA256 == "" || len(o.Published.Env) == 0 || !model.SameCodeSHA256(f.ZipSHA256, o.PublishedCodeSHA256) {
			continue
		}
		if _, present, _ := cfgValue(f, planner.ClassifyKeyEnv); !present {
			continue
		}
		env := cfgMap(f, planner.ClassifyKeyEnv)
		changed := false
		for _, name := range ReleaseMetadataVars {
			want, declared := env[name]
			live, deployed := o.Published.Env[name]
			if declared && deployed && want != live {
				env[name], changed = live, true
			}
		}
		if !changed {
			continue
		}
		if !copied {
			out, copied = m, true
			out.Functions = make(map[string]model.ManifestFunction, len(m.Functions))
			for k, v := range m.Functions {
				out.Functions[k] = v
			}
		}
		cp := f
		cp.Config = make(map[string]model.ManifestField, len(f.Config))
		for k, v := range f.Config {
			cp.Config[k] = v
		}
		cp.Config[planner.ClassifyKeyEnv] = model.ManifestField{Action: model.FieldSet, Value: env}
		out.Functions[key] = cp
	}
	if !copied {
		return m
	}
	return out
}
