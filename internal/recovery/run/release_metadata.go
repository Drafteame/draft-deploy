package run

import (
	"context"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// ReleaseMetadataVars are the environment variables that carry the release (the commit) and nothing the function reads
// to behave. The list lives in config so that plan can use it too (DEV-1366).
var ReleaseMetadataVars = config.ReleaseMetadataVars

// keepDeployedReleaseMetadata is the manifest the run plans with: for a function whose package has the same code as the
// version the alias serves, the release metadata variables keep the values that are deployed, so a commit that did not
// touch the function does not change its configuration (no new version, no alias move, no cold start). A function whose
// code changed, that is new, whose live environment was not read, or that does not declare a variable, is left as it is.
// Any other change of the function still publishes, and the variables then keep the deployed values too.
// It returns a copy: the manifest of the package is never modified.
func keepDeployedReleaseMetadata(m model.Manifest, observed model.Snapshot) model.Manifest {
	out, _ := releaseMetadata(m, observed)
	return out
}

// What the run decided about the release metadata of a function (function.release_metadata).
const (
	MetadataKept  = "kept"
	MetadataReset = "reset"
)

// Why the release metadata of a function is reset (function.release_metadata_reason). Only
// ReasonLiveEnvEmpty is a fallback that deserves a warning: the code did not change and the live environment could not
// say what is deployed, so every commit would publish the function again.
const (
	ReasonNew          = "new_function"
	ReasonCodeChanged  = "code_changed"
	ReasonNoEnv        = "no_environment_declared"
	ReasonLiveEnvEmpty = "live_environment_empty"
)

// MetadataDecision is what releaseMetadata decided for one function.
type MetadataDecision struct{ State, Reason string }

// releaseMetadata is keepDeployedReleaseMetadata plus the decision taken for every function of the manifest, so that
// a fallback is never silent: the caller puts it in the trace and warns when it is ReasonLiveEnvEmpty.
func releaseMetadata(m model.Manifest, observed model.Snapshot) (model.Manifest, map[string]MetadataDecision) {
	var out model.Manifest
	copied := false
	decisions := make(map[string]MetadataDecision, len(m.Functions))
	for key, f := range m.Functions {
		o, ok := observed.Functions[key]
		switch {
		case !ok || !o.Exists || o.PublishedCodeSHA256 == "":
			decisions[key] = MetadataDecision{MetadataReset, ReasonNew}
			continue
		case !model.SameCodeSHA256(f.ZipSHA256, o.PublishedCodeSHA256):
			decisions[key] = MetadataDecision{MetadataReset, ReasonCodeChanged}
			continue
		}
		if _, present, _ := cfgValue(f, planner.ClassifyKeyEnv); !present {
			decisions[key] = MetadataDecision{MetadataReset, ReasonNoEnv}
			continue
		}
		if len(o.Published.Env) == 0 {
			decisions[key] = MetadataDecision{MetadataReset, ReasonLiveEnvEmpty}
			continue
		}
		decisions[key] = MetadataDecision{State: MetadataKept}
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
		return m, decisions
	}
	return out, decisions
}

// withReleaseMetadata adds to the function metas the decision about the release metadata (function.release_metadata and
// its reason) and records a warning for the fallback that matters: the code is the same and the live environment is
// empty, so the deployed metadata cannot be kept.
func (s *Session) withReleaseMetadata(ctx context.Context, metas map[string]telemetry.FunctionMeta, class planner.ClassifyResult) map[string]telemetry.FunctionMeta {
	for _, f := range class.Functions {
		d, ok := s.metadata[f.Key]
		if !ok {
			continue
		}
		meta := metas[f.Name]
		meta.ReleaseMetadata, meta.ReleaseMetadataReason = d.State, d.Reason
		metas[f.Name] = meta
		telemetry.Event(ctx, telemetry.EventReleaseMetadata, telemetry.ReleaseMetadataInfo{Function: f.Name, State: d.State, Reason: d.Reason})
		if d.Reason == ReasonLiveEnvEmpty {
			s.planWarnings = append(s.planWarnings, "function "+f.Key+": the live environment is empty, so the deployed release metadata cannot be kept: the package values apply")
		}
	}
	return metas
}
