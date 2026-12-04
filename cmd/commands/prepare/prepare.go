// Package prepare exposes the `prepare` command.
package prepare

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/cmd/commands/internal/common"
	prepareaction "github.com/Drafteame/draft-deploy/internal/actions/prepare"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
)

var opts prepareaction.Options

var prepareCmd = &cobra.Command{
	Use:   "prepare",
	Short: "Build a package and upload it to S3 without touching Lambda",
	Long: `Build every function of a service and upload a content-addressed package
to s3://<package-bucket>/packages/<service>/<stage>/<hash>/ : one ZIP per
function plus manifest.json with the sha256 of each ZIP.

The same code and configuration always give the same hash, and uploading the
same package twice changes nothing. prepare does not touch Lambda or DynamoDB;
it needs the package bucket (--package-bucket or DRAFT_DEPLOY_PACKAGE_BUCKET).
If a state table is configured (--state-table or DRAFT_DEPLOY_STATE_TABLE) it also
reads STATE.generation once (read-only) and records it as baseGeneration in the
manifest; the generation is not part of the package hash.

  draft-deploy prepare --service-name igaming --stage dev --package-bucket draft-deploy-packages-dev`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		common.ChDir(cmd)
		opts.Bucket = recovery.ResolveBucket(recovery.Flags, os.Getenv)
		opts.StateTable = stateTable(recovery.Flags.StateTable, os.Getenv)
		if opts.WaitBusy == 0 {
			w, err := run.WaitBusyFromEnv(os.Getenv)
			if err != nil {
				return err
			}
			opts.WaitBusy = w
		}
		if opts.Bucket == "" {
			return fmt.Errorf("prepare: package bucket is required (--package-bucket or %s)", recovery.EnvPackageBucket)
		}
		res, err := prepareaction.Exec(cmd.Context(), opts)
		if err != nil {
			log.Exitf(1, "prepare failed: %v", err)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "hash: %s\nmanifest: %s\n", res.Manifest.Hash, res.ManifestURI)
		return err
	},
}

// stateTable returns the optional state table (flag, then env). It is only
// used to record the base generation in the manifest; without it prepare
// behaves as before. recovery.Resolve is not used: it rejects a bucket
// without a table, which is valid here.
func stateTable(flag string, getenv func(string) string) string {
	if t := strings.TrimSpace(flag); t != "" {
		return t
	}
	return strings.TrimSpace(getenv(recovery.EnvStateTable))
}

func init() {
	f := prepareCmd.Flags()
	f.StringVar(&opts.ServiceDir, "service-dir", "", "Path to the service directory containing service.pkl")
	f.StringVar(&opts.ServiceName, "service-name", "", "Service name as declared in service.pkl, searched from the git root")
	f.StringVar(&opts.Stage, "stage", "dev", "Deployment stage (feature, dev, prod)")
	f.StringVar(&opts.Profile, "profile", "", "AWS profile (defaults to AWS_PROFILE / default credentials chain)")
	f.DurationVar(&opts.WaitBusy, "wait-busy", 0, "Wait while another deploy holds the service, up to this long (15m without a value, or DRAFT_DEPLOY_WAIT_BUSY), before reading its generation")
	f.Lookup("wait-busy").NoOptDefVal = run.DefaultWaitBusy.String()
	f.StringVar(&opts.ReleaseID, "release-id", "", "CI release that originated the package (recorded in the manifest)")
	prepareCmd.MarkFlagsOneRequired("service-dir", "service-name")
	prepareCmd.MarkFlagsMutuallyExclusive("service-dir", "service-name")
}

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return prepareCmd
}
