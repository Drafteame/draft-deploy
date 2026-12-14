// Package commands defines the root cobra command and its persistent flags.
package commands

import (
	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/cmd/commands/adopt"
	"github.com/Drafteame/draft-deploy/cmd/commands/cancel"
	"github.com/Drafteame/draft-deploy/cmd/commands/checkowner"
	exitcmd "github.com/Drafteame/draft-deploy/cmd/commands/exit"
	"github.com/Drafteame/draft-deploy/cmd/commands/prepare"
	"github.com/Drafteame/draft-deploy/cmd/commands/reauthorize"
	"github.com/Drafteame/draft-deploy/cmd/commands/resume"
	"github.com/Drafteame/draft-deploy/cmd/commands/revert"
	"github.com/Drafteame/draft-deploy/cmd/commands/rollback"
	"github.com/Drafteame/draft-deploy/cmd/commands/status"
	"github.com/Drafteame/draft-deploy/cmd/commands/takeover"
	"github.com/Drafteame/draft-deploy/internal/data"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery"
)

// Version is injected at build time via -ldflags.
var Version = "development"

// Commit is the short commit of the build, injected at build time via -ldflags
// (empty when it is not known).
var Commit = ""

var rootCmd = &cobra.Command{
	Use:     "draft-deploy <command>",
	Short:   "Draftea deploy CLI for Lambda functions",
	Example: "draft-deploy deploy --service-name igaming --stage dev",
	Version: Version,
	Run:     run,
}

func init() {
	rootCmd.PersistentFlags().StringVarP(&data.Flags.WorkingDir, "working-dir", "w", "", "Working directory")
	// Opt-in switches of the recoverable mode. Both are required; without them
	// deploy behaves exactly as before. Env: DRAFT_DEPLOY_STATE_TABLE and
	// DRAFT_DEPLOY_PACKAGE_BUCKET.
	rootCmd.PersistentFlags().StringVar(&recovery.Flags.StateTable, "state-table", "", "DynamoDB state table that enables recoverable deploys (env DRAFT_DEPLOY_STATE_TABLE)")
	rootCmd.PersistentFlags().StringVar(&recovery.Flags.RequestID, "request-id", "", "Stable id of this deploy request; a re-run with the same id resumes the same operation (env DRAFT_DEPLOY_REQUEST_ID)")
	rootCmd.PersistentFlags().StringVar(&recovery.Flags.PackageBucket, "package-bucket", "", "S3 bucket for deploy packages (env DRAFT_DEPLOY_PACKAGE_BUCKET)")

	rootCmd.AddCommand(
		prepare.GetCmd(),
		status.GetCmd(),
		cancel.GetCmd(),
		takeover.GetCmd(),
		resume.GetCmd(),
		rollback.GetCmd(),
		revert.GetCmd(),
		adopt.GetCmd(),
		reauthorize.GetCmd(),
		exitcmd.GetCmd(),
		checkowner.GetCmd(),
	)
}

func run(cmd *cobra.Command, _ []string) {
	if err := cmd.Help(); err != nil {
		log.Exitf(1, "failed to print help: %s", err.Error())
	}
}

func GetCmd() *cobra.Command {
	return rootCmd
}
