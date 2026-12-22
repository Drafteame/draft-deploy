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
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/pkg/build"
)

// Gated: BENCH_LEVELS=1 SVCDIR=<service dir> [BENCH_N=5] go test ./internal/bench/prepphases -run TestZipLevels -v
// Compiles the service's functions once in batch, then zips every binary at each Deflate level, n times.
// Reports the sum of zip times (sequential) and the total ZIP bytes.
func TestZipLevels(t *testing.T) {
	if os.Getenv("BENCH_LEVELS") != "1" {
		t.Skip("BENCH_LEVELS not set")
	}
	dir := os.Getenv("SVCDIR")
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
	var bins []string
	bin := t.TempDir()
	var srcs []string
	var mod, tags, arch string
	for _, key := range keys {
		r, _ := svc.ResolveFunction(key)
		src, _ := svc.SourceDirOf(dir, key)
		m, err := build.ModuleRoot(src)
		if err != nil {
			t.Fatal(err)
		}
		if mod == "" {
			mod, tags, arch = m, r.BuildTags, deployer.GoArch(r.Architecture)
		}
		if m != mod || r.BuildTags != tags || deployer.GoArch(r.Architecture) != arch {
			t.Skip("service has several groups; this harness expects one")
		}
		srcs = append(srcs, src)
	}
	err = prepare.WithBuildFlags(func() error {
		bs, e := build.CompileBatch(ctx, mod, srcs, tags, arch, bin)
		for _, p := range bs {
			bins = append(bins, p)
		}
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
	levels := []int{1, 3, 5, 6}
	for _, lv := range levels {
		var durs []time.Duration
		var size int64
		for run := 0; run < n; run++ {
			out := t.TempDir()
			start := time.Now()
			size = 0
			for i, b := range bins {
				zp := filepath.Join(out, strconv.Itoa(i)+".zip")
				if err := build.ZipBinaryAt(b, zp, lv); err != nil {
					t.Fatal(err)
				}
				st, _ := os.Stat(zp)
				size += st.Size()
			}
			durs = append(durs, time.Since(start))
		}
		report(t, "zip sum, sequential, level "+strconv.Itoa(lv), durs)
		t.Logf("level %d: total zip bytes %d", lv, size)
	}
}
