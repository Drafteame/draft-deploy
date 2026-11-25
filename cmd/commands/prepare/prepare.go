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
it only needs the package bucket (--package-bucket or DRAFT_DEPLOY_PACKAGE_BUCKET).

  draft-deploy prepare --service-name igaming --stage dev --package-bucket draft-deploy-packages-dev`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		common.ChDir(cmd)
		opts.Bucket = bucket(recovery.Flags.PackageBucket, os.Getenv)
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

// bucket resolves the package bucket: a non-empty flag wins over the env var.
// recovery.Resolve is not used on purpose: it rejects a bucket without a
// state table, and prepare never needs the table.
func bucket(flag string, getenv func(string) string) string {
	if b := strings.TrimSpace(flag); b != "" {
		return b
	}
	return strings.TrimSpace(getenv(recovery.EnvPackageBucket))
}

func init() {
	f := prepareCmd.Flags()
	f.StringVar(&opts.ServiceDir, "service-dir", "", "Path to the service directory containing service.pkl")
	f.StringVar(&opts.ServiceName, "service-name", "", "Service name as declared in service.pkl, searched from the git root")
	f.StringVar(&opts.Stage, "stage", "dev", "Deployment stage (feature, dev, prod)")
	f.StringVar(&opts.Profile, "profile", "", "AWS profile (defaults to AWS_PROFILE / default credentials chain)")
	f.StringVar(&opts.ReleaseID, "release-id", "", "CI release that originated the package (recorded in the manifest)")
	prepareCmd.MarkFlagsOneRequired("service-dir", "service-name")
	prepareCmd.MarkFlagsMutuallyExclusive("service-dir", "service-name")
}

// GetCmd returns the command.
func GetCmd() *cobra.Command {
	return prepareCmd
}
