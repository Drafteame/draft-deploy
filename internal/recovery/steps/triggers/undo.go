package triggers

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// modeUndo is the SYNC_TRIGGERS mode of a rollback: it puts the event source mappings a deploy changed back.
const modeUndo = "undo"

// ModeUndo is the mode of the SYNC_TRIGGERS steps a rollback writes.
const ModeUndo = modeUndo

// MappingAPI is the part of Lambda a rollback needs to undo a sync.
type MappingAPI interface {
	ListEventSourceMappings(ctx context.Context, in *lambda.ListEventSourceMappingsInput, opts ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error)
	// ListTags reads the owner and operation tags of a mapping: a mapping the operation created is found even when the
	// SYNC_TRIGGERS step that created it failed and recorded nothing.
	ListTags(ctx context.Context, in *lambda.ListTagsInput, opts ...func(*lambda.Options)) (*lambda.ListTagsOutput, error)
	UpdateEventSourceMapping(ctx context.Context, in *lambda.UpdateEventSourceMappingInput, opts ...func(*lambda.Options)) (*lambda.UpdateEventSourceMappingOutput, error)
}

// Undoer undoes the event source mapping changes a deploy recorded in its SYNC_TRIGGERS result (MappingChange):
//   - a mapping the deploy created is DISABLED (Enabled=false), never deleted: deleting loses the checkpoint of the stream or
//     the position in the queue, and a disabled mapping can be enabled again;
//   - a mapping the deploy only updated gets its previous batch size, batching window, response types and maximum
//     concurrency back, when the ledger has them.
//   - a mapping the deploy enabled or disabled (Reenabled, Disabled) gets its previous state back.
//
// What it cannot do is reported by Unrestorable, never silently skipped: an unset batching window or maximum concurrency
// cannot be cleared by UpdateEventSourceMapping, and a deploy that recorded no mapping (an older release, or a sync that a cut
// closed from AWS) leaves nothing to undo from. EventBridge rules, their targets and permissions are not undone.
type Undoer struct {
	run   Runner
	lam   MappingAPI
	guard func() error
}

// NewUndoer validates its arguments.
func NewUndoer(run Runner, lam MappingAPI, guard func() error) (*Undoer, error) {
	if run == nil || lam == nil || guard == nil {
		return nil, fmt.Errorf("%w: an engine, a Lambda client and the lease guard are required", ErrInvalidInput)
	}
	return &Undoer{run: run, lam: lam, guard: guard}, nil
}

// UndoInput is what one SYNC_TRIGGERS apply row recorded for a function.
type UndoInput struct {
	Function string
	Alias    string
	// OpID is the operation being rolled back. Every mapping it created carries its op tag (OpTagKey), so the undo finds
	// them on AWS even when the recorded mappings miss some (a SYNC_TRIGGERS step that failed records none).
	OpID     string
	Mappings []MappingChange
}

// RecordedMappings reads the mappings a SYNC_TRIGGERS result recorded. recorded is false when the result has no record
// (written before the record existed, or closed from what AWS showed): the deploy may have changed mappings, but which is unknown.
func RecordedMappings(result string) (mappings []MappingChange, recorded bool) {
	var r struct {
		Mappings *[]MappingChange `json:"mappings"`
	}
	if json.Unmarshal([]byte(result), &r) != nil || r.Mappings == nil {
		return nil, false
	}
	return *r.Mappings, true
}

// Unrestorable lists, in words, what undoing the changes cannot put back. Names a UUID and a field, never a value.
func Unrestorable(changes []MappingChange) []string {
	var out []string
	for _, c := range changes {
		switch {
		case c.UUID == "":
			out = append(out, fmt.Sprintf("a %s mapping the deploy created has no recorded id, so it stays enabled", c.Source))
		case c.Created:
		default:
			if c.PreviousMaximumBatchingWindow == nil {
				out = append(out, fmt.Sprintf("mapping %s: it had no batching window and Lambda cannot clear one, so the deploy's window stays", c.UUID))
			}
			if c.Source == "sqs" && c.PreviousMaximumConcurrency == nil {
				out = append(out, fmt.Sprintf("mapping %s: it had no maximum concurrency and Lambda cannot clear one, so the deploy's value stays", c.UUID))
			}
		}
	}
	return out
}

func (u *Undoer) desired(in UndoInput) string {
	return canonical(map[string]any{"function": in.Function, "alias": in.Alias, "mode": modeUndo, "mappings": in.Mappings})
}

