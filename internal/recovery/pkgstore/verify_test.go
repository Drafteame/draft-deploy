package pkgstore_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
)

// vfake is a versioned in-memory bucket: every put creates a new version and
// reads return the current one with its VersionId and ContentLength.
type vfake struct {
	mu     sync.Mutex
	objs   map[string][]byte
	vers   map[string]string
	n      int
	getErr func(key string) error
	cl     map[string]int64 // ContentLength override
	trunc  map[string]bool  // body fails midway with ErrUnexpectedEOF
}

func newVFake() *vfake {
	return &vfake{objs: map[string][]byte{}, vers: map[string]string{}, cl: map[string]int64{}, trunc: map[string]bool{}}
}

type iotestErr struct{}

func (iotestErr) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func (f *vfake) put(key string, data []byte) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	f.objs[key] = data
	f.vers[key] = fmt.Sprintf("v%d", f.n)
	return f.vers[key]
}

func (f *vfake) del(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objs, key)
}

func (f *vfake) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	data, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	return &s3.PutObjectOutput{VersionId: aws.String(f.put(*in.Key, data))}, nil
}

func (f *vfake) GetObject(ctx context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.getErr != nil {
		if err := f.getErr(*in.Key); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	b, ok := f.objs[*in.Key]
	v := f.vers[*in.Key]
	f.mu.Unlock()
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey", Message: "missing"}
	}
	n := int64(len(b))
	if o, ok := f.cl[*in.Key]; ok {
		n = o
	}
	var body io.Reader = bytes.NewReader(b)
	if f.trunc[*in.Key] {
		body = io.MultiReader(bytes.NewReader(b[:len(b)/2]), iotestErr{})
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(body), VersionId: aws.String(v), ContentLength: aws.Int64(n)}, nil
}

func (f *vfake) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return nil, errors.New("not used")
}

type pkg struct {
	f    *vfake
	st   *pkgstore.Store
	m    model.Manifest
	zips map[string][]byte
}

// newPkg uploads a valid two-function package.
func newPkg(t *testing.T) *pkg {
	t.Helper()
	f := newVFake()
	zips := map[string][]byte{"a": []byte("zip-a"), "b": []byte("zip-b")}
	m := model.Manifest{Version: model.ManifestVersion, Service: "svc", Stage: "dev", Account: "1", Region: "r",
		Functions: map[string]model.ManifestFunction{}}
	for k, z := range zips {
		m.Functions[k] = model.ManifestFunction{Name: "svc-dev-" + k, ZipSHA256: pkgstore.SHA256Hex(z)}
	}
	return finish(t, f, m, zips)
}

// finish computes the hash, fills ZipKeys (unless preset) and uploads.
func finish(t *testing.T, f *vfake, m model.Manifest, zips map[string][]byte) *pkg {
	t.Helper()
	h, err := pkgstore.ComputeHash(m)
	if err != nil {
		t.Fatal(err)
	}
	m.Hash = h
	for k, fn := range m.Functions {
		if fn.ZipKey == "" {
			fn.ZipKey = pkgstore.ZipKey(m.Service, m.Stage, h, k)
		}
		m.Functions[k] = fn
	}
	st := pkgstore.New(f, "bucket")
	if _, err := st.Upload(t.Context(), m, zips); err != nil {
		t.Fatal(err)
	}
	return &pkg{f: f, st: st, m: m, zips: zips}
}

func (p *pkg) verify(ctx context.Context, opts ...pkgstore.VerifyOption) (*pkgstore.VerifiedPackage, error) {
	return p.st.Verify(ctx, p.m.Service, p.m.Stage, p.m.Account, p.m.Region, p.m.Hash, opts...)
}

