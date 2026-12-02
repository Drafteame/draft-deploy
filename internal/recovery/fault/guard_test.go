package fault

import (
	"go/ast"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const envLiteral = "DRAFT_DEPLOY_FAULT_CUT"

// The guardrail protects against slips, not against adversaries. It is a
// syntactic check with explicit limits:
//   - covered: os.Getenv, os.LookupEnv, syscall.Getenv (name given as the
//     literal, a concatenation of literals, EnvCut, or a file-local string
//     const that evaluates to the literal), and any use of os.Environ or
//     syscall.Environ (enumerating the environment is forbidden in untagged code);
//   - exempt: files whose build constraint (//go:build or legacy // +build)
//     can only hold when the faultinject tag is set;
//   - NOT covered: os.Environ/syscall.Environ (legitimately used to pass the
//     environment to child processes), names built at run time, consts from other files or
//     packages, os.ExpandEnv/Expand, cgo, reading /proc, reflection.
var envFuncs = map[string][]string{
	"os":      {"Getenv", "LookupEnv"},
	"syscall": {"Getenv"},
}

// TestFaultEnvIsNotReadOutsideFaultinjectFiles walks every .go file of the
// module that is not exempt by the faultinject build tag and fails if any of
// them reads DRAFT_DEPLOY_FAULT_CUT. Defining the constant is allowed.
func TestFaultEnvIsNotReadOutsideFaultinjectFiles(t *testing.T) {
	t.Parallel()
	root := moduleRoot(t)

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
		findings, err := scan(path, src)
		if err != nil {
			return err
		}
		for _, f := range findings {
			t.Errorf("%s: %s outside a faultinject-only file", f, envLiteral)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestGuardClassifiesSources exercises the guardrail itself on in-memory sources.
func TestGuardClassifiesSources(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		src  string
		want int // number of findings
	}{
		{"no tag, Getenv literal", "package x\nimport \"os\"\nvar _ = os.Getenv(\"DRAFT_DEPLOY_FAULT_CUT\")\n", 1},
		{"not faultinject, Getenv", "//go:build !faultinject\n\npackage x\nimport \"os\"\nvar _ = os.Getenv(\"DRAFT_DEPLOY_FAULT_CUT\")\n", 1},
		{"faultinject only, Getenv", "//go:build faultinject\n\npackage x\nimport \"os\"\nvar _ = os.Getenv(\"DRAFT_DEPLOY_FAULT_CUT\")\n", 0},
		{"faultinject and linux, Getenv", "//go:build faultinject && linux\n\npackage x\nimport \"os\"\nvar _ = os.Getenv(\"DRAFT_DEPLOY_FAULT_CUT\")\n", 0},
		{"faultinject or linux, Getenv", "//go:build faultinject || linux\n\npackage x\nimport \"os\"\nvar _ = os.Getenv(\"DRAFT_DEPLOY_FAULT_CUT\")\n", 1},
		{"legacy plus build faultinject", "// +build faultinject\n\npackage x\nimport \"os\"\nvar _ = os.Getenv(\"DRAFT_DEPLOY_FAULT_CUT\")\n", 0},
		{"legacy plus build !faultinject", "// +build !faultinject\n\npackage x\nimport \"os\"\nvar _ = os.Getenv(\"DRAFT_DEPLOY_FAULT_CUT\")\n", 1},
		{"LookupEnv via EnvCut", "package x\nimport \"os\"\nvar _, _ = os.LookupEnv(EnvCut)\n", 1},
		{"syscall.Getenv", "package x\nimport \"syscall\"\nvar _, _ = syscall.Getenv(\"DRAFT_DEPLOY_FAULT_CUT\")\n", 1},
		{"concatenated literals", "package x\nimport \"os\"\nvar _ = os.Getenv(\"DRAFT_DEPLOY_\" + \"FAULT_CUT\")\n", 1},
		{"local const", "package x\nimport \"os\"\nconst n = \"DRAFT_DEPLOY_FAULT_CUT\"\nvar _ = os.Getenv(n)\n", 1},
		{"os.Environ is not covered", "package x\nimport \"os\"\nvar _ = os.Environ()\n", 0},
		{"other variable", "package x\nimport \"os\"\nvar _ = os.Getenv(\"HOME\")\n", 0},
		{"constant definition only", "package x\nconst EnvCut = \"DRAFT_DEPLOY_FAULT_CUT\"\n", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := scan("x.go", []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != tc.want {
				t.Fatalf("findings = %v, want %d", got, tc.want)
			}
		})
	}
}

// scan returns the positions of forbidden environment reads in src, or nothing
// when the file is exempt.
func scan(path string, src []byte) ([]string, error) {
	if exempt(src) {
		return nil, nil
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, src, 0)
	if err != nil {
		return nil, err
	}
	consts := localStringConsts(f)
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		pkg, fn, ok := selector(call.Fun)
		if !ok || !slices.Contains(envFuncs[pkg], fn) {
			return true
		}
		if len(call.Args) > 0 && namesFaultEnv(call.Args[0], consts) {
			out = append(out, fset.Position(call.Pos()).String()+" "+pkg+"."+fn)
		}
		return true
	})
	return out, nil
}

// exempt reports whether the file's build constraint holds only when the
// faultinject tag is set: it is evaluated with faultinject=true and, to rule
// out "faultinject || other", also with faultinject=false.
func exempt(src []byte) bool {
	for _, line := range strings.Split(string(src), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "package ") {
			return false
		}
		if !constraint.IsGoBuild(line) && !constraint.IsPlusBuild(line) {
			continue
		}
		expr, err := constraint.Parse(line)
		if err != nil {
			continue
		}
		// Other tags (linux, ...) are assumed satisfied so that only the
		// faultinject tag decides.
		on := expr.Eval(func(string) bool { return true })
		off := expr.Eval(func(tag string) bool { return tag != "faultinject" })
		if on && !off {
			return true
		}
	}
	return false
}

func selector(fun ast.Expr) (pkg, name string, ok bool) {
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return "", "", false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok {
		return "", "", false
	}
	return id.Name, sel.Sel.Name, true
}

func localStringConsts(f *ast.File) map[string]string {
	m := map[string]string{}
	ast.Inspect(f, func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok || len(vs.Names) != len(vs.Values) {
			return true
		}
		for i, name := range vs.Names {
			if v, ok := evalString(vs.Values[i], nil); ok {
				m[name.Name] = v
			}
		}
		return true
	})
	return m
}

func evalString(e ast.Expr, consts map[string]string) (string, bool) {
	switch x := e.(type) {
	case *ast.BasicLit:
		if x.Kind != token.STRING {
			return "", false
		}
		v, err := strconv.Unquote(x.Value)
		return v, err == nil
	case *ast.BinaryExpr:
		if x.Op != token.ADD {
			return "", false
		}
		l, ok1 := evalString(x.X, consts)
		r, ok2 := evalString(x.Y, consts)
		return l + r, ok1 && ok2
	case *ast.ParenExpr:
		return evalString(x.X, consts)
	case *ast.Ident:
		v, ok := consts[x.Name]
		return v, ok
	}
	return "", false
}

func namesFaultEnv(arg ast.Expr, consts map[string]string) bool {
	if sel, ok := arg.(*ast.SelectorExpr); ok && sel.Sel.Name == "EnvCut" {
		return true
	}
	if id, ok := arg.(*ast.Ident); ok && id.Name == "EnvCut" {
		return true
	}
	v, ok := evalString(arg, consts)
	return ok && v == envLiteral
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
