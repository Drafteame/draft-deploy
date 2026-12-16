package prepphases

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/actions/deploy"
	"github.com/Drafteame/draft-deploy/internal/actions/prepare"
	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/pkg/build"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore/s3fake"
)

// Gated: BENCH_PREPARE=1 SVCDIR=<service dir with service.pkl> [BENCH_N=5] go test ./internal/bench/prepphases -run TestPhases -v -timeout 3h
//
// Per run, in the same process and cache state:
//   - individual: one go build per function, then zip, then normalize (sequential sums, so each phase is clean).
//   - batch: one go build per module/tags/arch group, then zip per function, then normalize.
//   - wall-individual / wall-batch: prepare.Run end to end with the real build, fake S3 (in memory).
//
// It also checks that both modes give the same normalized ZIP SHA-256 for every function.
func TestPhases(t *testing.T) {
	if os.Getenv("BENCH_PREPARE") != "1" {
		t.Skip("BENCH_PREPARE not set")
	}
	dir := os.Getenv("SVCDIR")
	if dir == "" {
		t.Skip("SVCDIR not set")
	}
	n := 5
	if v, err := strconv.Atoi(os.Getenv("BENCH_N")); err == nil && v > 0 {
		n = v
	}
	ctx := context.Background()
	svc, err := deploy.LoadServiceConfig(ctx, dir, "dev", "000000000000", "us-east-2")
	if err != nil {
		t.Fatal(err)
	}
	keys := slices.Sorted(maps.Keys(svc.Functions))
	t.Logf("service %s: %d functions", svc.Name, len(keys))

	type grp struct {
		module, tags, arch string
		dirs               []string
	}
	groups := map[[3]string]*grp{}
	srcOf := map[string]string{}
	tagsOf := map[string][2]string{}
	for _, key := range keys {
		r, err := svc.ResolveFunction(key)
		if err != nil {
			t.Fatal(err)
		}
		src, err := svc.SourceDirOf(dir, key)
		if err != nil {
			t.Fatal(err)
		}
		mod, err := build.ModuleRoot(src)
		if err != nil {
			t.Fatal(err)
		}
		goarch := deployer.GoArch(r.Architecture)
		k := [3]string{mod, r.BuildTags, goarch}
		if groups[k] == nil {
			groups[k] = &grp{module: mod, tags: r.BuildTags, arch: goarch}
		}
		groups[k].dirs = append(groups[k].dirs, src)
		srcOf[key] = src
		tagsOf[key] = [2]string{r.BuildTags, goarch}
	}
	t.Logf("batch groups: %d (individual builds: %d)", len(groups), len(keys))

	var indCompile, indZip, indNorm, batCompile, batZip, batNorm, wallInd, wallBat []time.Duration
	for run := 0; run < n; run++ {
		// individual: sequential per function, phases timed apart
		var ic, iz, in time.Duration
		tmp := t.TempDir()
		for i, key := range keys {
			r, _ := svc.ResolveFunction(key)
			bin := filepath.Join(tmp, "ind-"+strconv.Itoa(i))
			start := time.Now()
			err := prepare.WithBuildFlags(func() error {
				return build.New(srcOf[key], r.BuildTags, deployer.GoArch(r.Architecture)).Compile(ctx, bin)
			})
			ic += time.Since(start)
			if err != nil {
				t.Fatalf("compile %s: %v", key, err)
			}
			start = time.Now()
			zp := bin + ".zip"
			if err := build.ZipBinary(bin, zp); err != nil {
				t.Fatal(err)
			}
			iz += time.Since(start)
			raw, _ := os.ReadFile(zp)
			start = time.Now()
			if _, err := pkgstore.Normalize(raw); err != nil {
				t.Fatal(err)
			}
			in += time.Since(start)
		}
		indCompile = append(indCompile, ic)
		indZip = append(indZip, iz)
		indNorm = append(indNorm, in)

		// batch: one go build per group, phases timed apart
		var bc, bz, bn time.Duration
		for _, g := range groups {
			od := t.TempDir()
			start := time.Now()
			err := prepare.WithBuildFlags(func() error {
				_, e := build.CompileBatch(ctx, g.module, g.dirs, g.tags, g.arch, od)
				return e
			})
			bc += time.Since(start)
			if err != nil {
				t.Fatalf("batch compile %s: %v", g.module, err)
			}
			for _, d := range g.dirs {
				bin := filepath.Join(od, filepath.Base(d))
				start = time.Now()
				zp := bin + ".zip"
				if err := build.ZipBinary(bin, zp); err != nil {
					t.Fatal(err)
				}
				bz += time.Since(start)
				raw, _ := os.ReadFile(zp)
				start = time.Now()
				if _, err := pkgstore.Normalize(raw); err != nil {
					t.Fatal(err)
				}
				bn += time.Since(start)
			}
		}
		batCompile = append(batCompile, bc)
		batZip = append(batZip, bz)
		batNorm = append(batNorm, bn)

		// wall clock, end to end, both modes through prepare.Run
		wi, mi := wallRun(t, ctx, dir, svc, false)
		wallInd = append(wallInd, wi)
		wb, mb := wallRun(t, ctx, dir, svc, true)
		wallBat = append(wallBat, wb)

		if run == 0 {
			for _, key := range keys {
				if mi.Functions[key].ZipSHA256 != mb.Functions[key].ZipSHA256 {
					t.Errorf("%s: normalized zip differs between individual and batch", key)
				}
			}
			t.Logf("identity: %d functions compared, normalized ZIP SHA-256 equal in both modes", len(keys))
		}
	}

	report(t, "individual: go build, sum over functions, sequential", indCompile)
	report(t, "individual: zip (ZipBinary), sum, sequential", indZip)
	report(t, "individual: normalize, sum, sequential", indNorm)
	report(t, "batch: go build, sum over groups", batCompile)
	report(t, "batch: zip (ZipBinary), sum", batZip)
	report(t, "batch: normalize, sum", batNorm)
	report(t, "wall individual (prepare.Run, fake S3)", wallInd)
	report(t, "wall batch (prepare.Run, fake S3)", wallBat)
}

