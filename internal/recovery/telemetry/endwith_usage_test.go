package telemetry_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// badEndWith returns the positions of `defer telemetry.EndWith(...)` (or
// `defer EndWith(...)`) that lack the final call: it compiles, defers only the
// construction of the closure and never ends the span.
func badEndWith(fset *token.FileSet, file *ast.File) []token.Position {
	var out []token.Position
	ast.Inspect(file, func(n ast.Node) bool {
		d, ok := n.(*ast.DeferStmt)
		if !ok {
			return true
		}
		name := ""
		switch f := d.Call.Fun.(type) {
		case *ast.SelectorExpr:
			name = f.Sel.Name
		case *ast.Ident:
			name = f.Name
		}
		if name == "EndWith" {
			out = append(out, fset.Position(d.Pos()))
		}
		return true
	})
	return out
}

func TestBadEndWithDetectorWorks(t *testing.T) {
	t.Parallel()
	check := func(src string) int {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "x.go", "package x\n"+src, 0)
		if err != nil {
			t.Fatal(err)
		}
		return len(badEndWith(fset, f))
	}
	if check("func f() { defer telemetry.EndWith(end, &err) }") != 1 || check("func f() { defer EndWith(end, &err) }") != 1 {
		t.Fatal("the missing call must be detected")
	}
	if check("func f() { defer telemetry.EndWith(end, &err)() }") != 0 {
		t.Fatal("the correct form must pass")
	}
}

// Every task shares this repo: nobody can commit the anti-pattern.
func TestNoDeferEndWithWithoutCall(t *testing.T) {
	t.Parallel()
	root := ".."
	files := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		files++
		fset := token.NewFileSet()
		f, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return perr
		}
		for _, pos := range badEndWith(fset, f) {
			t.Errorf("%s: `defer EndWith(end, &err)` needs the final (): defer telemetry.EndWith(end, &err)()", pos)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 10 {
		t.Fatalf("only %d files scanned: wrong root?", files)
	}
}
