package planner

import (
	"errors"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

func init() {
	// Teach telemetry the class of classification errors (no import cycle).
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrClassifyInput):
			return telemetry.ClassValidation, true
		case errors.Is(err, ErrClassifyPending):
			return telemetry.ClassConflict, true // a function is busy updating: retry
		}
		return "", false // ErrClassifyFailed stays "unknown"
	})
}

// ClassifyTraceInfo returns the counts of the plan for the recovery.plan span
// (opened by G1; L2 opens no span). It is pure. Counting rule: a function is
// counted in every facet it changes, so CODE_AND_CONFIG adds to both
// ChangedCode and ChangedConfig and the facets can sum to more than the number
// of functions. RuntimeOnly counts functions that only change fields outside
// the version (OutOfVersionOnly); Unchanged is NOOP; New is CREATE. Drift and
// IAM fields are left for L3 and L5 to fill.
func ClassifyTraceInfo(res ClassifyResult) telemetry.PlanInfo {
	var p telemetry.PlanInfo
	for _, f := range res.Functions {
		switch f.Class {
		case model.ClassCreate:
			p.New++
		case model.ClassDelete:
			p.Delete++
		case model.ClassNoop:
			p.Unchanged++
		case model.ClassCodeOnly:
			p.ChangedCode++
		case model.ClassCodeAndConfig:
			p.ChangedCode++
			p.ChangedConfig++
		case model.ClassConfigOnly:
			if f.OutOfVersionOnly {
				p.RuntimeOnly++
			} else {
				p.ChangedConfig++
			}
		}
	}
	return p
}
