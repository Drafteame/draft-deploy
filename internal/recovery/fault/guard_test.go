package fault

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const envLiteral = "DRAFT_DEPLOY_FAULT_CUT"

// TestFaultEnvIsNotReadOutsideFaultinjectFiles walks every .go file of the
// module that is not guarded by the faultinject build tag and fails if any of
// them reads DRAFT_DEPLOY_FAULT_CUT through os.Getenv or os.LookupEnv (by
// literal or through the EnvCut constant). Defining the constant is allowed.
func TestFaultEnvIsNotReadOutsideFaultinjectFiles(t *testing.T) {
	t.Parallel()
	root := moduleRoot(t)
	fset := token.NewFileSet()

	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == ".git" || name == "node_modules" || name == ".devenv" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if hasFaultinjectTag(src) {
			return nil
		}
		f, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 || !isEnvRead(call.Fun) {
				return true
			}
			if refsFaultEnv(call.Args[0]) {
				t.Errorf("%s reads %s outside a faultinject-tagged file", fset.Position(call.Pos()), envLiteral)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

func hasFaultinjectTag(src []byte) bool {
	for _, line := range strings.Split(string(src), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "package ") {
			return false
		}
		if strings.HasPrefix(line, "//go:build") && strings.Contains(line, "faultinject") {
			return true
		}
	}
	return false
}

func isEnvRead(fun ast.Expr) bool {
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "os" && (sel.Sel.Name == "Getenv" || sel.Sel.Name == "LookupEnv")
}

func refsFaultEnv(arg ast.Expr) bool {
	switch a := arg.(type) {
	case *ast.BasicLit:
		v, err := strconv.Unquote(a.Value)
		return err == nil && v == envLiteral
	case *ast.SelectorExpr:
		return a.Sel.Name == "EnvCut"
	case *ast.Ident:
		return a.Name == "EnvCut"
	}
	return false
}
