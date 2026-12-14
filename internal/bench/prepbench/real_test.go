package prepbench

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
)

// zipAt writes bootstrap into a zip with deflate at level, like build.createZip (fixed=false) or like the
// output of pkgstore.Normalize (fixed=true: fixed mtime, mode 0755).
func zipAt(bin []byte, level int) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	zw.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) { return flate.NewWriter(w, level) })
	h := &zip.FileHeader{Name: "bootstrap", Method: zip.Deflate, Modified: time.Unix(1_700_000_000, 0)}
	h.SetMode(0o755)
	fw, _ := zw.CreateHeader(h)
	_, _ = fw.Write(bin)
	_ = zw.Close()
	return buf.Bytes()
}

// normalizeAt is pkgstore.Normalize with the level of the compressor as a parameter: it inflates the zip and
// deflates it again, one entry at a time, with a fixed mtime.
func normalizeAt(src []byte, level int) []byte {
	r, _ := zip.NewReader(bytes.NewReader(src), int64(len(src)))
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	zw.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) { return flate.NewWriter(w, level) })
	for _, f := range r.File {
		rc, _ := f.Open()
		h := &zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)}
		h.SetMode(0o755)
		fw, _ := zw.CreateHeader(h)
		_, _ = io.Copy(fw, rc)
		_ = rc.Close()
	}
	_ = zw.Close()
	return buf.Bytes()
}

func pick(root string, count int) []string {
	var all []string
	_ = filepath.WalkDir(filepath.Join(root, "projects/main-api/cmd"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == "main.go" {
			all = append(all, filepath.Dir(p))
		}
		return nil
	})
	sort.Strings(all)
	var out []string
	for i := 0; i < count; i++ {
		out = append(out, all[i*len(all)/count])
	}
	return out
}

type samples map[string][]time.Duration

func (s samples) add(k string, d time.Duration) { s[k] = append(s[k], d) }

func (s samples) line(t *testing.T, k string) {
	v := slices.Clone(s[k])
	slices.Sort(v)
	t.Logf("%-46s median=%7.3fs p90=%7.3fs (samples=%d)", k, v[len(v)/2].Seconds(), v[(len(v)*9+9)/10-1].Seconds(), len(v))
}

// TestBenchRealZip splits, per function and with real binaries of projects/main-api, the time of go build, of
// assembling the zip at several deflate levels, and of uploading it. MAINAPI is the root of the api repo,
// SAMPLE the number of functions (default 20).
func TestBenchRealZip(t *testing.T) {
	n := gate(t)
	root := os.Getenv("MAINAPI")
	if root == "" {
		t.Skip("MAINAPI not set")
	}
	count, _ := strconv.Atoi(os.Getenv("SAMPLE"))
	if count == 0 {
		count = 20
	}
	dirs := pick(root, count)
	out := t.TempDir()
	st := samples{}
	sizes := map[string][]int{}
	levels := []struct {
		name  string
		level int
	}{{"deflate 1", 1}, {"deflate default(6)", flate.DefaultCompression}, {"deflate 9", 9}}
	buildOnce := func(dir string, id int) []byte {
		bin := filepath.Join(out, "bootstrap")
		// -X on a variable that does not exist changes the link action ID without touching the code: every
		// build relinks, as after a change in shared code, and the Go build cache cannot answer for it.
		cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags", fmt.Sprintf("-s -w -X main.benchid=%d", id), "-o", bin, ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=arm64", "GOFLAGS=", "GOTOOLCHAIN=local")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v\n%s", dir, err, b)
		}
		data, _ := os.ReadFile(bin)
		return data
	}
	id := int(time.Now().Unix())
	for _, dir := range dirs {
		buildOnce(dir, id) // warm: compiles the packages of this function once, untimed
	}
	sock := newLatS3()
	for fi, dir := range dirs {
		var bin []byte
		for range n {
			id++
			st.add("1 go build (relink, packages cached)", timeIt(func() { bin = buildOnce(dir, id) }))
		}
		sizes["binary"] = append(sizes["binary"], len(bin))
		for _, lv := range levels {
			for range n {
				var a, b []byte
				ta := timeIt(func() { a = zipAt(bin, lv.level) })
				tb := timeIt(func() { b = normalizeAt(a, lv.level) })
				if lv.level == flate.DefaultCompression {
					var np []byte
					tn := timeIt(func() { np, _ = pkgstore.Normalize(a) })
					st.add("2b zip pkgstore.Normalize (raw copy) default", tn)
					if !bytes.Equal(np, b) {
						t.Errorf("%s: pkgstore.Normalize differs from inflate+deflate: %d vs %d bytes", dir, len(np), len(b))
					}
				}
				var sum [32]byte
				ts := timeIt(func() { sum = sha256.Sum256(b) })
				_ = sum
				st.add("2a zip createZip   "+lv.name, ta)
				st.add("2b zip Normalize   "+lv.name, tb)
				st.add("2c sha256          "+lv.name, ts)
				st.add("2  zip total today "+lv.name, ta+tb+ts)
				// one pass: the zip written directly in the normalized form, no second inflate and deflate
				var c []byte
				tc := timeIt(func() { c = zipAt(bin, lv.level) })
				st.add("2  zip one pass    "+lv.name, tc+ts)
				if len(c) != len(b) {
					t.Logf("note: one-pass size differs from normalized size at %s: %d vs %d", lv.name, len(c), len(b))
				}
				if _, ok := sizes[lv.name]; !ok || len(sizes[lv.name]) <= fi {
					sizes[lv.name] = append(sizes[lv.name], len(b))
				}
				st.add("3  upload PutObject "+lv.name, timeIt(func() {
					_, _ = sock.PutObject(context.Background(), &s3.PutObjectInput{Key: aws.String("k"), Body: bytes.NewReader(b)})
				}))
			}
		}
	}
	keys := make([]string, 0, len(st))
	for k := range st {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		st.line(t, k)
	}
	for _, k := range []string{"binary", "deflate 1", "deflate default(6)", "deflate 9"} {
		sum := 0
		for _, s := range sizes[k] {
			sum += s
		}
		t.Logf("size %-22s mean=%6.2f MB  x70 functions=%7.1f MB", k, float64(sum)/float64(len(sizes[k]))/1e6, float64(sum)/float64(len(sizes[k]))*70/1e6)
	}
}

