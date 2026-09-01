package build

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

func BuildAppConfig(ctx context.Context, serviceDir, stage, accountID string) error {
	appPkl := filepath.Join(serviceDir, "config", "app", "app.pkl")
	if _, err := os.Stat(appPkl); os.IsNotExist(err) {
		return nil
	}

	pklDir := filepath.Dir(appPkl)

	outputPath := filepath.Join(pklDir, ".app-config.yaml")

	args := []string{"eval", "-f", "yaml"}

	pklProject := filepath.Join(pklDir, "PklProject")
	if _, err := os.Stat(pklProject); err == nil {
		args = append(args, "--project-dir", pklDir)
	}

	args = append(args, appPkl)

	cmd := exec.CommandContext(ctx, "pkl", args...)
	cmd.Env = append(os.Environ(),
		"STAGE="+stage,
		"AWS_ACCOUNT="+accountID,
	)

	output, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return fmt.Errorf("pkl eval app.pkl: %s", string(exitErr.Stderr))
		}
		return fmt.Errorf("pkl eval app.pkl: %w", err)
	}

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

	err := filepath.WalkDir(serviceDir, func(path string, d os.DirEntry, err error) error {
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
