package deployflow

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestRunReportsOrderedPartialFailure(t *testing.T) {
	var got []string
	r, err := Run(context.Background(), map[string]Step{
		"queues":   func(context.Context) error { got = append(got, "queues"); return nil },
		"role":     func(context.Context) error { got = append(got, "role"); return nil },
		"lambdas":  func(context.Context) error { got = append(got, "lambdas"); return errors.New("boom") },
		"http-api": func(context.Context) error { got = append(got, "http-api"); return nil },
	})
	if err == nil || !r.Partial || !reflect.DeepEqual(got, []string{"queues", "role", "lambdas"}) {
		t.Fatalf("result=%+v got=%v err=%v", r, got, err)
	}
}