// wallRun is prepare.Run end to end: real build (per function or batched), fake S3 in memory.
func wallRun(t *testing.T, ctx context.Context, dir string, svc *config.ServiceConfig, batch bool) (time.Duration, model.Manifest) {
	t.Helper()
	deps := prepare.Deps{
		Service: svc, ServiceDir: dir, Account: "000000000000", Region: "us-east-2",
		S3: s3fake.New(), SourceOf: svc.SourceDirOf,
		Build: func(ctx context.Context, src, tags, goarch string) ([]byte, error) {
			zp, err := build.New(src, tags, goarch).BuildAndPackage(ctx)
			if err != nil {
				return nil, err
			}
			defer func() { _ = os.RemoveAll(filepath.Dir(zp)) }()
			return os.ReadFile(zp)
		},
	}
	if batch {
		deps.BuildGroup = func(ctx context.Context, moduleRoot string, sourceDirs []string, tags, goarch string) (map[string][]byte, error) {
			return build.BatchAndPackage(ctx, moduleRoot, sourceDirs, tags, goarch)
		}
	}
	var res *prepare.Result
	start := time.Now()
	err := prepare.WithBuildFlags(func() error {
		var e error
		res, e = prepare.Run(ctx, prepare.Options{Bucket: "fake-bucket"}, deps)
		return e
	})
	d := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	return d, res.Manifest
}

func report(t *testing.T, label string, ds []time.Duration) {
	v := slices.Clone(ds)
	slices.Sort(v)
	med := v[len(v)/2]
	t.Logf("%-58s median=%8.3fs min=%8.3fs max=%8.3fs (n=%d)", label, med.Seconds(), v[0].Seconds(), v[len(v)-1].Seconds(), len(v))
}
