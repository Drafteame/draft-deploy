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
		found = append(found, bareUses(rel, f)...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Fatalf("AWS clients must be built by internal/pkg/awsclient only (Lambda through the Limiter with retries, the rest with the tuned retryer); found:\n  %s", strings.Join(found, "\n  "))
	}
}

// bareUses lists the places of f that build an AWS client or load an aws.Config on their own. It looks at every
// selector, not only at calls: `mk := s3.NewFromConfig` (a method value) and a dot import of a service package
// would otherwise get past the guard.
func bareUses(rel string, f *ast.File) []string {
	var found []string
	pkgOf := map[string]string{} // local name -> import path
	for _, imp := range f.Imports {
		p := strings.Trim(imp.Path.Value, `"`)
		name := p[strings.LastIndex(p, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if name == "." && strings.HasPrefix(p, sdkService) {
			found = append(found, rel+": dot import of "+p)
		}
		pkgOf[name] = p
	}
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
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
	return found
}

// The guard has to fail on a bare client, in whatever shape it is written.
func TestGuardCatchesEveryShapeOfBareClient(t *testing.T) {
	for name, src := range map[string]string{
		"call":         `package p; import "github.com/aws/aws-sdk-go-v2/service/lambda"; var _ = lambda.NewFromConfig`,
		"call of New":  `package p; import "github.com/aws/aws-sdk-go-v2/service/sqs"; var _ = sqs.New(sqs.Options{})`,
		"alias":        `package p; import l "github.com/aws/aws-sdk-go-v2/service/lambda"; var _ = l.NewFromConfig(nil)`,
		"method value": `package p; import "github.com/aws/aws-sdk-go-v2/service/s3"; var mk = s3.NewFromConfig`,
		"dot import":   `package p; import . "github.com/aws/aws-sdk-go-v2/service/s3"; var c = New(Options{})`,
		"load config":  `package p; import "github.com/aws/aws-sdk-go-v2/config"; var _, _ = config.LoadDefaultConfig(nil)`,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "x.go", src, 0)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := bareUses("internal/x/x.go", f); len(got) == 0 {
			t.Errorf("%s: the guard let a bare client through", name)
		}
	}
	f, _ := parser.ParseFile(token.NewFileSet(), "x.go", `package p; import "github.com/aws/aws-sdk-go-v2/service/s3"; var _ s3.Options; var _ = s3.ErrNotThere`, 0)
	if got := bareUses("internal/x/x.go", f); len(got) != 0 {
		t.Errorf("the guard flagged something that is not a constructor: %v", got)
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
