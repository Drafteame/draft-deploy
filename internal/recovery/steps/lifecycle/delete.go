package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// DeleteMode says why a function is deleted; it decides what the step requires
// before it may run.
type DeleteMode int

const (
	// DeleteAfterValidation deletes a function that left the package, after the
	// whole service was validated.
	DeleteAfterValidation DeleteMode = iota + 1
	// DeleteCreated deletes (in a rollback) a function the deploy created.
	DeleteCreated
)

func (m DeleteMode) String() string {
	switch m {
	case DeleteAfterValidation:
		return "after_validation"
	case DeleteCreated:
		return "created_in_operation"
	}
	return "invalid"
}

// DefaultAlias is the alias draft-deploy manages.
const DefaultAlias = "live"

// DeleteInput describes one DELETE_FUNCTION step.
type DeleteInput struct {
	Name string
	// Alias is the alias draft-deploy manages (default "live"): the only one the
	// function may have.
	Alias string
	Mode  DeleteMode
	// CreatedInOp is the operation whose ledger holds the CREATE_FUNCTION of this
	// function. Required for DeleteCreated, refused otherwise.
	CreatedInOp string
}

func (in DeleteInput) alias() string {
	if in.Alias == "" {
		return DefaultAlias
	}
	return in.Alias
}

func (in DeleteInput) validate() error {
	if err := validName(in.Name); err != nil {
		return err
	}
	switch {
	case in.Mode == DeleteAfterValidation && in.CreatedInOp == "":
		return nil
	case in.Mode == DeleteCreated && in.CreatedInOp != "":
		return nil
	}
	return fmt.Errorf("%w: mode %s with creating operation %q", ErrInvalidInput, in.Mode, in.CreatedInOp)
}

// DeleteFunction deletes the function (see the package documentation). It reads
// the ledger first; when the gate refuses it returns the error before anything is
// written or called.
func (s *Steps) DeleteFunction(ctx context.Context, in DeleteInput) (engine.Result, error) {
	if err := s.check(); err != nil {
		return engine.Result{}, err
	}
	if err := in.validate(); err != nil {
		return engine.Result{}, err
	}
	if s.Guard == nil {
		return engine.Result{}, fmt.Errorf("%w: a lease guard is required to delete", ErrInvalidInput)
	}
	if s.Aliases == nil || (in.Mode == DeleteAfterValidation && s.Triggers == nil) {
		return engine.Result{}, fmt.Errorf("%w: the listings that protect a delete are not wired", ErrInvalidInput)
	}
	if err := s.gate(ctx, in); err != nil {
		return engine.Result{}, err
	}
	return s.Engine.Run(ctx, engine.Spec{
		Kind:     model.StepDeleteFunction,
		Function: in.Name,
		Desired:  canonical(map[string]any{"function": in.Name, "mode": in.Mode.String(), "alias": in.alias()}),
		Call:     func(ctx context.Context) (string, error) { return s.deleteCall(ctx, in) },
		Verify:   s.VerifyDelete(in.Name),
		// Only the rollback delete is a rollback step: a forward delete never
		// starts after a FAILED step.
		AfterFailed: in.Mode == DeleteCreated,
	})
}

// gate checks the ledger. Nothing is written and AWS is not called here.
func (s *Steps) gate(ctx context.Context, in DeleteInput) error {
	if in.Mode == DeleteCreated {
		return s.gateCreated(ctx, in)
	}
	steps, err := s.Ledger.ListSteps(ctx, s.PK, s.OpID)
	if err != nil {
		return fmt.Errorf("lifecycle: read the ledger: %w", err)
	}
	validated := false
	for _, st := range steps {
		if st.Status != model.StepConfirmed {
			return fmt.Errorf("%w: %s is %s", ErrLedgerNotClean, st.SK, st.Status)
		}
		switch {
		case st.Kind == model.StepValidateService:
			if !validationPassed(st.Result) {
				return fmt.Errorf("%w: %s was confirmed without a passed healthcheck", ErrValidationPending, st.SK)
			}
			validated = true
		case validated && st.Kind != model.StepDeleteFunction && st.Kind != model.StepTakeover:
			return fmt.Errorf("%w: %s (%s) came after the validation", ErrValidationPending, st.SK, st.Kind)
		}
	}
	if !validated {
		return ErrValidationPending
	}
	return nil
}

// gateCreated requires a CONFIRMED CREATE_FUNCTION of the function in the
// operation that created it.
func (s *Steps) gateCreated(ctx context.Context, in DeleteInput) error {
	steps, err := s.Ledger.ListSteps(ctx, s.PK, in.CreatedInOp)
	if err != nil {
		return fmt.Errorf("lifecycle: read the ledger of %s: %w", in.CreatedInOp, err)
	}
	for _, st := range steps {
		if st.Kind != model.StepCreateFunction || st.Status != model.StepConfirmed {
			continue
		}
		var d struct {
			Function string `json:"function"`
		}
		if json.Unmarshal([]byte(st.Desired), &d) == nil && d.Function == in.Name {
			return nil
		}
	}
	return fmt.Errorf("%w: %s in %s", ErrNotCreatedByOperation, in.Name, in.CreatedInOp)
}

