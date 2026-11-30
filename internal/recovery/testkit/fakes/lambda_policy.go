package fakes

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// policyRevisionMsg is the 412 message AWS returned to an AddPermission with a
// RevisionId that is not the policy's (T0 run 19bf12f0).
const policyRevisionMsg = "The Revision Id provided does not match the latest Revision Id. Call the GetPolicy API to retrieve the latest Revision Id"

// statement is one statement of a resource policy.
type statement struct {
	sid  string
	body map[string]any
}

// policy is the resource policy of one qualifier of a function. It has its own
// RevisionId, the one GetPolicy returns and AddPermission and RemovePermission
// check: it is NOT the RevisionId of the function (T0 run 19bf12f0: an
// AddPermission carrying the function's RevisionId was answered 412). A function
// with no statement has no policy, hence no policy revision.
type policy struct {
	revision   string
	statements []statement
}

// policyKey maps a qualifier to the key of its policy: $LATEST and no qualifier
// share one.
func policyKey(q *string) string {
	if qq := aws.ToString(q); qq != latestQualifier {
		return qq
	}
	return ""
}

// currentRevision is the RevisionId a guarded call must carry for the policy of
// the qualifier key. For an alias it is the RevisionId of the ALIAS (T0 run
// d15f566a: GetPolicy(fn, alias).RevisionId equals GetAlias's, and AddPermission
// accepted it), so there is a single source of truth; for $LATEST and a version
// it is the policy's own.
func (f *function) currentRevision(key string, p *policy) string {
	if a, ok := f.aliases[key]; ok && key != "" {
		return a.revisionID
	}
	if p != nil {
		return p.revision
	}
	return ""
}

// moveRevision changes the policy revision after a statement was added or
// removed: the alias RevisionId when the qualifier is an alias (also when the last
// statement went away), the policy's own otherwise.
func (f *function) moveRevision(l *Lambda, key string, p *policy) {
	if a, ok := f.aliases[key]; ok && key != "" {
		a.revisionID = l.nextRev()
		return
	}
	p.revision = l.nextRev()
}

// moveRevisionOnRemove is moveRevision for RemovePermission: a policy that lost its
// last statement no longer exists, so only an alias has a revision left to move.
func (f *function) moveRevisionOnRemove(l *Lambda, key string, p *policy) {
	if len(p.statements) == 0 {
		if a, ok := f.aliases[key]; ok && key != "" {
			a.revisionID = l.nextRev()
		}
		return
	}
	f.moveRevision(l, key, p)
}

func (f *function) checkPolicyRevision(key string, p *policy, want *string) error {
	if want == nil {
		return nil
	}
	if *want != f.currentRevision(key, p) {
		return &types.PreconditionFailedException{Message: aws.String(policyRevisionMsg)}
	}
	return nil
}

func policyNotFound() error {
	return notFound("The resource you requested does not exist.")
}

// checkQualifier fails with a 404 when the qualifier names no version or alias.
func (f *function) checkQualifier(q *string) error {
	if qq := aws.ToString(q); qq != "" && qq != latestQualifier {
		if _, err := f.resolve(qq); err != nil {
			return err
		}
	}
	return nil
}

func (f *function) policyDoc(p *policy) string {
	stmts := make([]map[string]any, 0, len(p.statements))
	for _, s := range p.statements {
		stmts = append(stmts, s.body)
	}
	b, _ := json.Marshal(map[string]any{"Version": "2012-10-17", "Id": "default", "Statement": stmts})
	return string(b)
}

