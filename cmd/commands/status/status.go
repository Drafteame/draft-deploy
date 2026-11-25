// Package status exposes the `status` command (stub until its recovery task lands).
package status

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show recorded progress and what AWS says today",
	RunE: func(*cobra.Command, []string) error {
		return fmt.Errorf("status: %w", recovery.ErrNotImplemented)
	},
}

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return statusCmd
}
