package triggers

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
)

type revisionPermissions struct {
	r   *lambdasteps.Revisions
	api awsapi.LambdaPermissions
}

// NewRevisionPermissions is the Permissions of the steps: every AddPermission and
// RemovePermission carries the RevisionId of the function (X7), behind the lease
// guard and with a single SDK attempt. The revision is READ again before each
// call (Revisions.Observe), never reused: a repeated AddPermission after a lost
// response would otherwise get a 412 because our own first call moved the
// revision. A 412 is returned as it is, the engine does not retry it with the
// same RevisionId, and VerifySync reads the policy before the step is closed.
// api is the client that sends the call (*lambda.Client).
func NewRevisionPermissions(r *lambdasteps.Revisions, api awsapi.LambdaPermissions) Permissions {
	return revisionPermissions{r: r, api: api}
}

func (p revisionPermissions) AddPermission(ctx context.Context, in *lambda.AddPermissionInput) error {
	fn := aws.ToString(in.FunctionName)
	if _, err := p.r.Observe(ctx, fn); err != nil {
		return err
	}
	return p.r.AddPermission(ctx, p.api, lambdasteps.PermissionGrant{
		Function: fn, StatementID: aws.ToString(in.StatementId), Action: aws.ToString(in.Action), Principal: aws.ToString(in.Principal),
		SourceARN: aws.ToString(in.SourceArn), SourceAccount: aws.ToString(in.SourceAccount), Qualifier: aws.ToString(in.Qualifier),
	})
}

func (p revisionPermissions) RemovePermission(ctx context.Context, in *lambda.RemovePermissionInput) error {
	fn := aws.ToString(in.FunctionName)
	if _, err := p.r.Observe(ctx, fn); err != nil {
		return err
	}
	return p.r.RemovePermission(ctx, p.api, lambdasteps.PermissionRevoke{
		Function: fn, StatementID: aws.ToString(in.StatementId), Qualifier: aws.ToString(in.Qualifier),
	})
}