// deleteCall runs right after the engine's lease guard. It reads AWS before the
// irreversible call.
func (s *Steps) deleteCall(ctx context.Context, in DeleteInput) (string, error) {
	_, err := s.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(in.Name)})
	if err != nil {
		if telemetry.ClassifyError(err) == telemetry.ClassNotFound {
			return canonical(map[string]any{"outcome": "already_absent"}), nil
		}
		return "", err
	}
	if err := s.protect(ctx, in); err != nil {
		return "", err
	}
	// Rule 5: the guard goes immediately before the irreversible call, with no
	// I/O in between.
	guard := s.Guard
	if s.StrongGuard != nil {
		guard = func() error { return s.StrongGuard(ctx) }
	}
	if err := guard(); err != nil {
		return "", fmt.Errorf("lifecycle: lease guard refused the delete: %w", err)
	}
	// No Qualifier (it would delete one version) and no RevisionId (DeleteFunction
	// does not accept it).
	if _, err := s.Lambda.DeleteFunction(ctx, &lambda.DeleteFunctionInput{FunctionName: aws.String(in.Name)}); err != nil {
		if telemetry.ClassifyError(err) == telemetry.ClassNotFound {
			return canonical(map[string]any{"outcome": "already_absent"}), nil // the wanted state already holds
		}
		return "", err
	}
	return canonical(map[string]any{"outcome": "deleted"}), nil
}

// protect refuses the delete when AWS holds something the deploy does not own.
// The SPEC's "verify it has no triggers" is about triggers that the deploy itself
// creates (SYNC_TRIGGERS); any event source mapping found here blocks the delete,
// whoever made it.
// The errors carry counts, never what was read.
func (s *Steps) protect(ctx context.Context, in DeleteInput) error {
	aliasNames, err := s.listAliases(ctx, in)
	if err != nil {
		return err
	}
	if in.Mode == DeleteAfterValidation {
		targets := []string{in.Name}
		for _, a := range aliasNames {
			targets = append(targets, in.Name+":"+a)
		}
		for _, t := range targets {
			n, err := s.countMappings(ctx, t)
			if err != nil {
				return err
			}
			if n > 0 {
				return fmt.Errorf("%w: it has %d event source mapping(s); the triggers must be removed first", ErrDeleteProtected, n)
			}
		}
	}
	return nil
}

func (s *Steps) listAliases(ctx context.Context, in DeleteInput) ([]string, error) {
	var names []string
	var marker *string
	for {
		out, err := s.Aliases.ListAliases(ctx, &lambda.ListAliasesInput{FunctionName: aws.String(in.Name), Marker: marker})
		if err != nil {
			return nil, err
		}
		for _, a := range out.Aliases {
			name := aws.ToString(a.Name)
			if name != in.alias() {
				return nil, fmt.Errorf("%w: it has an alias other than %q", ErrDeleteProtected, in.alias())
			}
			if a.RoutingConfig != nil && len(a.RoutingConfig.AdditionalVersionWeights) > 0 {
				return nil, fmt.Errorf("%w: alias %q is splitting traffic (a rollout is in course)", ErrDeleteProtected, name)
			}
			names = append(names, name)
		}
		if marker = out.NextMarker; marker == nil || *marker == "" {
			return names, nil
		}
	}
}

func (s *Steps) countMappings(ctx context.Context, target string) (int, error) {
	n := 0
	var marker *string
	for {
		out, err := s.Triggers.ListEventSourceMappings(ctx, &lambda.ListEventSourceMappingsInput{FunctionName: aws.String(target), Marker: marker})
		if err != nil {
			return 0, err
		}
		n += len(out.EventSourceMappings)
		if marker = out.NextMarker; marker == nil || *marker == "" {
			return n, nil
		}
	}
}

// VerifyDelete is the engine.VerifyFunc of a delete: the change is there when the
// function no longer exists.
func (s *Steps) VerifyDelete(name string) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		_, err := s.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(name)})
		switch {
		case err == nil:
			return false, "", nil
		case telemetry.ClassifyError(err) == telemetry.ClassNotFound:
			return true, canonical(map[string]any{"outcome": "deleted"}), nil
		}
		return false, "", err
	}
}

// validationPassed: the VALIDATE_SERVICE result says the healthcheck passed. A
// skipped healthcheck, or a result without the field, is not a validation.
func validationPassed(result string) bool {
	var r struct {
		Healthcheck string `json:"healthcheck"`
	}
	return json.Unmarshal([]byte(result), &r) == nil && r.Healthcheck == "passed"
}
