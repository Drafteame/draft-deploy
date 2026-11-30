// Package cancel exposes the `cancel` command: it closes a deploy that has not
// changed anything in AWS.
package cancel

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/recovery"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// newLease returns the reservation used by cancel: it takes the turn without
// changing availability or activeOperationId and gives it back on any refusal
// (recover.StoreCancelLease). Tests replace it with fakes.
var newLease = func(st *store.Store) recoverpkg.CancelLease { return recoverpkg.NewStoreCancelLease(st) }

// newEnv builds the environment of the command. Tests replace it with fakes so
// no AWS client is ever created.
var newEnv = func(cmd *cobra.Command, profile string) (recoverpkg.CommandEnv, error) {
	cfg, err := recovery.Resolve(recovery.Flags, os.Getenv)
	if err != nil {
		return recoverpkg.CommandEnv{}, err
	}
	aws := &recoverpkg.StatusAWS{Profile: profile}
	return recoverpkg.CommandEnv{Config: cfg, Factory: aws, Identity: aws.Identity, Lease: newLease, Out: cmd.OutOrStdout()}, nil
}

func newCmd() *cobra.Command {
	var (
		opts    recoverpkg.CancelOptions
		profile string
	)
	cmd := &cobra.Command{
		Use:   "cancel",
		Short: "Close a deploy that has not changed anything in AWS",
		Long: `Close the open deploy of a service as CANCELLED and free the service, only if
no step may have changed AWS. The generation does not move. If AWS may have been
touched, cancel refuses and points at resume or rollback.

  draft-deploy cancel --service-name igaming --stage prod --reason "wrong package"

--reason is required: one plain line of at most 512 bytes. It is written in the
operation (cancelReason) with a hash or role of who cancelled (cancelActor), never
a name or an email. cancel takes the reservation like any command: if another
deploy holds it, cancel fails with "busy".

Needs --state-table and --package-bucket (or their environment variables).`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := newEnv(cmd, profile)
			if err != nil {
				return err
			}
			if opts.RunID == "" {
				if id := os.Getenv("GITHUB_RUN_ID"); id != "" {
					opts.RunID = id + "/" + os.Getenv("GITHUB_RUN_ATTEMPT")
				}
			}
			opts.Actor = recoverpkg.CancelActorFromEnv(os.Getenv)
			return recoverpkg.RunCancel(cmd.Context(), env, opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.Service, "service-name", "", "Service name")
	f.StringVar(&opts.Stage, "stage", "dev", "Deployment stage")
	f.StringVar(&opts.Account, "account", "", "AWS account id (default: the one of the credentials)")
	f.StringVar(&opts.Region, "region", "", "AWS region (default: the one of the credentials)")
	f.StringVar(&profile, "profile", "", "AWS profile (defaults to AWS_PROFILE / default credentials chain)")
	f.StringVar(&opts.Reason, "reason", "", "Why the deploy is cancelled (required)")
	_ = cmd.MarkFlagRequired("service-name")
	return cmd
}

var cancelCmd = newCmd()

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return cancelCmd
}
