// Package cancel exposes the `cancel` command (stub until its recovery task lands).
package cancel

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

var cancelCmd = &cobra.Command{
	Use:   "cancel",
	Short: "Close a deploy that has not changed anything in AWS",
	RunE: func(*cobra.Command, []string) error {
		return fmt.Errorf("cancel: %w", recovery.ErrNotImplemented)
	},
}

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return cancelCmd
}
