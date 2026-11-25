// Package resume exposes the `resume` command (stub until its recovery task lands).
package resume

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

var resumeCmd = &cobra.Command{
	Use:   "resume",
	Short: "Continue an interrupted deploy with the same package",
	RunE: func(*cobra.Command, []string) error {
		return fmt.Errorf("resume: %w", recovery.ErrNotImplemented)
	},
}

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return resumeCmd
}
