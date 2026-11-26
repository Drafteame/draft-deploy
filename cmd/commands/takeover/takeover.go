// Package takeover exposes the `takeover` command (stub until its recovery task lands).
package takeover

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

var takeoverCmd = &cobra.Command{
	Use:   "takeover",
	Short: "Confirm the previous job ended and take over the lease",
	RunE: func(*cobra.Command, []string) error {
		return fmt.Errorf("takeover: %w", recovery.ErrNotImplemented)
	},
}

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return takeoverCmd
}
