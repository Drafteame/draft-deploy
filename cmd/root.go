package cmd

import "github.com/spf13/cobra"

var rootCmd = &cobra.Command{
	Use:           "draft-deploy",
	Short:         "Draftea deploy CLI for Lambda functions",
	SilenceErrors: true,
}

func Execute() error {
	return rootCmd.Execute()
}
