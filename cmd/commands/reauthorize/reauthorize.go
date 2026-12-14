// Package reauthorize exposes the `reauthorize` command (stub until its recovery task lands).
package reauthorize

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

var reauthorizeCmd = &cobra.Command{
	Use:   "reauthorize",
	Short: "Re-check a package against the new service state",
	RunE: func(*cobra.Command, []string) error {
		return fmt.Errorf("reauthorize: %w", recovery.ErrNotImplemented)
	},
}

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return reauthorizeCmd
}
