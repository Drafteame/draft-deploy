// Package adopt exposes the `adopt` command (stub until its recovery task lands).
package adopt

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

var adoptCmd = &cobra.Command{
	Use:   "adopt",
	Short: "Record what is in AWS today as the new baseline",
	RunE: func(*cobra.Command, []string) error {
		return fmt.Errorf("adopt: %w", recovery.ErrNotImplemented)
	},
}

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return adoptCmd
}
