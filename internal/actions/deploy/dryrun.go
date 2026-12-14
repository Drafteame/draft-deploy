package deploy

import (
	"strconv"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/pkg/eventrule"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	coreplan "github.com/Drafteame/draft-deploy/internal/plan"
)

// printDryRun shows the resolved configuration of each function without
// touching AWS. SSM references are left unresolved.
func printDryRun(svcCfg *config.ServiceConfig, funcs []string, function string) error {
	if svcCfg.Secrets != nil {
		mode := "synced"
		if function != "" {
			mode = "checked only, --function does not sync secrets"
		}
		log.Infof("secrets:       %s -> %s (%s)", svcCfg.SecretsFile(), svcCfg.SecretsName(), mode)
	}

	for _, key := range funcs {
		fn, err := svcCfg.ResolveFunction(key)
		if err != nil {
			return err
		}

		log.Infof("─── %s ───", fn.AWSName)
		log.Infof("  timeout:     %ds", fn.Timeout)
		log.Infof("  memory:      %dMB", fn.MemorySize)
		log.Infof("  role:        %s", fn.Role)
		log.Infof("  arch:        %s", fn.Architecture)
		log.Infof("  env vars:    %d", len(fn.Environment))
		if fn.LogRetentionDays > 0 {
			log.Infof("  log retention: %dd", fn.LogRetentionDays)
		}

		log.Infof("  reserved:    %s", reservedText(fn.Concurrency))

		if fn.ProvisionedConcurrency != nil {
			log.Infof("  provisioned: %d", *fn.ProvisionedConcurrency)
		}

		if fn.VPC != nil {
			log.Infof("  vpc:         %d SGs, %d subnets", len(fn.VPC.SecurityGroupIDs), len(fn.VPC.SubnetIDs))
		}

		if len(fn.Layers) > 0 {
			log.Infof("  layers:      %d", len(fn.Layers))
		}

		for _, e := range formatEvents(fn.Events) {
			log.Infof("  event:       %s", e)
		}

		// The rule, its target and its permission as the deploy will treat them.
		// Whether they exist already (and so are kept) is what `plan` reads: it
		// prints each as CREATE, DELETE or UNCHANGED.
		for _, rule := range coreplan.DesiredEventRules(fn) {
			log.Infof("  rule:        %s", rule.Name)
			log.Infof("  target:      the existing target of %s:%s (its id is kept), else %s", fn.AWSName, fn.Alias, eventrule.TargetID(rule.Name))
			log.Infof("  permission:  kept when a statement already lets the rule invoke %s:%s, else %s%s", fn.AWSName, fn.Alias, eventrule.StatementPrefix, rule.Name)
		}
	}

	log.Success("Dry run complete.")

	return nil
}

// reservedText says what the deploy does with the reserved concurrency: a function without one has any reservation it
// holds in AWS removed, so the dry run says so instead of staying silent (DEV-953).
func reservedText(c *int) string {
	if c == nil {
		return "none (existing reservation removed)"
	}
	return strconv.Itoa(*c)
}
