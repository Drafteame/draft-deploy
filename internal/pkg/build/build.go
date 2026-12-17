// Package build compiles Lambda functions and prepares their embedded config.
package build

import (
	"archive/zip"
	"compress/flate"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/Drafteame/draft-deploy/internal/pkg/exec"
)

type Builder struct {
	sourcePath string
	buildTags  string
	goarch     string
}

func New(sourcePath, buildTags, goarch string) *Builder {
	if goarch == "" {
		goarch = "arm64"
	}

	return &Builder{
		sourcePath: sourcePath,
		buildTags:  buildTags,
		goarch:     goarch,
	}
}

// BuildAndPackage compiles the function into a bootstrap binary and zips it.
// The zip lives in a fresh temp dir; the caller owns its removal
// (os.RemoveAll(filepath.Dir(zipPath))).
func (b *Builder) BuildAndPackage(ctx context.Context) (string, error) {
	tmpDir, err := os.MkdirTemp("", "draft-deploy-*")
	if err != nil {
		return "", fmt.Errorf("creating temp dir: %w", err)
	}

	binaryPath := filepath.Join(tmpDir, "bootstrap")

	if err := b.compile(ctx, binaryPath); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}

	zipPath := filepath.Join(tmpDir, "bootstrap.zip")

	if err := createZip(binaryPath, zipPath); err != nil {
		_ = os.RemoveAll(tmpDir)
		return "", err
	}

	_ = os.Remove(binaryPath)

	return zipPath, nil
}

func (b *Builder) compile(ctx context.Context, outputPath string) error {
	script := fmt.Sprintf(`cd %q && go build -ldflags="-s -w" -tags %q -o %q .`,
		b.sourcePath, b.buildTags, outputPath)

	envs := map[string]string{
		"CGO_ENABLED": "0",
		"GOOS":        "linux",
		"GOARCH":      b.goarch,
	}

	if _, err := exec.CommandContext(ctx, script, exec.WithEnvs(envs)); err != nil {
		return fmt.Errorf("go build: %w", err)
	}

	return nil
}

// defaultDeflateLevel is the Deflate level of every bootstrap ZIP. Level 1
// zips about 45% faster than archive/zip's level 5 for ZIPs about 12% larger;
// the measurements are in the PR that set it.
const defaultDeflateLevel = 1

func createZip(binaryPath, zipPath string) error {
	return createZipAt(binaryPath, zipPath, defaultDeflateLevel)
}

// createZipAt is createZip with the Deflate level of the entry as a parameter.
func createZipAt(binaryPath, zipPath string, level int) (err error) {
	zipFile, err := os.Create(zipPath)
	if err != nil {
		return fmt.Errorf("creating zip file: %w", err)
	}
	defer func() {
		if cerr := zipFile.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing zip file: %w", cerr)
		}
	}()

	binary, err := os.Open(binaryPath)
	if err != nil {
		return fmt.Errorf("opening binary: %w", err)
	}
	defer func() { _ = binary.Close() }()

	info, err := binary.Stat()
	if err != nil {
		return fmt.Errorf("stat binary: %w", err)
	}

	header, err := zip.FileInfoHeader(info)
	if err != nil {
		return fmt.Errorf("creating zip header: %w", err)
	}

	header.Name = "bootstrap"
	header.Method = zip.Deflate
	header.SetMode(0755)

	w := zip.NewWriter(zipFile)
	w.RegisterCompressor(zip.Deflate, func(out io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(out, level)
	})

	writer, err := w.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("creating zip entry: %w", err)
	}

	if _, err := io.Copy(writer, binary); err != nil {
		return fmt.Errorf("writing to zip: %w", err)
	}

	// Close flushes the central directory; ignoring it yields a truncated archive.
	if err := w.Close(); err != nil {
		return fmt.Errorf("finalizing zip: %w", err)
	}

	return nil
}
