package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeMain(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestResolveSourceDir(t *testing.T) {
	svc := t.TempDir()
	writeMain(t, filepath.Join(svc, "cmd", "http", "orders"))
	writeMain(t, filepath.Join(svc, "http", "createorder"))
	writeMain(t, filepath.Join(svc, "cmd", "plain", "worker"))
	if err := os.MkdirAll(filepath.Join(svc, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	writeMain(t, outside)
	if err := os.Symlink(outside, filepath.Join(svc, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(svc, "http", "createorder"), filepath.Join(svc, "alias")); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		funcKey   string
		sourceDir string
		want      string
		wantErr   string
	}{
		{name: "default layout", funcKey: "orders", want: filepath.Join(svc, "cmd", "http", "orders")},
		{name: "explicit inside cmd", funcKey: "other", sourceDir: "cmd/plain/worker", want: filepath.Join(svc, "cmd", "plain", "worker")},
		{name: "explicit outside cmd", funcKey: "createorder", sourceDir: "http/createorder", want: filepath.Join(svc, "http", "createorder")},
		{name: "directory name differs from the key", funcKey: "anything", sourceDir: "http/createorder", want: filepath.Join(svc, "http", "createorder")},
		{name: "symlink that stays inside the service", funcKey: "f", sourceDir: "alias", want: filepath.Join(svc, "alias")},
		{name: "default layout not found", funcKey: "createorder", wantErr: "needs `sourceDir`"},
		{name: "missing directory", funcKey: "f", sourceDir: "http/nope", wantErr: "does not exist"},
		{name: "no main.go", funcKey: "f", sourceDir: "empty", wantErr: "has no main.go"},
		{name: "parent segment", funcKey: "f", sourceDir: "../x", wantErr: "must not contain .."},
		{name: "parent segment in the middle", funcKey: "f", sourceDir: "http/../../x", wantErr: "must not contain .."},
		{name: "absolute", funcKey: "f", sourceDir: outside, wantErr: "must be relative"},
		{name: "trailing slash", funcKey: "f", sourceDir: "http/createorder/", wantErr: "must not end with /"},
		{name: "symlink that escapes the service", funcKey: "f", sourceDir: "linked", wantErr: "resolves outside the service directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveSourceDir(svc, tt.funcKey, tt.sourceDir)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("dir = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestParseReadsSourceDirAndResolveFunctionCarriesIt(t *testing.T) {
	data := []byte(`{"stage":"dev","name":"orders","alias":"live","functions":{"create":{"sourceDir":"http/create","events":[]},"plain":{"events":[]}}}`)
	s, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ResolveFunction("create")
	if err != nil {
		t.Fatal(err)
	}
	if got.SourceDir != "http/create" {
		t.Fatalf("SourceDir = %q", got.SourceDir)
	}
	plain, err := s.ResolveFunction("plain")
	if err != nil {
		t.Fatal(err)
	}
	if plain.SourceDir != "" {
		t.Fatalf("a function without sourceDir resolved %q", plain.SourceDir)
	}
}

func TestParseRejectsABadSourceDir(t *testing.T) {
	for _, dir := range []string{"../x", "/abs", "http/create/", " "} {
		data := []byte(`{"stage":"dev","name":"orders","alias":"live","functions":{"create":{"sourceDir":` + quote(dir) + `,"events":[]}}}`)
		if _, err := Parse(data); err == nil {
			t.Fatalf("sourceDir %q was accepted", dir)
		}
	}
}

func quote(s string) string { return `"` + s + `"` }

func TestSourceDirOfUsesThePKLValue(t *testing.T) {
	svc := t.TempDir()
	writeMain(t, filepath.Join(svc, "http", "create"))
	s := &ServiceConfig{Name: "orders", Stage: "dev", Alias: "live", Functions: map[string]FunctionConfig{
		"create": {SourceDir: "http/create"},
		"lost":   {},
	}}
	got, err := s.SourceDirOf(svc, "create")
	if err != nil || got != filepath.Join(svc, "http", "create") {
		t.Fatalf("dir = %q, err = %v", got, err)
	}
	if _, err := s.SourceDirOf(svc, "lost"); err == nil {
		t.Fatal("a function without sourceDir and outside cmd/ must fail")
	}
}

func TestValidateRejectsTwoFunctionsWithTheSameSourceDir(t *testing.T) {
	tests := []struct {
		name    string
		dirs    map[string]string
		wantErr string
	}{
		{name: "same sourceDir", dirs: map[string]string{"a": "http/orders", "b": "http/orders"}, wantErr: `functions "a" and "b" resolve to the same source directory "http/orders"`},
		{name: "spelled differently but cleaned the same", dirs: map[string]string{"a": "http/orders", "b": "http/./orders"}, wantErr: `functions "a" and "b" resolve to the same source directory "http/orders"`},
		{name: "double slash", dirs: map[string]string{"a": "http//orders", "b": "http/orders"}, wantErr: `functions "a" and "b" resolve to the same source directory "http/orders"`},
		{name: "different directories", dirs: map[string]string{"a": "http/orders", "b": "http/payments"}},
		{name: "functions without sourceDir do not collide here", dirs: map[string]string{"a": "", "b": ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &ServiceConfig{Name: "orders", Stage: "dev", Functions: map[string]FunctionConfig{}}
			for key, dir := range tt.dirs {
				s.Functions[key] = FunctionConfig{SourceDir: dir}
			}
			err := s.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestCheckSourceDirsRejectsTwoFunctionsInTheSameDirectory(t *testing.T) {
	svc := t.TempDir()
	writeMain(t, filepath.Join(svc, "cmd", "http", "orders"))
	writeMain(t, filepath.Join(svc, "cmd", "plain", "worker"))
	writeMain(t, filepath.Join(svc, "http", "create"))
	writeMain(t, filepath.Join(svc, "http", "update"))
	if err := os.Symlink(filepath.Join(svc, "http", "create"), filepath.Join(svc, "create-link")); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		functions map[string]FunctionConfig
		wantErr   string
	}{
		{
			name:      "valid, each function in its own directory",
			functions: map[string]FunctionConfig{"orders": {}, "create": {SourceDir: "http/create"}, "update": {SourceDir: "http/update"}},
		},
		{
			name:      "a symlink to the directory of another function",
			functions: map[string]FunctionConfig{"create": {SourceDir: "http/create"}, "createlink": {SourceDir: "create-link"}},
			wantErr:   `functions "create" and "createlink" resolve to the same source directory`,
		},
		{
			name:      "sourceDir pointing at the cmd directory of another function",
			functions: map[string]FunctionConfig{"orders": {}, "other": {SourceDir: "cmd/http/orders"}},
			wantErr:   `functions "orders" and "other" resolve to the same source directory`,
		},
		{
			name:      "a function whose default directory is the sourceDir of another",
			functions: map[string]FunctionConfig{"worker": {}, "moved": {SourceDir: "cmd/plain/worker"}},
			wantErr:   `functions "moved" and "worker" resolve to the same source directory`,
		},
		{
			name:      "a function whose directory cannot be resolved is left to the build",
			functions: map[string]FunctionConfig{"orders": {}, "lost": {}, "gone": {SourceDir: "http/gone"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &ServiceConfig{Name: "orders", Stage: "dev", Alias: "live", Functions: tt.functions}
			err := s.CheckSourceDirs(svc)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}