func TestVerifyIntactPackageReturnsVersionIDs(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	v, err := p.verify(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if v.ManifestVersionID == "" || v.Manifest.Hash != p.m.Hash || len(v.Zips) != 2 {
		t.Fatalf("%+v", v)
	}
	for k, z := range v.Zips {
		if z.VersionID != p.f.vers[p.m.Functions[k].ZipKey] || z.Key != p.m.Functions[k].ZipKey || z.SHA256 != p.m.Functions[k].ZipSHA256 {
			t.Fatalf("%s: %+v", k, z)
		}
	}
}

func TestTamperedPackageIsRejected(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	p.f.put(p.m.Functions["a"].ZipKey, []byte("evil-zip-a"))
	if _, err := p.verify(t.Context()); !errors.Is(err, pkgstore.ErrZipTampered) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyRejectsZipOfDifferentSize(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	p.f.put(p.m.Functions["b"].ZipKey, append(p.zips["b"], 0))
	if _, err := p.verify(t.Context()); !errors.Is(err, pkgstore.ErrZipTampered) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyRejectsMissingZip(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	p.f.del(p.m.Functions["a"].ZipKey)
	if _, err := p.verify(t.Context()); !errors.Is(err, pkgstore.ErrZipMissing) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyMissingManifestIsIncomplete(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	p.f.del(pkgstore.ManifestKey(p.m.Service, p.m.Stage, p.m.Hash))
	if _, err := p.verify(t.Context()); !errors.Is(err, pkgstore.ErrPackageIncomplete) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyRejectsTamperedManifest(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	m := p.m
	fn := m.Functions["a"]
	fn.Name = "svc-dev-evil" // content changed, Hash field left as is
	m.Functions["a"] = fn
	body, _ := json.Marshal(m)
	p.f.put(pkgstore.ManifestKey(m.Service, m.Stage, m.Hash), body)
	if _, err := p.verify(t.Context()); !errors.Is(err, pkgstore.ErrManifestTampered) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyRejectsManifestNotJSON(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	p.f.put(pkgstore.ManifestKey(p.m.Service, p.m.Stage, p.m.Hash), []byte("{nope"))
	if _, err := p.verify(t.Context()); !errors.Is(err, pkgstore.ErrManifestTampered) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyRejectsZipKeyOutsidePrefix(t *testing.T) {
	t.Parallel()
	cases := map[string]func(prefix string) string{
		"other service":  func(string) string { return "packages/other/dev/" + strings.Repeat("0", 64) + "/a.zip" },
		"dotdot":         func(p string) string { return p + "/../../other/a.zip" },
		"absolute":       func(p string) string { return "/" + p + "/a.zip" },
		"nested":         func(p string) string { return p + "/sub/a.zip" },
		"manifest":       func(p string) string { return p + "/" + pkgstore.ManifestFile },
		"empty":          func(string) string { return "" },
		"prefix sibling": func(p string) string { return p + "x/a.zip" },
	}
	for name, mk := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newVFake()
			zip := []byte("z")
			m := model.Manifest{Version: model.ManifestVersion, Service: "svc", Stage: "dev", Account: "1", Region: "r",
				Functions: map[string]model.ManifestFunction{"a": {Name: "n", ZipSHA256: pkgstore.SHA256Hex(zip)}}}
			h, _ := pkgstore.ComputeHash(m)
			fn := m.Functions["a"]
			fn.ZipKey = mk(pkgstore.Prefix("svc", "dev", h))
			if name == "empty" {
				fn.ZipKey = ""
			}
			m.Functions["a"] = fn
			m.Hash = h
			// write the manifest directly: Upload would also write the evil key.
			body, _ := json.Marshal(m)
			f.put(pkgstore.ManifestKey("svc", "dev", h), body)
			if fn.ZipKey != "" && name != "manifest" {
				f.put(fn.ZipKey, zip)
			}
			_, err := pkgstore.New(f, "b").Verify(t.Context(), "svc", "dev", "1", "r", h)
			if !errors.Is(err, pkgstore.ErrZipKeyOutsidePrefix) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestVerifyS3ErrorIsNotClassifiedAsMissing(t *testing.T) {
	t.Parallel()
	for _, onManifest := range []bool{true, false} {
		p := newPkg(t)
		boom := &smithy.GenericAPIError{Code: "AccessDenied", Message: "no"}
		p.f.getErr = func(key string) error {
			if strings.HasSuffix(key, pkgstore.ManifestFile) == onManifest {
				return boom
			}
			return nil
		}
		_, err := p.verify(t.Context())
		if !errors.Is(err, boom) && !strings.Contains(fmt.Sprint(err), "AccessDenied") {
			t.Fatalf("got %v", err)
		}
		if errors.Is(err, pkgstore.ErrPackageIncomplete) || errors.Is(err, pkgstore.ErrZipMissing) || errors.Is(err, pkgstore.ErrZipTampered) {
			t.Fatalf("S3 error must not be typed as package state: %v", err)
		}
	}
}

func TestVerifyCancelledContext(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := p.verify(ctx)
	if !errors.Is(err, context.Canceled) || errors.Is(err, pkgstore.ErrZipTampered) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyRejectsHugeManifest(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	p.f.put(pkgstore.ManifestKey(p.m.Service, p.m.Stage, p.m.Hash), bytes.Repeat([]byte(" "), pkgstore.MaxManifestBytes+1))
	if _, err := p.verify(t.Context()); !errors.Is(err, pkgstore.ErrManifestTampered) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyRejectsTooManyFunctions(t *testing.T) {
	t.Parallel()
	f := newVFake()
	m := model.Manifest{Version: model.ManifestVersion, Service: "svc", Stage: "dev", Account: "1", Region: "r", Functions: map[string]model.ManifestFunction{}}
	for i := range pkgstore.MaxFunctions + 1 {
		m.Functions[fmt.Sprint("f", i)] = model.ManifestFunction{Name: "n", ZipSHA256: "x"}
	}
	h, _ := pkgstore.ComputeHash(m)
	m.Hash = h
	body, _ := json.Marshal(m)
	f.put(pkgstore.ManifestKey("svc", "dev", h), body)
	if _, err := pkgstore.New(f, "b").Verify(t.Context(), "svc", "dev", "1", "r", h); !errors.Is(err, pkgstore.ErrManifestTampered) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyRejectsUnversionedBucket(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	p.f.vers[p.m.Functions["a"].ZipKey] = ""
	if _, err := p.verify(t.Context()); !errors.Is(err, pkgstore.ErrVersionIDMissing) {
		t.Fatalf("got %v", err)
	}
}

func TestVerifyRejectsBadIdentifiers(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	for _, c := range [][3]string{
		{"svc/../x", "dev", p.m.Hash}, {"svc", "", p.m.Hash}, {"svc", "dev", "../" + p.m.Hash}, {"svc", "dev", "abc"},
	} {
		if _, err := p.st.Verify(t.Context(), c[0], c[1], "1", "r", c[2]); err == nil {
			t.Fatalf("%v accepted", c)
		}
	}
}

func TestVerifyRejectsManifestOfOtherPackage(t *testing.T) {
	t.Parallel()
	a := newPkg(t)
	// same bucket, a different package (service) whose valid manifest is planted under a's prefix.
	b := finishOther(t, a.f)
	body, _ := json.Marshal(b.m)
	a.f.put(pkgstore.ManifestKey(a.m.Service, a.m.Stage, a.m.Hash), body)
	if _, err := a.verify(t.Context()); !errors.Is(err, pkgstore.ErrManifestTampered) {
		t.Fatalf("got %v", err)
	}
}

func finishOther(t *testing.T, f *vfake) *pkg {
	t.Helper()
	z := []byte("other")
	m := model.Manifest{Version: model.ManifestVersion, Service: "other", Stage: "dev",
		Functions: map[string]model.ManifestFunction{"a": {Name: "o", ZipSHA256: pkgstore.SHA256Hex(z)}}}
	return finish(t, f, m, map[string][]byte{"a": z})
}

func TestVerifyDoesNotCompile(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	var scan func(dir string)
	scan = func(dir string) {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no go files in %s: %v", dir, err)
		}
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range f.Imports {
				p := strings.Trim(imp.Path.Value, `"`)
				if strings.HasSuffix(p, "internal/pkg/build") || strings.Contains(p, "internal/pkg/build/") || p == "os/exec" {
					t.Errorf("%s imports %s: the package must not compile or run tools", name, p)
				}
				if strings.HasSuffix(p, "recovery/pkgstore/s3fake") && !seen["s3fake"] {
					seen["s3fake"] = true
					scan("s3fake")
				}
			}
		}
	}
	scan(".")
}

func TestVerifyRejectsOtherAccountOrRegion(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	for _, c := range [][2]string{{"2", "r"}, {"1", "other"}} {
		_, err := p.st.Verify(t.Context(), "svc", "dev", c[0], c[1], p.m.Hash)
		if !errors.Is(err, pkgstore.ErrManifestIdentity) {
			t.Fatalf("%v: got %v", c, err)
		}
	}
	for _, c := range [][2]string{{"", "r"}, {"1", ""}, {"", ""}} {
		_, err := p.st.Verify(t.Context(), "svc", "dev", c[0], c[1], p.m.Hash)
		if err == nil || errors.Is(err, pkgstore.ErrManifestIdentity) || errors.Is(err, pkgstore.ErrManifestTampered) {
			t.Fatalf("%v: empty expectation must be an input error, got %v", c, err)
		}
	}
}

func TestVerifyZipSizeCap(t *testing.T) {
	t.Parallel()
	t.Run("over cap by ContentLength reads nothing", func(t *testing.T) {
		t.Parallel()
		p := newPkg(t)
		for _, fn := range p.m.Functions {
			p.f.cl[fn.ZipKey] = 1 << 40
		}
		p.f.trunc[p.m.Functions["a"].ZipKey] = true // would be a read error if body were read
		if _, err := p.verify(t.Context(), pkgstore.WithMaxZipBytes(5)); !errors.Is(err, pkgstore.ErrZipTooLarge) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("over cap by read with lying ContentLength", func(t *testing.T) {
		t.Parallel()
		p := newPkg(t)
		for _, fn := range p.m.Functions {
			p.f.cl[fn.ZipKey] = 1
		}
		if _, err := p.verify(t.Context(), pkgstore.WithMaxZipBytes(4)); !errors.Is(err, pkgstore.ErrZipTooLarge) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("exactly at cap is accepted", func(t *testing.T) {
		t.Parallel()
		p := newPkg(t) // zips are 5 bytes
		if _, err := p.verify(t.Context(), pkgstore.WithMaxZipBytes(5)); err != nil {
			t.Fatal(err)
		}
	})
}

func TestVerifyTruncatedBodyIsNotTampering(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	p.f.trunc[p.m.Functions["a"].ZipKey] = true
	_, err := p.verify(t.Context())
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("got %v", err)
	}
	if errors.Is(err, pkgstore.ErrZipTampered) || errors.Is(err, pkgstore.ErrZipMissing) {
		t.Fatalf("transient read failure typed as package state: %v", err)
	}
}

func TestVerifyShortBodyWithWrongShaIsTampered(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	p.f.put(p.m.Functions["a"].ZipKey, []byte("zip")) // clean EOF, fewer bytes, wrong sha
	if _, err := p.verify(t.Context()); !errors.Is(err, pkgstore.ErrZipTampered) {
		t.Fatalf("got %v", err)
	}
}

// A ContentLength header that disagrees with a body that ended cleanly is not
// evidence by itself: the sha256 of the bytes read is authoritative.
func TestVerifyInconsistentContentLengthWithCorrectShaPasses(t *testing.T) {
	t.Parallel()
	p := newPkg(t)
	p.f.cl[p.m.Functions["a"].ZipKey] = 3
	if _, err := p.verify(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyRejectsASkippedFunctionThatIsAlsoInThePackage(t *testing.T) {
	t.Parallel()
	f := newVFake()
	m := model.Manifest{Version: model.ManifestVersion, Service: "svc", Stage: "dev", Account: "1", Region: "r",
		Skipped: []string{"a"}, Functions: map[string]model.ManifestFunction{"a": {Name: "n", ZipSHA256: "x"}}}
	h, _ := pkgstore.ComputeHash(m)
	m.Hash = h
	body, _ := json.Marshal(m)
	f.put(pkgstore.ManifestKey("svc", "dev", h), body)
	if _, err := pkgstore.New(f, "b").Verify(t.Context(), "svc", "dev", "1", "r", h); !errors.Is(err, pkgstore.ErrManifestTampered) {
		t.Fatalf("got %v", err)
	}
}
