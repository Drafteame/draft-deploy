package plan

import (
	"os"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/cmd/commands/internal/common"
	planaction "github.com/Drafteame/draft-deploy/internal/actions/plan"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
)

var opts planaction.Options

var planCmd = &cobra.Command{
	Use:   "plan",
	Short: "Compare PKL configuration with AWS without modifying it",
	Long: `Compare PKL configuration with AWS without modifying it.

Exit codes: 0 no differences; 2 differences detected; 1 an error, a read error, or an
HTTP API mapping key that another API (or another stage) already holds: a deploy would
refuse it before writing anything, and the message names the key, the domain and the
API that owns it.`,
	Run: func(cmd *cobra.Command, _ []string) {
		common.ChDir(cmd)
		if err := planaction.Exec(cmd.Context(), opts, os.Stdout); err != nil {
			if exitErr, ok := err.(planaction.ExitError); ok {
				log.Exitf(exitErr.Code, "%v", exitErr)
			}
			log.Exitf(1, "plan failed: %v", err)
		}
	},
}

func init() {
	f := planCmd.Flags()
	f.StringVar(&opts.ServiceDir, "service-dir", "", "Path to the service directory containing service.pkl")
	f.StringVar(&opts.ServiceName, "service-name", "", "Service name as declared in service.pkl")
	f.StringVar(&opts.Stage, "stage", "dev", "Deployment stage (feature, dev, prod)")
	f.StringVar(&opts.Profile, "profile", "", "AWS profile")
	f.BoolVar(&opts.JSON, "json", false, "Render the plan as JSON")
	f.StringVar(&opts.OtelConfigDir, "otel-config", "", "Path to OTel collector config directory (read-only equivalence check)")
	f.BoolVar(&opts.CheckRollout, "check-rollout", false, "Only validate the rollout block of service.pkl for dev and prod, without AWS; prints <file>:<stage>: <message> per problem and exits 1 on any")
	planCmd.MarkFlagsOneRequired("service-dir", "service-name")
	planCmd.MarkFlagsMutuallyExclusive("service-dir", "service-name")
}

func GetCmd() *cobra.Command { return planCmd }
