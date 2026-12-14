package triggers

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// PermissionAPI is what NewRevisionPermissions sends (*lambda.Client satisfies it).
type PermissionAPI interface {
	awsapi.LambdaPermissions
	GetPolicy(ctx context.Context, in *lambda.GetPolicyInput, opts ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error)
}

type revisionPermissions struct {
	r     *lambdasteps.Revisions
	api   PermissionAPI
	guard func() error
}

// NewRevisionPermissions is the Permissions of the steps: every AddPermission and
// RemovePermission carries a RevisionId, behind the lease guard and with a single
// SDK attempt. A 412 is returned as it is (lambdasteps.IsStaleRevision); the engine
// does not retry it with the same RevisionId, and VerifySync reads the policy
// before the step is closed.
//
//   - With a Qualifier (the triggers always have the alias) the RevisionId is the
//     one of the policy of THAT qualified resource, read with GetPolicy(function,
//     qualifier) right before the call. If that resource has no policy yet
//     (ResourceNotFound) the call goes WITHOUT RevisionId: the first statement of a
//     qualified resource has no revision protection.
//   - Without a Qualifier it is X7's lambda.Revisions: Observe (the RevisionId of
//     $LATEST) and the guarded call.
//
// VERIFIED AGAINST REAL AWS (T0) for a Qualifier that is an alias: the
// RevisionId of GetPolicy(function, alias) equals the RevisionId of the alias;
// AddPermission with it succeeds, and with the RevisionId of $LATEST, of
// GetFunction(qualifier) or a stale one it gets a 412. STILL UNMEASURED for a
// qualifier that is a version number.
//
// Weaker than X7's own use: the revision is READ again before every call, so it
// only catches a change made between that read and the call, not one made earlier
// by a process that was frozen (in X7 the saved RevisionId is the one of our last
// mutation). The rule 5 guard and the step's Verify complete it.
//
// guard is the lease guard (required); r is only used for permissions without a
// Qualifier.
func NewRevisionPermissions(r *lambdasteps.Revisions, api PermissionAPI, guard func() error) Permissions {
	return revisionPermissions{r: r, api: api, guard: guard}
}

func single(o *lambda.Options) { o.RetryMaxAttempts = 1 }

// qualifiedRevision is the RevisionId of the policy of function:qualifier ("" when
// that resource has no policy yet).
func (p revisionPermissions) qualifiedRevision(ctx context.Context, fn, qualifier string) (string, bool, error) {
	out, err := p.api.GetPolicy(ctx, &lambda.GetPolicyInput{FunctionName: aws.String(fn), Qualifier: aws.String(qualifier)})
	if err != nil {
		if telemetry.ClassifyError(err) == telemetry.ClassNotFound {
			return "", false, nil
		}
		return "", false, safe("GetPolicy", err)
	}
	return aws.ToString(out.RevisionId), true, nil
}

func (p revisionPermissions) AddPermission(ctx context.Context, in *lambda.AddPermissionInput) error {
	fn, q := aws.ToString(in.FunctionName), aws.ToString(in.Qualifier)
	if q == "" {
		if _, err := p.r.Observe(ctx, fn); err != nil {
			return err
		}
		return p.r.AddPermission(ctx, p.api, lambdasteps.PermissionGrant{
			Function: fn, StatementID: aws.ToString(in.StatementId), Action: aws.ToString(in.Action), Principal: aws.ToString(in.Principal),
			SourceARN: aws.ToString(in.SourceArn), SourceAccount: aws.ToString(in.SourceAccount),
		})
	}
	rev, found, err := p.qualifiedRevision(ctx, fn, q)
	if err != nil {
		return err
	}
	req := *in
	req.RevisionId = nil
	if found && rev != "" {
		req.RevisionId = aws.String(rev)
	}
	if err := p.guard(); err != nil { // rule 5: nothing between the guard and the call
		return err
	}
	_, err = p.api.AddPermission(ctx, &req, single)
	return safe("AddPermission", err)
}

func (p revisionPermissions) RemovePermission(ctx context.Context, in *lambda.RemovePermissionInput) error {
	fn, q := aws.ToString(in.FunctionName), aws.ToString(in.Qualifier)
	if q == "" {
		if _, err := p.r.Observe(ctx, fn); err != nil {
			return err
		}
		return p.r.RemovePermission(ctx, p.api, lambdasteps.PermissionRevoke{Function: fn, StatementID: aws.ToString(in.StatementId)})
	}
	rev, found, err := p.qualifiedRevision(ctx, fn, q)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("%w: %s:%s has no policy", ErrStatementGone, fn, q)
	}
	req := *in
	req.RevisionId = nil
	if rev != "" {
		req.RevisionId = aws.String(rev)
	}
	if err := p.guard(); err != nil {
		return err
	}
	_, err = p.api.RemovePermission(ctx, &req, single)
	if err != nil && telemetry.ClassifyError(err) == telemetry.ClassNotFound {
		return fmt.Errorf("%w: %s", ErrStatementGone, aws.ToString(in.StatementId))
	}
	return safe("RemovePermission", err)
}
