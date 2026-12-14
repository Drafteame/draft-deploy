// Package prepbench measures the phases of a 70-function deploy that run before the first
// Lambda write (preflight, compile, upload, package verify) against fakes with realistic
// latency. Everything is gated by BENCH_PREPARE=1; BENCH_N is the number of runs (default 5).
//
//	BENCH_PREPARE=1 SCALEMOD=<dir of the 70-function module> go test ./internal/bench/prepbench -run <Test> -v
package prepbench

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/Drafteame/draft-deploy/internal/actions/prepare"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/pkg/build"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

const nFuncs = 70

func gate(t *testing.T) int {
	if os.Getenv("BENCH_PREPARE") == "" {
		t.Skip("BENCH_PREPARE not set")
	}
	n, _ := strconv.Atoi(os.Getenv("BENCH_N"))
	return max(n, 5)
}

func report(t *testing.T, label string, ds []time.Duration) {
	slices.Sort(ds)
	t.Logf("%-52s median=%6.2fs p90=%6.2fs (n=%d)", label, ds[len(ds)/2].Seconds(), ds[(len(ds)*9+9)/10-1].Seconds(), len(ds))
}

func timeIt(f func()) time.Duration { s := time.Now(); f(); return time.Since(s) }

// ---- preflight -------------------------------------------------------------------------------------------

// latLambda answers GetFunction and GetAlias after a fixed latency (86 ms: 210 serial calls took 18 s in CI).
type latLambda struct {
	ratelimit.Full
	lat time.Duration
}

func (l latLambda) GetFunction(_ context.Context, in *lambda.GetFunctionInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	time.Sleep(l.lat)
	return &lambda.GetFunctionOutput{Configuration: &types.FunctionConfiguration{FunctionName: in.FunctionName, Role: aws.String("arn:role")}}, nil
}

func (l latLambda) GetAlias(_ context.Context, in *lambda.GetAliasInput, _ ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	time.Sleep(l.lat)
	return &lambda.GetAliasOutput{Name: in.Name, FunctionVersion: aws.String("3")}, nil
}

// preflight reads every function with ObserveRole through the real limiter of a dev release, workers at a time
// (1 is the loop of deploy.go today).
func preflight(t *testing.T, workers int) time.Duration {
	lim, err := ratelimit.New(ratelimit.ForParallelDeploys(1))
	if err != nil {
		t.Fatal(err)
	}
	d := deployer.NewWithLambda(aws.Config{}, ratelimit.Wrap(lim, latLambda{lat: 86 * time.Millisecond}))
	return timeIt(func() {
		var wg sync.WaitGroup
		sem := make(chan struct{}, workers)
		for i := range nFuncs {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				if _, err := d.ObserveRole(context.Background(), fmt.Sprintf("svc-dev-fn%02d", i), "live"); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
	})
}

func TestBenchPreflight(t *testing.T) {
	n := gate(t)
	for _, w := range []int{1, 4, 10, 16} {
		var ds []time.Duration
		for range n {
			ds = append(ds, preflight(t, w))
		}
		report(t, fmt.Sprintf("preflight 70 fns, %d workers, limiter dev", w), ds)
	}
}

// ---- compile ---------------------------------------------------------------------------------------------

// compile builds the 70 functions with the real go build of draft-deploy, workers at a time (4 is prepare.Run today).
func compile(t *testing.T, mod string, workers int) time.Duration {
	return timeIt(func() {
		var wg sync.WaitGroup
		sem := make(chan struct{}, workers)
		for i := 1; i <= nFuncs; i++ {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				zp, err := build.New(filepath.Join(mod, fmt.Sprintf("cmd/fn%02d", i)), "", "arm64").BuildAndPackage(context.Background())
				if err != nil {
					t.Error(err)
					return
				}
				defer os.RemoveAll(filepath.Dir(zp))
				raw, err := os.ReadFile(zp)
				if err != nil {
					t.Error(err)
					return
				}
				norm, err := pkgstore.Normalize(raw)
				if err != nil {
					t.Error(err)
					return
				}
				_ = pkgstore.SHA256Hex(norm)
			}()
		}
		wg.Wait()
	})
}

