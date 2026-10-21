package deploy

import (
	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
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

		if fn.Concurrency != nil {
			log.Infof("  reserved:    %d", *fn.Concurrency)
		}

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
	}

	log.Success("Dry run complete.")

	return nil
}