// DesiredOf reads the mappings an undo row recorded in its desired value (to resolve a row a cut left pending).
func DesiredOf(desired string) (UndoInput, bool) {
	var d struct {
		Function string          `json:"function"`
		Alias    string          `json:"alias"`
		Mode     string          `json:"mode"`
		Mappings []MappingChange `json:"mappings"`
	}
	if json.Unmarshal([]byte(desired), &d) != nil || d.Mode != modeUndo {
		return UndoInput{}, false
	}
	return UndoInput{Function: d.Function, Alias: d.Alias, Mappings: d.Mappings}, true
}

// Undo runs the undo of one function as a SYNC_TRIGGERS step (mode undo). It is idempotent: it reads each mapping first and only
// writes what is not back yet, and a mapping that is gone is done.
func (u *Undoer) Undo(ctx context.Context, in UndoInput) (engine.Result, error) {
	return u.run.Run(ctx, engine.Spec{
		Kind: model.StepSyncTriggers, Function: in.Function, Desired: u.desired(in), Verify: u.VerifyUndo(in), AfterFailed: true,
		Call: func(ctx context.Context) (string, error) {
			owned, err := u.owned(ctx, in)
			if err != nil {
				return "", err
			}
			for _, c := range slices.Concat(in.Mappings, owned) {
				if err := u.undoOne(ctx, in, c); err != nil {
					return "", err
				}
			}
			return canonical(map[string]any{"mode": modeUndo, "mappings": len(in.Mappings) + len(owned)}), nil
		},
	})
}

// listAll reads every event source mapping of the function alias.
func (u *Undoer) listAll(ctx context.Context, in UndoInput) ([]lambdatypes.EventSourceMappingConfiguration, error) {
	var out []lambdatypes.EventSourceMappingConfiguration
	var marker *string
	for {
		page, err := u.lam.ListEventSourceMappings(ctx, &lambda.ListEventSourceMappingsInput{FunctionName: aws.String(in.Function + ":" + in.Alias), Marker: marker})
		if err != nil {
			return nil, safe("ListEventSourceMappings", err)
		}
		out = append(out, page.EventSourceMappings...)
		if page.NextMarker == nil || *page.NextMarker == "" {
			return out, nil
		}
		marker = page.NextMarker
	}
}

func (u *Undoer) find(ctx context.Context, in UndoInput, uuid string) (lambdatypes.EventSourceMappingConfiguration, bool, error) {
	all, err := u.listAll(ctx, in)
	if err != nil {
		return lambdatypes.EventSourceMappingConfiguration{}, false, err
	}
	for _, m := range all {
		if aws.ToString(m.UUID) == uuid {
			return m, true, nil
		}
	}
	return lambdatypes.EventSourceMappingConfiguration{}, false, nil
}

// findChange finds the mapping a recorded change is about. A duplicate the sync disabled stays on the unqualified function;
// every other change is about a mapping of the alias.
func (u *Undoer) findChange(ctx context.Context, in UndoInput, c MappingChange) (lambdatypes.EventSourceMappingConfiguration, bool, error) {
	if !c.Duplicate {
		return u.find(ctx, in, c.UUID)
	}
	var marker *string
	for {
		page, err := u.lam.ListEventSourceMappings(ctx, &lambda.ListEventSourceMappingsInput{FunctionName: aws.String(in.Function), Marker: marker})
		if err != nil {
			return lambdatypes.EventSourceMappingConfiguration{}, false, safe("ListEventSourceMappings", err)
		}
		for _, m := range page.EventSourceMappings {
			if aws.ToString(m.UUID) == c.UUID {
				return m, true, nil
			}
		}
		if page.NextMarker == nil || *page.NextMarker == "" {
			return lambdatypes.EventSourceMappingConfiguration{}, false, nil
		}
		marker = page.NextMarker
	}
}

// owned returns the mappings of the function alias that the operation created (op tag and owner tag), as Created changes
// not already in in.Mappings. A mapping created without the owner tag (the deploy role lacked lambda:TagResource) is not
// found here: it stays, and Unrestorable and the rollback say so.
func (u *Undoer) owned(ctx context.Context, in UndoInput) ([]MappingChange, error) {
	if in.OpID == "" {
		return nil, nil
	}
	all, err := u.listAll(ctx, in)
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, c := range in.Mappings {
		known[c.UUID] = true
	}
	var out []MappingChange
	for _, m := range all {
		uuid := aws.ToString(m.UUID)
		arn := aws.ToString(m.EventSourceMappingArn)
		if known[uuid] || arn == "" {
			continue
		}
		tags, err := u.lam.ListTags(ctx, &lambda.ListTagsInput{Resource: aws.String(arn)}, singleLambda)
		if err != nil {
			return nil, safe("ListTags", err)
		}
		if tags.Tags[OwnerTagKey] != OwnerTagValue || tags.Tags[OpTagKey] != in.OpID {
			continue
		}
		out = append(out, MappingChange{UUID: uuid, Source: sourceOf(aws.ToString(m.EventSourceArn)), Created: true})
	}
	return out, nil
}

