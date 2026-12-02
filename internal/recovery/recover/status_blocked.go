package recover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// statusScanner is the only DynamoDB call `status --blocked` adds to the ones
// awsapi.DynamoDB already has. *dynamodb.Client satisfies it. awsapi.DynamoDB
// does not have Scan (K0 contract), so the command takes the scanner next to
// the store instead of widening that interface.
type statusScanner interface {
	Scan(ctx context.Context, in *dynamodb.ScanInput, opts ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error)
}

// BlockedService is one entry of `status --blocked`.
type BlockedService struct {
	Service     string `json:"service"`
	Stage       string `json:"stage"`
	Account     string `json:"account"`
	Region      string `json:"region"`
	OperationID string `json:"operationId"`
	// TraceID is the trace id of the first run of the operation (optional,
	// omitted when the operation was recorded without tracing).
	TraceID string `json:"traceId,omitempty"`
	// Reason is the model.BlockReason code ("" when the operation is missing).
	Reason  model.BlockReason `json:"reason"`
	Message string            `json:"message"`
	// Step is OP.blockedStep (0 when unknown).
	Step int64 `json:"step"`
	// InterruptedOnboarding is true (optional, omitted otherwise) when the
	// first deploy of the service reserved it (generation 0, no OP row) and
	// its lease has expired or has no owner. Reason is then "" and
	// SuggestedCommand is `resume`.
	InterruptedOnboarding bool `json:"interruptedOnboarding,omitempty"`
	// OnboardingInProgress is true (optional, omitted otherwise) for the same
	// shape while the lease is still valid. Reason is "" and SuggestedCommand
	// is "" (nothing to run: wait).
	OnboardingInProgress bool `json:"onboardingInProgress,omitempty"`
	// Since is reserved: the model records no block time yet, so it is always
	// null in schemaVersion 1. When the model gains one it is filled in
	// (epoch milliseconds, UTC) without a version bump.
	Since            *int64 `json:"since"`
	SuggestedCommand string `json:"suggestedCommand"`
}

// BlockedReport is the document written by `status --blocked --json`. It is a
// CONTRACT with the daily reminder of the api repo (C4).
//
// Schema (schemaVersion 1):
//
//	{
//	  "schemaVersion": 1,
//	  "count": 1,
//	  "blocked": [
//	    {
//	      "service": "igaming",            // string
//	      "stage": "prod",                 // string
//	      "account": "123456789012",       // string
//	      "region": "us-east-1",           // string
//	      "operationId": "01J...",         // string, "" when unknown
//	      "traceId": "4bf92f35...",        // optional: trace id of the first run, omitted when none
//	      "reason": "AWS_RESULT_UNKNOWN",  // model.BlockReason code, "" when unknown
//	      "message": "an AWS call ...",    // the reason in words
//	      "step": 2,                       // blocked step number, 0 when unknown
//	      "interruptedOnboarding": true,   // optional: only for an interrupted first deploy (generation 0, no OP row, lease expired or no owner)
//	      "onboardingInProgress": true,    // optional: same shape with a valid lease (live first deploy)
//	      "since": null,                   // reserved, always null for now
//	      "suggestedCommand": "draft-deploy resume --service-name igaming --stage prod"
//	    }
//	  ]
//	}
//
// "unreadable" ({"pk","error"} objects) is always an array too; see
// BlockedReport.Unreadable. The exit code is != 0 when it is not empty.
//
// "blocked" is always an array (empty when nothing is blocked), sorted by
// account, region, service and stage. The exit code is 0 whether or not there
// are blocked services, and != 0 only if "unreadable" is not empty. Unknown fields must be ignored by readers.
type BlockedReport struct {
	SchemaVersion int              `json:"schemaVersion"`
	Count         int              `json:"count"`
	Blocked       []BlockedService `json:"blocked"`
	// Unreadable lists blocked rows that could not be read completely (a
	// STATE that does not decode, an OP read that failed). They are NOT in
	// Blocked. Added within schemaVersion 1: always an array, empty when all
	// rows were readable. Readers must treat a non-empty list as a warning.
	Unreadable []BlockedUnreadable `json:"unreadable"`
}

// BlockedUnreadable is a row of `status --blocked` that could not be read.
// PK is the partition key of the row ("" when even that is missing) and Error
// is a short description.
type BlockedUnreadable struct {
	PK    string `json:"pk"`
	Error string `json:"error"`
}

// ErrBlockedUnreadable is returned by `status --blocked` (after printing the
// report) when some blocked rows could not be read, so the exit code is != 0.
var ErrBlockedUnreadable = errors.New("some blocked services could not be read")

// Blocked lists every service whose STATE has availability BLOCKED, scanning
// the table with a consistent read and following LastEvaluatedKey. The table is
// small; if it grows, a GSI on availability replaces the scan.
func (r *StatusReader) Blocked(ctx context.Context) (BlockedReport, error) {
	if r.scanner == nil || r.table == "" {
		return BlockedReport{}, errors.New("status --blocked needs a scanner and a table")
	}
	states, unreadable, err := r.scanBlocked(ctx)
	if err != nil {
		return BlockedReport{}, err
	}
	sort.Slice(states, func(i, j int) bool { return states[i].PK < states[j].PK })
	rep := BlockedReport{SchemaVersion: StatusSchemaVersion, Blocked: []BlockedService{}, Unreadable: unreadable}
	for _, st := range states {
		svc, err := r.blockedService(ctx, st)
		if err != nil {
			rep.Unreadable = append(rep.Unreadable, BlockedUnreadable{PK: st.PK, Error: err.Error()})
			continue
		}
		rep.Blocked = append(rep.Blocked, svc)
	}
	sort.SliceStable(rep.Unreadable, func(i, j int) bool { return rep.Unreadable[i].PK < rep.Unreadable[j].PK })
	rep.Count = len(rep.Blocked)
	return rep, nil
}