// AddPermission implements awsapi.LambdaPermissions. The policy of a qualifier
// has its own RevisionId: a RevisionId that is not the current policy revision
// (including any RevisionId on a function with no policy yet) fails with 412
// PreconditionFailedException, and the function's RevisionId is not moved. The
// duplicate statement id is evaluated BEFORE the revision precondition (T0 run
// d15f566a, permissions_duplicate_vs_stale: a duplicate Sid with a stale RevisionId
// got 409 ResourceConflictException, not 412). For a qualifier that is an alias the
// valid RevisionId is the alias's, and a successful call moves it.
func (l *Lambda) AddPermission(_ context.Context, in *lambda.AddPermissionInput, _ ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	return mutate(l, "AddPermission", func() (*lambda.AddPermissionOutput, error) {
		if aws.ToString(in.StatementId) == "" || aws.ToString(in.Action) == "" || aws.ToString(in.Principal) == "" {
			return nil, validationError("1 validation error detected: StatementId, Action and Principal are required") // from documentation, unconfirmed by the log
		}
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		if err := f.checkQualifier(in.Qualifier); err != nil {
			return nil, err
		}
		key := policyKey(in.Qualifier)
		p := f.policies[key]
		sid := aws.ToString(in.StatementId)
		if p != nil {
			for _, s := range p.statements {
				if s.sid == sid {
					return nil, &types.ResourceConflictException{Message: aws.String("The statement id (" + sid + ") provided already exists. Please provide a new statement id, or remove the existing statement.")}
				}
			}
		}
		if err := f.checkPolicyRevision(key, p, in.RevisionId); err != nil {
			return nil, err
		}
		if p == nil {
			p = &policy{}
			f.policies[key] = p
		}
		resource := aws.ToString(f.latest.FunctionArn)
		if key != "" {
			resource += ":" + key
		}
		principal := any(map[string]string{"AWS": aws.ToString(in.Principal)})
		switch pr := aws.ToString(in.Principal); {
		case pr == "*":
			principal = "*"
		case strings.HasSuffix(pr, ".amazonaws.com"):
			principal = map[string]string{"Service": pr}
		}
		body := map[string]any{"Sid": sid, "Effect": "Allow", "Principal": principal, "Action": aws.ToString(in.Action), "Resource": resource}
		cond := map[string]map[string]string{}
		if in.SourceArn != nil {
			cond["ArnLike"] = map[string]string{"AWS:SourceArn": *in.SourceArn}
		}
		if in.SourceAccount != nil {
			cond["StringEquals"] = map[string]string{"AWS:SourceAccount": *in.SourceAccount}
		}
		if len(cond) > 0 {
			body["Condition"] = cond
		}
		p.statements = append(p.statements, statement{sid: sid, body: body})
		f.moveRevision(l, key, p)
		b, _ := json.Marshal(body)
		return &lambda.AddPermissionOutput{Statement: aws.String(string(b))}, nil
	})
}

// RemovePermission implements awsapi.LambdaPermissions. Removing the last
// statement deletes the policy.
func (l *Lambda) RemovePermission(_ context.Context, in *lambda.RemovePermissionInput, _ ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error) {
	return mutate(l, "RemovePermission", func() (*lambda.RemovePermissionOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		if err := f.checkQualifier(in.Qualifier); err != nil {
			return nil, err
		}
		key := policyKey(in.Qualifier)
		p := f.policies[key]
		if p == nil {
			return nil, policyNotFound()
		}
		// A statement that is not there is a 404 whatever the RevisionId is (T0 run
		// d15f566a, remove_with_getFunctionQualifier: the statement had never been
		// added and AWS answered 404, not 412); the precondition comes after.
		sid := aws.ToString(in.StatementId)
		for i, s := range p.statements {
			if s.sid != sid {
				continue
			}
			if err := f.checkPolicyRevision(key, p, in.RevisionId); err != nil {
				return nil, err
			}
			p.statements = append(p.statements[:i], p.statements[i+1:]...)
			if len(p.statements) == 0 {
				delete(f.policies, key)
			}
			f.moveRevisionOnRemove(l, key, p)
			return &lambda.RemovePermissionOutput{}, nil
		}
		return nil, notFound("No policy is associated with the given resource.")
	})
}

// GetPolicy implements the policy read: the policy JSON and the RevisionId of the
// policy (not of the function). A function or qualifier with no statement has no
// policy: 404 ResourceNotFoundException.
func (l *Lambda) GetPolicy(_ context.Context, in *lambda.GetPolicyInput, _ ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error) {
	return read(l, "GetPolicy", func() (*lambda.GetPolicyOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		if err := f.checkQualifier(in.Qualifier); err != nil {
			return nil, err
		}
		p := f.policies[policyKey(in.Qualifier)]
		if p == nil {
			return nil, policyNotFound()
		}
		return &lambda.GetPolicyOutput{Policy: aws.String(f.policyDoc(p)), RevisionId: aws.String(f.currentRevision(policyKey(in.Qualifier), p))}, nil
	})
}
