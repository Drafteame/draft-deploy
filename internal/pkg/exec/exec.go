// Package exec runs shell scripts through bash, capturing their output.
//
// Mirrors github.com/Drafteame/draft/internal/pkg/exec with two additions:
// CommandContext for cancellation, and custom envs taking precedence over
// the inherited environment (Go keeps the last duplicate key in cmd.Env).
package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

type commandOptions struct {
	envs   map[string]string
	stdout io.Writer
	stderr io.Writer
}

type CommandOption func(*commandOptions)

// WithEnvs adds environment variables to the command, overriding inherited ones.
func WithEnvs(envs map[string]string) CommandOption {
	return func(o *commandOptions) {
		o.envs = envs
	}
}

// WithStdout tees the command's stdout to w.
func WithStdout(w io.Writer) CommandOption {
	return func(o *commandOptions) {
		o.stdout = w
	}
}

// WithStderr tees the command's stderr to w.
func WithStderr(w io.Writer) CommandOption {
	return func(o *commandOptions) {
		o.stderr = w
	}
}

// Command runs script with bash -c and returns its combined output.
func Command(script string, opts ...CommandOption) (string, error) {
	return CommandContext(context.Background(), script, opts...)
}

// CommandContext runs script with bash -c, killing it if ctx is cancelled,
// and returns its combined output.
func CommandContext(ctx context.Context, script string, opts ...CommandOption) (string, error) {
	options := commandOptions{}

	for _, opt := range opts {
		opt(&options)
	}

	cmd := exec.CommandContext(ctx, "bash", "-c", script)

	// Buffers to capture stdout and stderr
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	outWriters := []io.Writer{&stdout}
	errWriters := []io.Writer{&stderr}

	if options.stdout != nil {
		outWriters = append(outWriters, options.stdout)
	}

	if options.stderr != nil {
		errWriters = append(errWriters, options.stderr)
	}

	cmd.Stdout = io.MultiWriter(outWriters...)
	cmd.Stderr = io.MultiWriter(errWriters...)

	// Inherited environment first so explicit envs win on duplicate keys
	cmd.Env = os.Environ()

	for key, value := range options.envs {
		cmd.Env = append(cmd.Env, key+"="+value)
	}

	err := cmd.Run()

	exitCode := 0
	var exitErr *exec.ExitError

	if errors.As(err, &exitErr) {
		exitCode = exitErr.ExitCode()
	}

	out := strings.TrimSpace(stdout.String() + stderr.String())

	if err != nil {
		return out, fmt.Errorf("exec: %s [code %d]: %s, %w", script, exitCode, out, err)
	}

	return out, nil
}
