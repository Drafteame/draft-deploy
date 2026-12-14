package deploy

import (
	"fmt"
	"maps"
	"slices"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
)

// ServiceHealth is the healthcheck of every function of the service, keyed by the AWS name of
// the function, computed by functionHealth: exactly the calculation the recoverable deploy uses
// (from the handler's imports and events). It is exported for the `rollback` command, which
// must judge a restored function with the very same check the deploy would have used.
//
// The rollout policy of the deploy ("a gradual rollout needs a healthcheck") does not apply to a
// rollback, so the direct strategy is used: it never refuses a function for lacking one. A
// function whose source cannot be found or resolved is left out of the map and named in the
// returned problems; the caller treats it as "no healthcheck configured".
func ServiceHealth(serviceDir string, svcCfg *config.ServiceConfig) (health map[string]alias.Health, problems []string) {
	health = map[string]alias.Health{}
	for _, key := range slices.Sorted(maps.Keys(svcCfg.Functions)) {
		resolved, err := svcCfg.ResolveFunction(key)
		if err != nil {
			problems = append(problems, fmt.Sprintf("[%s] %v", key, err))
			continue
		}
		h, err := functionHealth(serviceDir, key, resolved, deployer.RolloutStrategyDirect)
		if err != nil {
			problems = append(problems, fmt.Sprintf("[%s] %v", key, err))
			continue
		}
		health[resolved.AWSName] = h
	}
	return health, problems
}
