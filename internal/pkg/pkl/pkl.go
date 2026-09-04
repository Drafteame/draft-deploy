// Package pkl evaluates PKL modules through the pkl CLI.
package pkl

import (
	"bytes"
	"context"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/pkg/exec"
)

type evalOptions struct {
	projectDir string
	envs       map[string]string
}

type EvalOption func(*evalOptions)

// WithProjectDir passes --project-dir so package dependencies resolve.
func WithProjectDir(dir string) EvalOption {
	return func(o *evalOptions) {
		o.projectDir = dir
	}
}

// WithEnvs exposes variables to the module via read("env:...").
func WithEnvs(envs map[string]string) EvalOption {
	return func(o *evalOptions) {
		o.envs = envs
	}
}

// Eval evaluates module and returns its rendered output in the given format
// ("json", "yaml", ...). Only stdout is returned so warnings on stderr never
// corrupt the payload; on failure stderr is included in the error.
func Eval(ctx context.Context, module, format string, opts ...EvalOption) ([]byte, error) {
	options := evalOptions{}

	for _, o := range opts {
		o(&options)
	}

	script := fmt.Sprintf("pkl eval -f %s", format)

	if options.projectDir != "" {
		script += fmt.Sprintf(" --project-dir %q", options.projectDir)
	}

	script += fmt.Sprintf(" %q", module)

	var stdout bytes.Buffer

	_, err := exec.CommandContext(ctx, script, exec.WithStdout(&stdout), exec.WithEnvs(options.envs))
	if err != nil {
		return nil, fmt.Errorf("pkl eval %s: %w", module, err)
	}

	return stdout.Bytes(), nil
}