func (r *StatusReader) scanBlocked(ctx context.Context) ([]model.State, []BlockedUnreadable, error) {
	in := &dynamodb.ScanInput{
		TableName:        aws.String(r.table),
		FilterExpression: aws.String("#a0 = :v0 AND #a1 = :v1"),
		ExpressionAttributeNames: map[string]string{
			"#a0": "SK",
			"#a1": "availability",
		},
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":v0": &types.AttributeValueMemberS{Value: model.SKState},
			":v1": &types.AttributeValueMemberS{Value: string(model.AvailabilityBlocked)},
		},
		ConsistentRead: aws.Bool(true),
	}
	var states []model.State
	unreadable := []BlockedUnreadable{}
	for {
		out, err := r.scanner.Scan(ctx, in)
		if err != nil {
			return nil, nil, fmt.Errorf("scanning %s for blocked services: %w", r.table, err)
		}
		for _, it := range out.Items {
			var st model.State
			if err := attributevalue.UnmarshalMap(it, &st); err != nil {
				pk, _ := it["PK"].(*types.AttributeValueMemberS)
				u := BlockedUnreadable{Error: fmt.Sprintf("decoding STATE row: %v", err)}
				if pk != nil {
					u.PK = pk.Value
				}
				unreadable = append(unreadable, u)
				continue
			}
			states = append(states, st)
		}
		if len(out.LastEvaluatedKey) == 0 {
			return states, unreadable, nil
		}
		in.ExclusiveStartKey = out.LastEvaluatedKey
	}
}

func (r *StatusReader) blockedService(ctx context.Context, st model.State) (BlockedService, error) {
	account, region, service, stage := statusSplitPK(st.PK)
	svc := BlockedService{Service: service, Stage: stage, Account: account, Region: region, OperationID: st.ActiveOperationID}
	if st.ActiveOperationID != "" {
		op, err := r.store.GetOp(ctx, st.PK, st.ActiveOperationID)
		switch {
		case err == nil:
			svc.Reason = op.BlockReason
			svc.Step = op.BlockedStep
			svc.TraceID = statusTraceID(op.TraceParent)
		case !errors.Is(err, store.ErrNotFound):
			return BlockedService{}, fmt.Errorf("reading operation %s of %s: %w", st.ActiveOperationID, st.PK, err)
		case statusInterruptedOnboarding(st) && statusLeaseLive(st, r.now().UnixMilli()):
			svc.OnboardingInProgress = true
			svc.Message = "onboarding in progress: the first deploy of this service reserved it and holds a valid lease; no operation row yet"
			return svc, nil
		case statusInterruptedOnboarding(st):
			svc.InterruptedOnboarding = true
			svc.Message = "interrupted onboarding: the first deploy of this service reserved it, has no operation row and its lease expired or has no owner"
			svc.SuggestedCommand = statusResumeCommand(service, stage)
			return svc, nil
		}
	}
	svc.Message = statusReasonText(svc.Reason)
	svc.SuggestedCommand = statusSuggestedCommand(svc.Reason, service, stage)
	return svc, nil
}

// statusSplitPK splits SERVICE#<acct>#<region>#<service>#<stage>. A key that
// does not have that shape yields the whole key as the service, so a blocked
// service is never dropped from the list.
func statusSplitPK(pk string) (account, region, service, stage string) {
	parts := strings.Split(pk, "#")
	if len(parts) != 5 || parts[0] != "SERVICE" {
		return "", "", pk, ""
	}
	return parts[1], parts[2], parts[3], parts[4]
}

// WriteJSON writes the report as indented JSON.
func (b BlockedReport) WriteJSON(w io.Writer) error {
	return statusWriteJSON(w, b)
}

// WriteText writes the report for people, one block per service.
func (b BlockedReport) WriteText(w io.Writer) error {
	var sb statusBuf
	if b.Count == 0 {
		sb.s("No blocked services.\n")
	} else {
		sb.f("%d blocked service(s):\n", b.Count)
	}
	for _, s := range b.Blocked {
		sb.f("\n%s (stage %s, account %s, %s)\n", s.Service, s.Stage, s.Account, s.Region)
		sb.f("  reason:  %s\n", s.Message)
		if s.Step != 0 {
			sb.f("  step:    %d\n", s.Step)
		}
		sb.f("  next:    %s\n", s.SuggestedCommand)
	}
	if len(b.Unreadable) > 0 {
		sb.f("\nWARNING: %d blocked row(s) could not be read and are not listed above:\n", len(b.Unreadable))
		for _, u := range b.Unreadable {
			sb.f("  %s: %s\n", statusOr(u.PK, "(no key)"), u.Error)
		}
	}
	return statusWrite(w, sb.String())
}
