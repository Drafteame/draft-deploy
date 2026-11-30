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

func (f *function) checkPolicyRevision(p *policy, want *string) error {
	if want == nil {
		return nil
	}
	have := ""
	if p != nil {
		have = p.revision
	}
	if *want != have {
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
// order of the checks (revision before duplicate statement id) is not confirmed
// by the log.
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
		if err := f.checkPolicyRevision(p, in.RevisionId); err != nil {
			return nil, err
		}
		sid := aws.ToString(in.StatementId)
		if p != nil {
			for _, s := range p.statements {
				if s.sid == sid {
					return nil, &types.ResourceConflictException{Message: aws.String("The statement id (" + sid + ") provided already exists. Please provide a new statement id, or remove the existing statement.")}
				}
			}
		} else {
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
		p.revision = l.nextRev()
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
		if err := f.checkPolicyRevision(p, in.RevisionId); err != nil {
			return nil, err
		}
		sid := aws.ToString(in.StatementId)
		for i, s := range p.statements {
			if s.sid != sid {
				continue
			}
			p.statements = append(p.statements[:i], p.statements[i+1:]...)
			if len(p.statements) == 0 {
				delete(f.policies, key)
			} else {
				p.revision = l.nextRev()
			}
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
		return &lambda.GetPolicyOutput{Policy: aws.String(f.policyDoc(p)), RevisionId: aws.String(p.revision)}, nil
	})
}
