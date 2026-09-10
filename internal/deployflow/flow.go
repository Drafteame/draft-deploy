package deployflow

import (
	"context"
	"fmt"
)

type Step func(context.Context) error
type Result struct {
	Completed []string
	Partial   bool
}

// Run keeps dependency order and reports completed work; it never rolls back
// data-bearing infrastructure.
func Run(ctx context.Context, steps map[string]Step) (Result, error) {
	result := Result{}
	for _, name := range []string{"queues", "role", "lambdas", "events", "http-api"} {
		step, ok := steps[name]
		if !ok {
			continue
		}
		if err := step(ctx); err != nil {
			result.Partial = len(result.Completed) > 0
			return result, fmt.Errorf("step %s: %w", name, err)
		}
		result.Completed = append(result.Completed, name)
	}
	return result, nil
}
