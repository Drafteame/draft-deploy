package awsclient_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

const sdkService = "github.com/aws/aws-sdk-go-v2/service/"

// Only awsclient builds AWS clients (and the real-AWS parity harness, which has to build its own with
// fault injection). Everything else gets its client from here, so that every Lambda call goes through the
// Limiter with its retries and every other service has the tuned retryer.
var allowedDirs = []string{
	"internal/pkg/awsclient",
	"internal/recovery/testkit/parity",
}

// TestNoBareClientConstructors fails when a non-test Go file outside the factory calls the constructor of an
// AWS SDK service client (pkg.NewFromConfig or pkg.New of github.com/aws/aws-sdk-go-v2/service/...), or loads
// an aws.Config of its own (config.LoadDefaultConfig; internal/pkg/aws.LoadConfig is the one place).
func TestNoBareClientConstructors(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == ".git" || n == "vendor" || n == "node_modules" {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		for _, a := range allowedDirs {
			if strings.HasPrefix(rel, a+"/") {
				return nil
			}
		}
		f, perr := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if perr != nil {
			return perr
		}
		pkgOf := map[string]string{} // local name -> import path
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			name := p[strings.LastIndex(p, "/")+1:]
			if imp.Name != nil {
				name = imp.Name.Name
			}
			pkgOf[name] = p
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			id, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			p := pkgOf[id.Name]
			switch {
			case strings.HasPrefix(p, sdkService) && (sel.Sel.Name == "NewFromConfig" || sel.Sel.Name == "New"):
				found = append(found, rel+": "+id.Name+"."+sel.Sel.Name)
			case p == "github.com/aws/aws-sdk-go-v2/config" && sel.Sel.Name == "LoadDefaultConfig" && rel != "internal/pkg/aws/config.go":
				found = append(found, rel+": config.LoadDefaultConfig")
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Fatalf("AWS clients must be built by internal/pkg/awsclient only (Lambda through the Limiter with retries, the rest with the tuned retryer); found:\n  %s", strings.Join(found, "\n  "))
	}
}

// The AST walk has to find something: a guard that scans nothing guards nothing.
func TestGuardScansTheRepository(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	n := 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			n++
		}
		return nil
	})
	if n < 200 {
		t.Fatalf("scanned %d Go files, the walk root is wrong", n)
	}
}
