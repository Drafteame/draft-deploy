package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// validateSourceDirShape checks the syntax of FunctionConfig.SourceDir, the
// same rules the jumpship package enforces in PKL: relative to the service
// directory, with no `..` segment and no trailing slash. It is checked here too
// because a service.pkl written by hand or built against an older package never
// goes through the PKL constraint.
func validateSourceDirShape(funcKey, sourceDir string) error {
	switch {
	case sourceDir == "":
		return nil
	case strings.TrimSpace(sourceDir) == "":
		return fmt.Errorf("function %q: sourceDir cannot be blank", funcKey)
	case filepath.IsAbs(sourceDir) || strings.HasPrefix(sourceDir, "/") || strings.HasPrefix(sourceDir, `\`):
		return fmt.Errorf("function %q: sourceDir %q must be relative to the service directory", funcKey, sourceDir)
	case strings.HasSuffix(sourceDir, "/"):
		return fmt.Errorf("function %q: sourceDir %q must not end with /", funcKey, sourceDir)
	}
	for _, part := range strings.Split(filepath.ToSlash(sourceDir), "/") {
		if part == ".." {
			return fmt.Errorf("function %q: sourceDir %q must not contain ..", funcKey, sourceDir)
		}
	}
	return nil
}

func (s *ServiceConfig) validateSourceDirs() error {
	for key, fn := range s.Functions {
		if err := validateSourceDirShape(key, fn.SourceDir); err != nil {
			return err
		}
	}
	return nil
}

// ResolveSourceDir returns the directory that holds the handler of funcKey.
//
// Without sourceDir it searches cmd/**/<funcKey>/main.go (FindSourceDir). With
// it, the directory is serviceDir/sourceDir: it must exist, stay inside the
// service directory once symlinks are resolved, and contain a main.go.
func ResolveSourceDir(serviceDir, funcKey, sourceDir string) (string, error) {
	if sourceDir == "" {
		return FindSourceDir(serviceDir, funcKey)
	}
	if err := validateSourceDirShape(funcKey, sourceDir); err != nil {
		return "", err
	}
	dir := filepath.Join(serviceDir, filepath.FromSlash(sourceDir))
	root, err := filepath.EvalSymlinks(serviceDir)
	if err != nil {
		return "", fmt.Errorf("function %q: resolving service directory %s: %w", funcKey, serviceDir, err)
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("function %q: sourceDir %q does not exist under %s", funcKey, sourceDir, serviceDir)
		}
		return "", fmt.Errorf("function %q: resolving sourceDir %q: %w", funcKey, sourceDir, err)
	}
	rel, err := filepath.Rel(root, realDir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("function %q: sourceDir %q resolves outside the service directory", funcKey, sourceDir)
	}
	info, err := os.Stat(filepath.Join(realDir, "main.go"))
	if err != nil || info.IsDir() {
		return "", fmt.Errorf("function %q: sourceDir %q has no main.go", funcKey, sourceDir)
	}
	return dir, nil
}

// SourceDirOf is ResolveSourceDir with the sourceDir the PKL declares for funcKey.
func (s *ServiceConfig) SourceDirOf(serviceDir, funcKey string) (string, error) {
	return ResolveSourceDir(serviceDir, funcKey, s.Functions[funcKey].SourceDir)
}
