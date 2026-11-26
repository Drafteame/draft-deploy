// Package rollback exposes the `rollback` command (stub until its recovery task lands).
package rollback

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

var rollbackCmd = &cobra.Command{
	Use:   "rollback",
	Short: "Return to the previous versions and verify",
	RunE: func(*cobra.Command, []string) error {
		return fmt.Errorf("rollback: %w", recovery.ErrNotImplemented)
	},
}

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return rollbackCmd
}
