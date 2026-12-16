package resources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	iamtypes "github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/smithy-go"

	awsutil "github.com/Drafteame/draft-deploy/internal/pkg/aws"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
)

// AWSIAM is the production adapter for the small IAM contract used by the
// resource reconciler. Policies are inline so draft-deploy only touches the
// policy names declared by the service.
type AWSIAM struct {
	client *iam.Client
	// readOpts are the options of every READ: with the retryer off for the writes they put back the
	// retrying one, because a read repeats safely.
	readOpts []func(*iam.Options)
}

func NewAWSIAM(cfg awssdk.Config) *AWSIAM { return &AWSIAM{client: awsclient.IAM(cfg)} }

// NewAWSIAMSingleAttempt is NewAWSIAM with the SDK retryer off: the IAM client of the ENSURE_IAM step,
// whose retries belong to the engine.
func NewAWSIAMSingleAttempt(cfg awssdk.Config) *AWSIAM {
	return &AWSIAM{client: awsclient.IAMSingleAttempt(cfg), readOpts: []func(*iam.Options){func(o *iam.Options) { o.Retryer = awsclient.ReadRetryer() }}}
}

func (c *AWSIAM) GetRole(ctx context.Context, name string) (Role, error) {
	out, err := c.client.GetRole(ctx, &iam.GetRoleInput{RoleName: awssdk.String(name)}, c.readOpts...)
	if err != nil {
		if isIAMNotFound(err) {
			return Role{}, ErrNotFound
		}
		return Role{}, err
	}
	role := Role{Name: awssdk.ToString(out.Role.RoleName), ARN: awssdk.ToString(out.Role.Arn), ManagedBy: tag(out.Role.Tags, "managedBy"), Policies: map[string]map[string]any{}}
	var trust map[string]any
	document, _ := url.QueryUnescape(awssdk.ToString(out.Role.AssumeRolePolicyDocument))
	if err := json.Unmarshal([]byte(document), &trust); err == nil {
		role.Trust = services(trust)
	}
	list, err := c.client.ListRolePolicies(ctx, &iam.ListRolePoliciesInput{RoleName: awssdk.String(name)}, c.readOpts...)
	if err != nil {
		return Role{}, err
	}
	for _, policy := range list.PolicyNames {
		p, err := c.client.GetRolePolicy(ctx, &iam.GetRolePolicyInput{RoleName: awssdk.String(name), PolicyName: awssdk.String(policy)}, c.readOpts...)
		if err != nil {
			return Role{}, err
		}
		doc, err := url.QueryUnescape(awssdk.ToString(p.PolicyDocument))
		if err != nil {
			return Role{}, fmt.Errorf("decoding inline policy %q: %w", policy, err)
		}
		var value map[string]any
		if err := json.Unmarshal([]byte(doc), &value); err != nil {
			return Role{}, err
		}
		role.Policies[policy] = value
	}
	paginator := iam.NewListAttachedRolePoliciesPaginator(c.client, &iam.ListAttachedRolePoliciesInput{RoleName: awssdk.String(name)})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx, func(o *iam.Options) {
			for _, apply := range c.readOpts {
				apply(o)
			}
		})
		if err != nil {
			return Role{}, err
		}
		for _, attached := range page.AttachedPolicies {
			role.ManagedPolicies = append(role.ManagedPolicies, awssdk.ToString(attached.PolicyArn))
		}
	}
	return role, nil
}

func (c *AWSIAM) CreateRole(ctx context.Context, name string, trust []string, managedBy string, tags map[string]string) (Role, error) {
	doc, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Principal": map[string]any{"Service": trust}, "Action": "sts:AssumeRole"}}})
	if err != nil {
		return Role{}, err
	}
	roleTags := make([]iamtypes.Tag, 0, len(tags)+1)
	for key, value := range tags {
		roleTags = append(roleTags, iamtypes.Tag{Key: awssdk.String(key), Value: awssdk.String(value)})
	}
	roleTags = append(roleTags, iamtypes.Tag{Key: awssdk.String("managedBy"), Value: awssdk.String(managedBy)})
	out, err := c.client.CreateRole(ctx, &iam.CreateRoleInput{RoleName: awssdk.String(name), AssumeRolePolicyDocument: awssdk.String(string(doc)), Tags: roleTags})
	if err != nil {
		return Role{}, err
	}
	return Role{Name: name, ARN: awssdk.ToString(out.Role.Arn), ManagedBy: managedBy, Trust: trust, Policies: map[string]map[string]any{}}, nil
}

func (c *AWSIAM) UpdateTrust(ctx context.Context, name string, trust []string) error {
	doc, err := json.Marshal(map[string]any{"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Principal": map[string]any{"Service": trust}, "Action": "sts:AssumeRole"}}})
	if err != nil {
		return err
	}
	_, err = c.client.UpdateAssumeRolePolicy(ctx, &iam.UpdateAssumeRolePolicyInput{RoleName: awssdk.String(name), PolicyDocument: awssdk.String(string(doc))})
	return err
}

func (c *AWSIAM) PutPolicy(ctx context.Context, role, name string, document map[string]any) error {
	doc, err := json.Marshal(document)
	if err != nil {
		return err
	}
	_, err = c.client.PutRolePolicy(ctx, &iam.PutRolePolicyInput{RoleName: awssdk.String(role), PolicyName: awssdk.String(name), PolicyDocument: awssdk.String(string(doc))})
	return err
}

func (c *AWSIAM) AttachManagedPolicy(ctx context.Context, role, policyARN string) error {
	_, err := c.client.AttachRolePolicy(ctx, &iam.AttachRolePolicyInput{RoleName: awssdk.String(role), PolicyArn: awssdk.String(policyARN)})
	return err
}

func (c *AWSIAM) DetachManagedPolicy(ctx context.Context, role, policyARN string) error {
	_, err := c.client.DetachRolePolicy(ctx, &iam.DetachRolePolicyInput{RoleName: awssdk.String(role), PolicyArn: awssdk.String(policyARN)})
	return err
}

func (c *AWSIAM) WaitRole(ctx context.Context, name string) error {
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for {
		_, err := c.GetRole(ctx, name)
		if err == nil {
			return nil
		}
		if err != ErrNotFound {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("role did not propagate")
		case <-time.After(time.Second):
		}
	}
}

func isIAMNotFound(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == string(awsutil.ErrNoSuchEntity)
}
func tag(tags []iamtypes.Tag, key string) string {
	for _, item := range tags {
		if awssdk.ToString(item.Key) == key {
			return awssdk.ToString(item.Value)
		}
	}
	return ""
}
func services(policy map[string]any) []string {
	var out []string
	statements, _ := policy["Statement"].([]any)
	for _, raw := range statements {
		statement, _ := raw.(map[string]any)
		principal, _ := statement["Principal"].(map[string]any)
		service := principal["Service"]
		switch value := service.(type) {
		case string:
			out = append(out, value)
		case []any:
			for _, item := range value {
				if value, ok := item.(string); ok {
					out = append(out, value)
				}
			}
		}
	}
	return out
}
