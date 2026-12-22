package build

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeModule creates a module with two main packages (a/ and b/) and a third
// one named a too, under another directory, to exercise the base-name check.
func writeModule(t *testing.T) (root string, pkgs map[string]string) {
	t.Helper()
	root = t.TempDir()
	files := map[string]string{
		"go.mod":      "module example.com/batchtest\n\ngo 1.26\n",
		"a/main.go":   "package main\n\nfunc main() { println(\"a\") }\n",
		"b/main.go":   "package main\n\nfunc main() { println(\"bbbb\") }\n",
		"x/a/main.go": "package main\n\nfunc main() { println(\"xa\") }\n",
	}
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pkgs = map[string]string{
		"a": filepath.Join(root, "a"),
		"b": filepath.Join(root, "b"),
		"x": filepath.Join(root, "x", "a"),
	}
	return root, pkgs
}

// bootstrapOf returns the bootstrap entry of a ZIP.
func bootstrapOf(t *testing.T, raw []byte) []byte {
	t.Helper()
	r, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.File) != 1 || r.File[0].Name != "bootstrap" {
		t.Fatalf("zip has entries %v, want one bootstrap", r.File)
	}
	rc, err := r.File[0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestBatchBinariesEqualSingleBuilds checks the bytes of each function: one go
// build per package and one go build for the batch must give the same binary.
func TestBatchBinariesEqualSingleBuilds(t *testing.T) {
	root, pkgs := writeModule(t)
	ctx := context.Background()
	dirs := []string{pkgs["a"], pkgs["b"]}

	got, err := BatchAndPackage(ctx, root, dirs, "", "arm64")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		zp, err := New(d, "", "arm64").BuildAndPackage(ctx)
		if err != nil {
			t.Fatal(err)
		}
		single, err := os.ReadFile(zp)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(bootstrapOf(t, single), bootstrapOf(t, got[d])) {
			t.Errorf("%s: batch binary differs from the single build", d)
		}
	}
}

// TestCompileBatchRefusesSameBaseName: two packages named a would write the same binary.
func TestCompileBatchRefusesSameBaseName(t *testing.T) {
	root, pkgs := writeModule(t)
	_, err := CompileBatch(context.Background(), root, []string{pkgs["a"], pkgs["x"]}, "", "arm64", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), `"a"`) {
		t.Fatalf("err = %v, want a base-name collision", err)
	}
}
