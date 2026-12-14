package config

import (
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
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
	keys := slices.Sorted(maps.Keys(s.Functions))
	seen := make(map[string]string, len(keys))
	for _, key := range keys {
		sourceDir := s.Functions[key].SourceDir
		if err := validateSourceDirShape(key, sourceDir); err != nil {
			return err
		}
		if sourceDir == "" {
			continue
		}
		clean := path.Clean(filepath.ToSlash(sourceDir))
		if other, ok := seen[clean]; ok {
			return sharedSourceDirError(other, key, clean)
		}
		seen[clean] = key
	}
	return nil
}

func sharedSourceDirError(first, second, dir string) error {
	return fmt.Errorf("functions %q and %q resolve to the same source directory %q: each function needs its own directory with a main.go", first, second, dir)
}

// CheckSourceDirs refuses two functions of the service that resolve to the
// same source directory once symlinks are resolved. That covers a `sourceDir`
// that points at the cmd/<key>/ of another function and a function without
// `sourceDir` whose default directory is the `sourceDir` of another.
//
// A function whose directory cannot be resolved is skipped here: the build
// reports it with its own error. Disabled functions are not in Functions and
// do not take part.
func (s *ServiceConfig) CheckSourceDirs(serviceDir string) error {
	keys := slices.Sorted(maps.Keys(s.Functions))
	seen := make(map[string]string, len(keys))
	for _, key := range keys {
		dir, err := s.SourceDirOf(serviceDir, key)
		if err != nil {
			continue
		}
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			continue
		}
		if other, ok := seen[resolved]; ok {
			return sharedSourceDirError(other, key, resolved)
		}
		seen[resolved] = key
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