// sourceOf names the kind of event source of a mapping, from its ARN.
func sourceOf(arn string) string {
	for _, k := range []string{"sqs", "kinesis", "dynamodb"} {
		if strings.Contains(arn, ":"+k+":") {
			return k
		}
	}
	return "unknown"
}

func isDisabled(m lambdatypes.EventSourceMappingConfiguration) bool {
	st := aws.ToString(m.State)
	return st == "Disabled" || st == "Disabling"
}

func (u *Undoer) undoOne(ctx context.Context, in UndoInput, c MappingChange) error {
	if c.UUID == "" {
		return nil // reported by Unrestorable
	}
	m, found, err := u.findChange(ctx, in, c)
	if err != nil || !found {
		return err // a mapping that is gone is the wanted state
	}
	up := &lambda.UpdateEventSourceMappingInput{UUID: aws.String(c.UUID)}
	switch {
	case c.Created:
		if isDisabled(m) {
			return nil
		}
		up.Enabled = aws.Bool(false)
	default:
		restore := !sameFields(m, c)
		disable := c.Reenabled && !isDisabled(m)
		enable := c.Disabled && isDisabled(m)
		if !restore && !disable && !enable && !c.Moved {
			return nil
		}
		if c.Moved {
			// The sync moved it from the unqualified function to the alias: it goes back there.
			up.FunctionName = aws.String(c.PreviousFunction)
		}
		if restore {
			up.BatchSize = c.PreviousBatchSize
			up.MaximumBatchingWindowInSeconds = c.PreviousMaximumBatchingWindow
			for _, ft := range c.PreviousResponseTypes {
				up.FunctionResponseTypes = append(up.FunctionResponseTypes, lambdatypes.FunctionResponseType(ft))
			}
			if c.PreviousMaximumConcurrency != nil {
				up.ScalingConfig = &lambdatypes.ScalingConfig{MaximumConcurrency: c.PreviousMaximumConcurrency}
			}
		}
		if disable {
			up.Enabled = aws.Bool(false)
		}
		if enable {
			up.Enabled = aws.Bool(true)
		}
	}
	if err := u.guard(); err != nil {
		return err
	}
	_, err = u.lam.UpdateEventSourceMapping(ctx, up, singleLambda)
	if isNotFound(err) {
		return nil
	}
	return safe("UpdateEventSourceMapping", err)
}

// sameFields: the mapping already has every value the change recorded (a value the change does not have is not compared).
func sameFields(m lambdatypes.EventSourceMappingConfiguration, c MappingChange) bool {
	if c.PreviousBatchSize != nil && aws.ToInt32(m.BatchSize) != *c.PreviousBatchSize {
		return false
	}
	if c.PreviousMaximumBatchingWindow != nil && aws.ToInt32(m.MaximumBatchingWindowInSeconds) != *c.PreviousMaximumBatchingWindow {
		return false
	}
	if c.PreviousMaximumConcurrency != nil && (m.ScalingConfig == nil || aws.ToInt32(m.ScalingConfig.MaximumConcurrency) != *c.PreviousMaximumConcurrency) {
		return false
	}
	if len(c.PreviousResponseTypes) > 0 && !(len(m.FunctionResponseTypes) == len(c.PreviousResponseTypes) && string(m.FunctionResponseTypes[0]) == c.PreviousResponseTypes[0]) {
		return false
	}
	return true
}

// VerifyUndo reads AWS and says whether every recorded mapping is back (created ones disabled, updated ones at their
// previous values) or gone.
func (u *Undoer) VerifyUndo(in UndoInput) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		owned, err := u.owned(ctx, in)
		if err != nil {
			return false, "", err
		}
		for _, c := range slices.Concat(in.Mappings, owned) {
			if c.UUID == "" {
				continue
			}
			m, found, err := u.findChange(ctx, in, c)
			if err != nil {
				return false, "", err
			}
			if !found {
				continue
			}
			if c.Moved {
				return false, "", nil // still on the alias: the move is not undone
			}
			if c.Created && !isDisabled(m) {
				return false, "", nil
			}
			if !c.Created && (!sameFields(m, c) || (c.Reenabled && !isDisabled(m)) || (c.Disabled && isDisabled(m))) {
				return false, "", nil
			}
		}
		return true, canonical(map[string]any{"mode": modeUndo, "verified": true}), nil
	}
}
