package ratelimit

import (
	"fmt"
	"strconv"
	"strings"
)

// ParallelDeploysEnv is the environment variable that carries ParallelDeploys
// (flag --parallel-deploys, service.pkl rollout.parallelDeploys). Precedence is
// the caller's, as for every other setting: flag, then environment, then pkl.
const ParallelDeploysEnv = "DRAFT_DEPLOY_PARALLEL_DEPLOYS"

// ParseParallelDeploys parses a --parallel-deploys / environment value. Empty
// means 1 (the CI did not say). Anything but a positive integer is an error.
func ParseParallelDeploys(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%w: parallel deploys %q is not a positive integer", ErrInvalidConfig, s)
	}
	return n, nil
}

// ParallelDeploysFromEnv reads ParallelDeploysEnv through getenv (os.Getenv).
func ParallelDeploysFromEnv(getenv func(string) string) (int, error) {
	return ParseParallelDeploys(getenv(ParallelDeploysEnv))
}

// ForParallelDeploys is DefaultConfig for a release of n parallel deploys.
func ForParallelDeploys(n int) Config {
	c := DefaultConfig()
	c.ParallelDeploys = n
	return c
}
