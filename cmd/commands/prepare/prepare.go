// Package prepare exposes the `prepare` command (stub until its recovery task lands).
package prepare

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

var prepareCmd = &cobra.Command{
	Use:   "prepare",
	Short: "Build a package and upload it to S3 without touching Lambda",
	RunE: func(*cobra.Command, []string) error {
		return fmt.Errorf("prepare: %w", recovery.ErrNotImplemented)
	},
}

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return prepareCmd
}
