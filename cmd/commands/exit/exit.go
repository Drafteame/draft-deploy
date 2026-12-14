// Package exit exposes the `exit` command: it marks a service that went back to
// Serverless as exited in the draft-deploy ledger.
package exit

import (
	"os"

	"github.com/spf13/cobra"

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
		opts    recoverpkg.ExitOptions
		profile string
	)
	cmd := &cobra.Command{
		Use:   "exit",
		Short: "Mark a service that went back to Serverless as exited from draft-deploy",
		Long: `Record in the ledger that the service left draft-deploy: one EXIT operation and the
markers exited, exitedAt and exitedGeneration in STATE. Nothing is deleted and the
generation and the baseline do not change.

  draft-deploy exit --service-name igaming --stage dev

It refuses unless the service is AVAILABLE with no open operation and its
CloudFormation stack <service>-<stage> exists in CREATE_COMPLETE, UPDATE_COMPLETE or
IMPORT_COMPLETE (a stack that cannot be read refuses too). From then on every command
refuses the service ("left draft-deploy ... onboard it again"), status shows EXITED,
and only deploy --reonboard brings it back: a new photo of AWS as baseline, generation
+1, no adopt.

Needs --state-table and --package-bucket (or their environment variables).`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := newEnv(cmd, profile)
			if err != nil {
				return err
			}
			opts.Actor = recoverpkg.CancelActorFromEnv(os.Getenv)
			return recoverpkg.RunExit(cmd.Context(), env, opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.Service, "service-name", "", "Service name")
	f.StringVar(&opts.Stage, "stage", "dev", "Deployment stage")
	f.StringVar(&opts.StackName, "stack-name", "", "CloudFormation stack that owns the service (default <service>-<stage>)")
	f.StringVar(&opts.Account, "account", "", "AWS account id (default: the one of the credentials)")
	f.StringVar(&opts.Region, "region", "", "AWS region (default: the one of the credentials)")
	f.StringVar(&profile, "profile", "", "AWS profile (defaults to AWS_PROFILE / default credentials chain)")
	_ = cmd.MarkFlagRequired("service-name")
	return cmd
}

var exitCmd = newCmd()

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return exitCmd
}
