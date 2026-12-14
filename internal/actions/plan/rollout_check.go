package plan

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

// RolloutStages are the stages --check-rollout resolves the rollout block for.
var RolloutStages = []string{"dev", "prod"}

// Placeholders of the account and the region when the environment has none: the rollout block does not depend on them, and
// --check-rollout must run without AWS credentials.
const (
	placeholderAccount = "000000000000"
	placeholderRegion  = "us-east-1"
)

// CheckRollout evaluates service.pkl for every stage of RolloutStages, without AWS, and resolves its rollout block as a deploy
// to that stage would (without flags). It writes every problem as one line, `<file>:<stage>: <message>`, and fails (exit 1)
// when there is any.
func CheckRollout(ctx context.Context, opts Options, out io.Writer) error {
	dir, err := deployaction.ResolveService(opts.ServiceDir, opts.ServiceName)
	if err != nil {
		return ExitError{1, err}
	}
	file := filepath.Join(dir, "service.pkl")
	if wd, werr := os.Getwd(); werr == nil {
		if rel, rerr := filepath.Rel(wd, file); rerr == nil && !strings.HasPrefix(rel, "..") {
			file = rel
		}
	}
	account, region := envOr("AWS_ACCOUNT", placeholderAccount), envOr("AWS_REGION", envOr("AWS_DEFAULT_REGION", placeholderRegion))
	load := func(stage string) (*config.RolloutSettings, error) {
		svc, err := deployaction.LoadServiceConfig(ctx, dir, stage, account, region)
		if err != nil {
			return nil, err
		}
		return svc.Rollout, nil
	}
	if n := checkRollout(file, RolloutStages, load, out); n > 0 {
		return ExitError{1, fmt.Errorf("the rollout block of %s has %d problem(s)", file, n)}
	}
	return nil
}

// checkRollout writes the problems of every stage and returns how many there are.
func checkRollout(file string, stages []string, load func(stage string) (*config.RolloutSettings, error), out io.Writer) int {
	n := 0
	for _, stage := range stages {
		rollout, err := load(stage)
		if err == nil {
			_, err = strategy.Resolve(stage, rollout, strategy.Flags{})
		}
		for _, p := range strategy.Problems(err) {
			// One line per problem, so a hook or an agent can parse it.
			_, _ = fmt.Fprintf(out, "%s:%s: %s\n", file, stage, strings.Join(strings.Fields(p.Message), " "))
			n++
		}
	}
	return n
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
