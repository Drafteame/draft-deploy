// Package status exposes the `status` command: a read-only view of a service
// in recoverable mode, or of every blocked service with --blocked.
package status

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
	return recoverpkg.CommandEnv{Config: cfg, Factory: aws, Identity: aws.Identity, Out: cmd.OutOrStdout()}, nil
}

func newCmd() *cobra.Command {
	var (
		opts    recoverpkg.StatusOptions
		profile string
	)
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show the recorded state of a service, or list blocked services",
		Long: `Show the state of a service in recoverable mode: availability, generation,
who holds the reservation, the active operation and, when blocked, why and what
to run next. It also says which release is running and who deployed it: its actor,
branch, trigger (manual, merge, tag or recover), commit, version and when it
finished (JSON: the "live" object, null when no deploy closed the service).
After a rollback or a revert those fields are those of the restored release
(null when they cannot be told), and rolledBackAt / rolledBackBy say when and
by whom it was undone. It only reads.

  draft-deploy status --service-name igaming --stage prod
  draft-deploy status --service-name igaming --stage prod --json
  draft-deploy status --blocked --json

--blocked lists every blocked service in the state table (all accounts and
regions recorded in it). Its --json output is versioned (schemaVersion) and
meant for machines. status only reads the recorded state; it does not query AWS.

Needs --state-table and --package-bucket (or their environment variables).`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: false,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := newEnv(cmd, profile)
			if err != nil {
				return err
			}
			return recoverpkg.RunStatus(cmd.Context(), env, opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.Service, "service-name", "", "Service name")
	f.StringVar(&opts.Stage, "stage", "dev", "Deployment stage")
	f.StringVar(&opts.Account, "account", "", "AWS account id (default: the one of the credentials)")
	f.StringVar(&opts.Region, "region", "", "AWS region (default: the one of the credentials)")
	f.StringVar(&profile, "profile", "", "AWS profile (defaults to AWS_PROFILE / default credentials chain)")
	f.BoolVar(&opts.JSON, "json", false, "Write stable, versioned JSON for machines")
	f.BoolVar(&opts.Blocked, "blocked", false, "List every blocked service in the state table instead of one")
	cmd.MarkFlagsMutuallyExclusive("blocked", "service-name")
	return cmd
}

var statusCmd = newCmd()

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return statusCmd
}
