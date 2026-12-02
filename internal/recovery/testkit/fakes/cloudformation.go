package fakes

import (
	"context"
	"sort"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
)

// CloudFormation is a fake of awsapi.CloudFormation that only knows whether a
// stack exists.
type CloudFormation struct {
	mu     sync.Mutex
	stacks map[string]types.StackStatus
}

// NewCloudFormation returns a fake with no stacks.
func NewCloudFormation() *CloudFormation {
	return &CloudFormation{stacks: map[string]types.StackStatus{}}
}

// AddStack makes a stack exist with the given status.
func (c *CloudFormation) AddStack(name string, status types.StackStatus) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stacks[name] = status
}

// RemoveStack makes a stack not exist.
func (c *CloudFormation) RemoveStack(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.stacks, name)
}

// DescribeStacks implements awsapi.CloudFormation. A missing stack named in the
// input fails with the ValidationError code, as AWS does.
func (c *CloudFormation) DescribeStacks(_ context.Context, in *cloudformation.DescribeStacksInput, _ ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if in.StackName != nil {
		st, ok := c.stacks[*in.StackName]
		if !ok {
			return nil, apiError("ValidationError", "Stack with id "+*in.StackName+" does not exist")
		}
		return &cloudformation.DescribeStacksOutput{Stacks: []types.Stack{stack(*in.StackName, st)}}, nil
	}
	names := make([]string, 0, len(c.stacks))
	for n := range c.stacks {
		names = append(names, n)
	}
	sort.Strings(names)
	out := &cloudformation.DescribeStacksOutput{}
	for _, n := range names {
		out.Stacks = append(out.Stacks, stack(n, c.stacks[n]))
	}
	return out, nil
}

func stack(name string, st types.StackStatus) types.Stack {
	return types.Stack{StackName: aws.String(name), StackStatus: st, StackId: aws.String("arn:aws:cloudformation:us-east-2:111111111111:stack/" + name + "/fake-id")}
}
