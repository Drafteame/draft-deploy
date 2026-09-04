// Package commands defines the root cobra command and its persistent flags.
package commands

import (
	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/data"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
)

// Version is injected at build time via -ldflags.
var Version = "development"

var rootCmd = &cobra.Command{
	Use:     "draft-deploy <command>",
	Short:   "Draftea deploy CLI for Lambda functions",
	Example: "draft-deploy deploy --service-name igaming --stage dev",
	Version: Version,
	Run:     run,
}

func init() {
	rootCmd.PersistentFlags().StringVarP(&data.Flags.WorkingDir, "working-dir", "w", "", "Working directory")
}

func run(cmd *cobra.Command, _ []string) {
	if err := cmd.Help(); err != nil {
		log.Exitf(1, "failed to print help: %s", err.Error())
	}
}

func GetCmd() *cobra.Command {
	return rootCmd
}
