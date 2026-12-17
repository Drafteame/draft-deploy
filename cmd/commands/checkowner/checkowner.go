// Package checkowner exposes the `check-owner` command: before a deploy, it checks
// that the tool the stage's deploy.type resolves to is the one that owns the service.
package checkowner

import (
	"errors"
	"os"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
)

// newEnv builds the environment of the command. Tests replace it with fakes so
// no AWS client is ever created.
var newEnv = func(cmd *cobra.Command, profile string) (recoverpkg.CommandEnv, error) {
	cfg, err := recovery.Resolve(recovery.Flags, os.Getenv)
	if err != nil {
		return recoverpkg.CommandEnv{}, err
	}
	aws := &recoverpkg.StatusAWS{Profile: profile}
	env := recoverpkg.CommandEnv{Config: cfg, Factory: aws, Identity: aws.Identity, Out: cmd.OutOrStdout()}
	if cfg.Enabled() {
		if env.CFN, err = aws.NewCloudFormation(cmd.Context()); err != nil {
			return recoverpkg.CommandEnv{}, err
		}
	}
	return env, nil
}

func newCmd() *cobra.Command {
	var (
		opts    recoverpkg.CheckOwnerOptions
		profile string
	)
	cmd := &cobra.Command{
		Use:   "check-owner",
		Short: "Fail unless the tool about to deploy a service is the one that owns it",
		Long: `Read the ledger of the service (one GetItem) and, only when it has none, its
CloudFormation stack (one DescribeStacks). Nothing is written. It fails closed: a row
or a stack that cannot be read is a failure. The message says what to do.

  draft-deploy check-owner --service-name igaming --stage dev --tool serverless

  --tool serverless   fails while the ledger is active (draft-deploy still owns the service);
                      passes with no row or once the service exited.
  --tool draft-deploy fails when the service exited (unless --reonboard) and when it has no
                      ledger but a Serverless stack exists; passes with an active ledger and
                      for a new service (no ledger, no stack).

Exit codes: 0 the tool owns the service; 3 refused (the other tool owns it); 1 the ledger or the
stack could not be read, or a usage error.

Needs --state-table and --package-bucket (or their environment variables).`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := newEnv(cmd, profile)
			if err != nil {
				return err
			}
			err = recoverpkg.RunCheckOwner(cmd.Context(), env, opts)
			var refused *recoverpkg.RefusedError
			if errors.As(err, &refused) {
				// A refusal exits with its own code, so CI can tell it from a read error (exit 1).
				log.Exitf(recoverpkg.ExitOwnerRefused, "%v", err)
			}
			return err
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.Service, "service-name", "", "Service name")
	f.StringVar(&opts.Stage, "stage", "dev", "Deployment stage")
	f.StringVar(&opts.Tool, "tool", "", "Tool the deploy will use: draft-deploy or serverless")
	f.BoolVar(&opts.Reonboard, "reonboard", false, "The deploy is a `deploy --reonboard`, the only one an exited service accepts")
	f.StringVar(&opts.StackName, "stack-name", "", "Serverless stack of the service (default <service>-<stage>)")
	f.StringVar(&opts.Account, "account", "", "AWS account id (default: the one of the credentials)")
	f.StringVar(&opts.Region, "region", "", "AWS region (default: the one of the credentials)")
	f.StringVar(&profile, "profile", "", "AWS profile (defaults to AWS_PROFILE / default credentials chain)")
	_ = cmd.MarkFlagRequired("service-name")
	_ = cmd.MarkFlagRequired("tool")
	return cmd
}

var checkOwnerCmd = newCmd()

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return checkOwnerCmd
}
