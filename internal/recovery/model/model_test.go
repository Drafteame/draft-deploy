package model

import (
	"reflect"
	"testing"
)

func TestKeys(t *testing.T) {
	t.Parallel()
	if got, want := PartitionKey("123", "us-east-1", "platform-test", "dev"), "SERVICE#123#us-east-1#platform-test#dev"; got != want {
		t.Fatalf("PK = %q, want %q", got, want)
	}
	if got, want := StepSK("op-X", 2), "OP#op-X#STEP#000000000002"; got != want {
		t.Fatalf("step SK = %q, want %q", got, want)
	}
	if got, want := FunctionSK("op-X", "tracehttp"), "OP#op-X#FUNCTION#tracehttp"; got != want {
		t.Fatalf("function SK = %q, want %q", got, want)
	}
	if StepSK("op-X", 9) >= StepSK("op-X", 10) {
		t.Fatal("step SKs must sort in numeric order")
	}
}

func TestStepStateMachine(t *testing.T) {
	t.Parallel()
	ok := map[[2]StepStatus]bool{
		{StepIntent, StepUnknown}:    true,
		{StepIntent, StepConfirmed}:  true,
		{StepIntent, StepFailed}:     true,
		{StepUnknown, StepConfirmed}: true,
		{StepUnknown, StepFailed}:    true,
	}
	all := []StepStatus{StepIntent, StepUnknown, StepConfirmed, StepFailed}
	for _, from := range all {
		for _, to := range all {
			if got := from.CanTransitionTo(to); got != ok[[2]StepStatus{from, to}] {
				t.Errorf("%s -> %s = %t, want %t", from, to, got, !got)
			}
		}
	}
}

func TestOpStatusFinal(t *testing.T) {
	t.Parallel()
	for _, s := range []OpStatus{OpSucceeded, OpRolledBack, OpCancelled, OpAdopted} {
		if !s.IsFinal() {
			t.Errorf("%s must be final", s)
		}
	}
	for _, s := range []OpStatus{OpPending, OpRunning, OpBlocked, OpRollingBack} {
		if s.IsFinal() {
			t.Errorf("%s must not be final", s)
		}
	}
}

func TestLeaseExpiresAtIsEpochMillis(t *testing.T) {
	t.Parallel()
	f, ok := reflect.TypeFor[State]().FieldByName("LeaseExpiresAt")
	if !ok || f.Type.Kind() != reflect.Int64 {
		t.Fatalf("LeaseExpiresAt must be int64 epoch milliseconds, got %v", f.Type)
	}
	if tag := f.Tag.Get("dynamodbav"); tag != "leaseExpiresAt,omitempty" {
		t.Fatalf("tag = %q", tag)
	}
}
