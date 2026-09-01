package pkl

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/Drafteame/draft-deploy/internal/config"
)

func EvalService(ctx context.Context, serviceDir, stage, accountID, region string) (*config.ServiceConfig, error) {
	servicePkl := filepath.Join(serviceDir, "service.pkl")

	cmd := exec.CommandContext(ctx, "pkl", "eval", "-f", "json", "--project-dir", serviceDir, servicePkl)
	cmd.Env = append(os.Environ(),
		"STAGE="+stage,
		"AWS_ACCOUNT="+accountID,
		"AWS_REGION="+region,
	)

	output, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("pkl eval failed: %s", string(exitErr.Stderr))
		}

		return nil, fmt.Errorf("pkl eval: %w", err)
	}

	var cfg config.ServiceConfig
	if err := json.Unmarshal(output, &cfg); err != nil {
		return nil, fmt.Errorf("parsing pkl output: %w", err)
	}

	return &cfg, nil
}