func TestBenchCompile(t *testing.T) {
	n := gate(t)
	mod := os.Getenv("SCALEMOD")
	if mod == "" {
		t.Skip("SCALEMOD not set")
	}
	_ = prepare.WithBuildFlags(func() error {
		// A change in the shared code (scale.Version) relinks every function, as in case 2 of the scale test:
		// without it the Go build cache answers and the build takes nothing.
		version := int(time.Now().Unix())
		bump := func() {
			version++
			src := fmt.Sprintf("package scale\n\nimport _ \"embed\"\n\n//go:embed pad.bin\nvar pad []byte\n\nconst Version = %d\n\nfunc Handle(name string) int { return len(pad) + len(name) + Version }\n", version)
			if err := os.WriteFile(filepath.Join(mod, "scale", "scale.go"), []byte(src), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		bump()
		compile(t, mod, 4) // warms the standard library and the scale package only
		for _, w := range []int{4, 8, runtime.NumCPU(), 16} {
			var ds []time.Duration
			for range n {
				bump()
				ds = append(ds, compile(t, mod, w))
			}
			report(t, fmt.Sprintf("compile 70 fns (real go build), %d workers [NumCPU=%d]", w, runtime.NumCPU()), ds)
		}
		return nil
	})
}

// ---- upload and verify -----------------------------------------------------------------------------------

// latS3 is an S3 with a fixed first-byte latency and a bandwidth per stream. Calibrated on the CI run:
// 70 zips of 17.66 MB took ~12 s to PUT in series (~103 MB/s) and ~52 s to GET and hash in series (~24 MB/s).
type latS3 struct {
	mu           sync.Mutex
	manifest     map[string][]byte
	zip          []byte
	first        time.Duration
	putBW, getBW float64 // bytes per second per stream
	puts, gets   int
}

func (s *latS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	var buf bytes.Buffer
	n, _ := io.Copy(&buf, in.Body)
	time.Sleep(s.first + time.Duration(float64(n)/s.putBW*float64(time.Second)))
	s.mu.Lock()
	s.puts++
	if strings.HasSuffix(aws.ToString(in.Key), "manifest.json") {
		s.manifest[aws.ToString(in.Key)] = buf.Bytes()
	}
	s.mu.Unlock()
	return &s3.PutObjectOutput{VersionId: aws.String("v1")}, nil
}

func (s *latS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	key := aws.ToString(in.Key)
	s.mu.Lock()
	s.gets++
	m, isManifest := s.manifest[key]
	s.mu.Unlock()
	body := s.zip
	if isManifest {
		body = m
	}
	time.Sleep(s.first + time.Duration(float64(len(body))/s.getBW*float64(time.Second)))
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body)), ContentLength: aws.Int64(int64(len(body))), VersionId: aws.String("v1")}, nil
}

func (s *latS3) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	time.Sleep(s.first)
	return nil, &s3types.NotFound{}
}

func newLatS3() *latS3 {
	z := make([]byte, 17_658_319)
	_, _ = rand.Read(z)
	return &latS3{manifest: map[string][]byte{}, zip: z, first: 40 * time.Millisecond, putBW: 103e6, getBW: 24e6}
}

func manifestFor(s *latS3) (model.Manifest, map[string][]byte) {
	m := model.Manifest{Version: model.ManifestVersion, Service: "svc", Stage: "dev", Account: "123456789012", Region: "us-east-2",
		ReleaseID: "r1", Functions: map[string]model.ManifestFunction{}}
	zips := map[string][]byte{}
	sha := pkgstore.SHA256Hex(s.zip)
	for i := 1; i <= nFuncs; i++ {
		k := fmt.Sprintf("fn%02d", i)
		m.Functions[k] = model.ManifestFunction{Name: "svc-dev-" + k, ZipSHA256: sha}
		zips[k] = s.zip
	}
	h, err := pkgstore.ComputeHash(m)
	if err != nil {
		panic(err)
	}
	m.Hash = h
	for k, fn := range m.Functions {
		fn.ZipKey = pkgstore.ZipKey(m.Service, m.Stage, h, k)
		m.Functions[k] = fn
	}
	return m, zips
}

func TestBenchUploadAndVerify(t *testing.T) {
	n := gate(t)
	for _, w := range []int{1, 4, 8, 16} {
		var up, ver []time.Duration
		for range n {
			s := newLatS3()
			m, zips := manifestFor(s)
			store := pkgstore.New(s, "bkt").WithWorkers(w)
			up = append(up, timeIt(func() {
				if _, err := store.Upload(context.Background(), m, zips); err != nil {
					t.Fatal(err)
				}
			}))
			ver = append(ver, timeIt(func() {
				if _, err := store.Verify(context.Background(), m.Service, m.Stage, m.Account, m.Region, m.Hash); err != nil {
					t.Fatal(err)
				}
			}))
		}
		report(t, fmt.Sprintf("pkgstore.Upload 70 x 17.7 MB, %2d workers", w), up)
		report(t, fmt.Sprintf("pkgstore.Verify 70 x 17.7 MB, %2d workers", w), ver)
	}
}
