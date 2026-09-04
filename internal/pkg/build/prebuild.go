package build

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/Drafteame/draft-deploy/internal/pkg/pkl"
)

// AppConfig evaluates config/app/app.pkl and writes the result as
// .app-config.yaml next to it and into every bootstrap.go's embed/ dir.
// Services without app.pkl are skipped.
func AppConfig(ctx context.Context, serviceDir, stage, accountID string) error {
	appPkl := filepath.Join(serviceDir, "config", "app", "app.pkl")
	if _, err := os.Stat(appPkl); os.IsNotExist(err) {
		return nil
	}

	pklDir := filepath.Dir(appPkl)

	opts := []pkl.EvalOption{
		pkl.WithEnvs(map[string]string{
			"STAGE":       stage,
			"AWS_ACCOUNT": accountID,
		}),
	}

	if _, err := os.Stat(filepath.Join(pklDir, "PklProject")); err == nil {
		opts = append(opts, pkl.WithProjectDir(pklDir))
	}

	output, err := pkl.Eval(ctx, appPkl, "yaml", opts...)
	if err != nil {
		return err
	}

	outputPath := filepath.Join(pklDir, ".app-config.yaml")

	if err := os.WriteFile(outputPath, output, 0644); err != nil {
		return fmt.Errorf("writing .app-config.yaml: %w", err)
	}

	bootstrapFiles, err := findBootstrapFiles(serviceDir)
	if err != nil {
		return fmt.Errorf("finding bootstrap files: %w", err)
	}

	for _, bsFile := range bootstrapFiles {
		embedDir := filepath.Join(filepath.Dir(bsFile), "embed")

		if err := os.MkdirAll(embedDir, 0755); err != nil {
			return fmt.Errorf("creating embed dir %s: %w", embedDir, err)
		}

		dest := filepath.Join(embedDir, ".app-config.yaml")
		if err := os.WriteFile(dest, output, 0644); err != nil {
			return fmt.Errorf("copying app config to %s: %w", dest, err)
		}
	}

	return nil
}

func findBootstrapFiles(serviceDir string) ([]string, error) {
	var files []string

	err := filepath.WalkDir(serviceDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if !d.IsDir() && d.Name() == "bootstrap.go" {
			files = append(files, path)
		}

		return nil
	})

	return files, err
}
