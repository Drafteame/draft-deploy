package build

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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

func (b *Builder) BuildAndPackage(ctx context.Context) (string, error) {
	tmpDir, err := os.MkdirTemp("", "idp-deploy-*")
	if err != nil {
		return "", fmt.Errorf("creating temp dir: %w", err)
	}

	binaryPath := filepath.Join(tmpDir, "bootstrap")

	if err := b.compile(ctx, binaryPath); err != nil {
		os.RemoveAll(tmpDir)
		return "", err
	}

	zipPath := filepath.Join(tmpDir, "bootstrap.zip")

	if err := b.createZip(binaryPath, zipPath); err != nil {
		os.RemoveAll(tmpDir)
		return "", err
	}

	os.Remove(binaryPath)

	return zipPath, nil
}

func (b *Builder) compile(ctx context.Context, outputPath string) error {
	args := []string{
		"build",
		"-ldflags=-s -w",
		"-tags", b.buildTags,
		"-o", outputPath,
		".",
	}

	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = b.sourcePath
	cmd.Env = append(os.Environ(),
		"CGO_ENABLED=0",
		"GOOS=linux",
		"GOARCH="+b.goarch,
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go build: %w", err)
	}

	return nil
}

func (b *Builder) createZip(binaryPath, zipPath string) error {
	zipFile, err := os.Create(zipPath)
	if err != nil {
		return fmt.Errorf("creating zip file: %w", err)
	}
	defer zipFile.Close()

	w := zip.NewWriter(zipFile)
	defer w.Close()

	binary, err := os.Open(binaryPath)
	if err != nil {
		return fmt.Errorf("opening binary: %w", err)
	}
	defer binary.Close()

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

	writer, err := w.CreateHeader(header)
	if err != nil {
		return fmt.Errorf("creating zip entry: %w", err)
	}

	if _, err := io.Copy(writer, binary); err != nil {
		return fmt.Errorf("writing to zip: %w", err)
	}

	return nil
}
