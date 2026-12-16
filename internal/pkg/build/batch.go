package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/Drafteame/draft-deploy/internal/pkg/exec"
)

// ModuleRoot returns the directory of the nearest go.mod at or above dir: the
// module a package in dir belongs to.
func ModuleRoot(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", dir, err)
	}
	for d := abs; ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d, nil
		}
		if filepath.Dir(d) == d {
			return "", fmt.Errorf("no go.mod above %s", dir)
		}
	}
}

// CompileBatch compiles several main packages of one module with a single
// go build call. Each binary lands in outDir under the base name of its
// package directory, so two packages with the same base name are refused.
// It returns the binary path of each package directory.
func CompileBatch(ctx context.Context, moduleRoot string, pkgDirs []string, buildTags, goarch, outDir string) (map[string]string, error) {
	if len(pkgDirs) == 0 {
		return map[string]string{}, nil
	}
	seen := make(map[string]string, len(pkgDirs))
	args := make([]string, 0, len(pkgDirs))
	for _, d := range pkgDirs {
		base := filepath.Base(d)
		if prev, ok := seen[base]; ok {
			return nil, fmt.Errorf("packages %s and %s both build to %q in one batch", prev, d, base)
		}
		seen[base] = d
		rel, err := filepath.Rel(moduleRoot, d)
		if err != nil {
			return nil, fmt.Errorf("relating %s to %s: %w", d, moduleRoot, err)
		}
		args = append(args, fmt.Sprintf("%q", "./"+filepath.ToSlash(rel)))
	}

	script := fmt.Sprintf(`cd %q && go build -ldflags="-s -w" -tags %q -o %q %s`,
		moduleRoot, buildTags, outDir+string(filepath.Separator), strings.Join(args, " "))

	envs := map[string]string{
		"CGO_ENABLED": "0",
		"GOOS":        "linux",
		"GOARCH":      goarch,
	}
	if _, err := exec.CommandContext(ctx, script, exec.WithEnvs(envs)); err != nil {
		return nil, fmt.Errorf("go build: %w", err)
	}

	out := make(map[string]string, len(pkgDirs))
	for base, d := range seen {
		out[d] = filepath.Join(outDir, base)
	}
	return out, nil
}

// BatchAndPackage compiles the packages of one module in one go build and
// zips each binary as a bootstrap, like BuildAndPackage does for one. It returns
// the ZIP bytes keyed by package directory.
func BatchAndPackage(ctx context.Context, moduleRoot string, pkgDirs []string, buildTags, goarch string) (map[string][]byte, error) {
	tmpDir, err := os.MkdirTemp("", "draft-deploy-batch-*")
	if err != nil {
		return nil, fmt.Errorf("creating temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	bins, err := CompileBatch(ctx, moduleRoot, pkgDirs, buildTags, goarch, tmpDir)
	if err != nil {
		return nil, err
	}
	// Deflate is the slow part once the compile is batched, so the zips run in
	// parallel, one per CPU at most.
	var (
		mu   sync.Mutex
		out  = make(map[string][]byte, len(bins))
		wg   sync.WaitGroup
		errs []error
		sem  = make(chan struct{}, runtime.NumCPU())
	)
	for dir, bin := range bins {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			zipPath := bin + ".zip"
			err := createZip(bin, zipPath)
			var raw []byte
			if err == nil {
				raw, err = os.ReadFile(zipPath)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, fmt.Errorf("zip of %s: %w", dir, err))
				return
			}
			out[dir] = raw
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return out, nil
}

// ZipBinary writes binaryPath into zipPath as a bootstrap entry, the same
// archive BuildAndPackage produces. It is exported so timing can separate the
// zip from the compile.
func ZipBinary(binaryPath, zipPath string) error {
	return createZip(binaryPath, zipPath)
}

// Compile runs go build for this one function into outputPath. It is exported
// so timing can separate the compile from the zip.
func (b *Builder) Compile(ctx context.Context, outputPath string) error {
	return b.compile(ctx, outputPath)
}

// ZipBinaryAt is ZipBinary with the Deflate level as a parameter. It is for
// measuring levels; production uses ZipBinary.
func ZipBinaryAt(binaryPath, zipPath string, level int) error {
	return createZipAt(binaryPath, zipPath, level)
}