// TestBenchRealPool runs the whole compile step of prepare (go build, zip, normalize, sha256) for SAMPLE real
// functions of projects/main-api with several pool sizes (4 is prepare.Run today). Each run relinks every function.
func TestBenchRealPool(t *testing.T) {
	n := gate(t)
	root := os.Getenv("MAINAPI")
	if root == "" {
		t.Skip("MAINAPI not set")
	}
	count, _ := strconv.Atoi(os.Getenv("SAMPLE"))
	if count == 0 {
		count = 70
	}
	dirs := pick(root, count)
	id := int(time.Now().Unix())
	var idMu sync.Mutex
	one := func(dir string, i int) {
		idMu.Lock()
		id++
		my := id
		idMu.Unlock()
		out := t.TempDir()
		bin := filepath.Join(out, "bootstrap")
		cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags", fmt.Sprintf("-s -w -X main.benchid=%d", my), "-o", bin, ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=arm64", "GOFLAGS=", "GOTOOLCHAIN=local")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("go build %s: %v\n%s", dir, err, b)
			return
		}
		data, _ := os.ReadFile(bin)
		_ = os.RemoveAll(out)
		z := normalizeAt(zipAt(data, flate.DefaultCompression), flate.DefaultCompression)
		_ = sha256.Sum256(z)
	}
	run := func(workers int) time.Duration {
		return timeIt(func() {
			var wg sync.WaitGroup
			sem := make(chan struct{}, workers)
			for i, d := range dirs {
				wg.Add(1)
				sem <- struct{}{}
				go func() {
					defer wg.Done()
					defer func() { <-sem }()
					one(d, i)
				}()
			}
			wg.Wait()
		})
	}
	run(8) // warm the packages of every function, untimed
	for _, w := range []int{4, 8, 10, 16} {
		var ds []time.Duration
		for range n {
			ds = append(ds, run(w))
		}
		report(t, fmt.Sprintf("compile step %d real fns, %d workers [NumCPU=%d]", count, w, runtime.NumCPU()), ds)
	}
}

// TestBenchNormalize compares pkgstore.Normalize (it copies the deflate stream) with what it did before (inflate
// and deflate again) on the zips of SAMPLE real functions, and checks that the bytes are the same.
func TestBenchNormalize(t *testing.T) {
	n := gate(t)
	root := os.Getenv("MAINAPI")
	if root == "" {
		t.Skip("MAINAPI not set")
	}
	count, _ := strconv.Atoi(os.Getenv("SAMPLE"))
	if count == 0 {
		count = 20
	}
	st := samples{}
	for _, dir := range pick(root, count) {
		out := t.TempDir()
		bin := filepath.Join(out, "bootstrap")
		cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags", "-s -w", "-o", bin, ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=arm64", "GOFLAGS=", "GOTOOLCHAIN=local")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v\n%s", dir, err, b)
		}
		data, _ := os.ReadFile(bin)
		z := zipAt(data, flate.DefaultCompression)
		for range n {
			var old, raw []byte
			st.add("Normalize before (inflate + deflate)", timeIt(func() { old = normalizeAt(z, flate.DefaultCompression) }))
			st.add("Normalize now (copy of the deflate stream)", timeIt(func() { raw, _ = pkgstore.Normalize(z) }))
			if !bytes.Equal(old, raw) {
				t.Errorf("%s: the bytes differ (%d vs %d)", dir, len(old), len(raw))
			}
		}
	}
	st.line(t, "Normalize before (inflate + deflate)")
	st.line(t, "Normalize now (copy of the deflate stream)")
}
