package deploy

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/pkg/exec"
)

const serviceFile = "service.pkl"

// namePattern matches a literal `name = "..."` assignment in service.pkl.
var namePattern = regexp.MustCompile(`(?m)^name\s*=\s*"([^"]+)"`)

// resolveService returns the absolute service directory from either an
// explicit path or a service name searched from the git root.
func resolveService(dir, name string) (string, error) {
	if dir != "" {
		return resolveServiceDir(dir)
	}

	root, err := gitRoot()
	if err != nil {
		return "", err
	}

	matches, err := findServiceByName(root, name)
	if err != nil {
		return "", fmt.Errorf("searching for service %q: %w", name, err)
	}

	switch len(matches) {
	case 0:
		return "", fmt.Errorf("service %q not found (no %s declares name = %q)", name, serviceFile, name)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("service %q is ambiguous, found in:\n  %s", name, strings.Join(matches, "\n  "))
	}
}

// ResolveService is shared by deploy and the read-only plan command.
func ResolveService(dir, name string) (string, error) { return resolveService(dir, name) }

func resolveServiceDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolving service dir: %w", err)
	}

	if !isDir(abs) {
		return "", fmt.Errorf("service directory %q not found", dir)
	}

	if _, err := os.Stat(filepath.Join(abs, serviceFile)); err != nil {
		return "", fmt.Errorf("%s not found in %s", serviceFile, abs)
	}

	return abs, nil
}

// gitRoot returns the absolute path of the git repository root of the cwd.
func gitRoot() (string, error) {
	out, err := exec.Command("git rev-parse --show-toplevel")
	if err != nil {
		return "", fmt.Errorf("failed to find git root: %w", err)
	}

	return strings.TrimSpace(out), nil
}

// findServiceByName walks root looking for service.pkl files that declare
// `name = "<name>"`.
func findServiceByName(root, name string) ([]string, error) {
	var matches []string

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // skip unreadable entries
		}

		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", ".serverless", ".bin", ".devenv", "vendor":
				return filepath.SkipDir
			}

			return nil
		}

		if d.Name() != serviceFile {
			return nil
		}

		if pklServiceName(path) == name {
			matches = append(matches, filepath.Dir(path))
		}

		return nil
	})

	return matches, err
}

func pklServiceName(path string) string {
	content, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	m := namePattern.FindSubmatch(content)
	if m == nil {
		return ""
	}

	return string(m[1])
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
