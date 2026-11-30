package fakes

import (
	"context"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
)

// PutRetentionCall is one PutRetentionPolicy request the fake received.
type PutRetentionCall struct {
	Group string
	Days  int32
}

// Logs is a fake of awsapi.CloudWatchLogs. Like the real service, PutRetentionPolicy
// on a group that does not exist fails with ResourceNotFoundException and setting
// the value a group already has succeeds (it is idempotent).
type Logs struct {
	mu        sync.Mutex
	groups    map[string]int32 // 0 = never expire
	calls     []PutRetentionCall
	rejectAll error
}

// NewLogs returns a fake with no log groups.
func NewLogs() *Logs { return &Logs{groups: map[string]int32{}} }

// AddGroup makes a log group exist with the given retention in days (0: never expires).
func (l *Logs) AddGroup(name string, days int32) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.groups[name] = days
}

// Retention reports the retention of a group and whether it exists.
func (l *Logs) Retention(name string) (days int32, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	days, ok = l.groups[name]
	return days, ok
}

// Calls returns every PutRetentionPolicy request received, in order.
func (l *Logs) Calls() []PutRetentionCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]PutRetentionCall(nil), l.calls...)
}

// RejectAll makes every following PutRetentionPolicy fail with err (nil: stop).
func (l *Logs) RejectAll(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rejectAll = err
}

// PutRetentionPolicy implements awsapi.CloudWatchLogs.
func (l *Logs) PutRetentionPolicy(_ context.Context, in *cloudwatchlogs.PutRetentionPolicyInput, _ ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.PutRetentionPolicyOutput, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	name, days := aws.ToString(in.LogGroupName), aws.ToInt32(in.RetentionInDays)
	l.calls = append(l.calls, PutRetentionCall{Group: name, Days: days})
	if l.rejectAll != nil {
		return nil, l.rejectAll
	}
	if _, ok := l.groups[name]; !ok {
		return nil, &types.ResourceNotFoundException{Message: aws.String("The specified log group does not exist.")}
	}
	l.groups[name] = days
	return &cloudwatchlogs.PutRetentionPolicyOutput{}, nil
}
