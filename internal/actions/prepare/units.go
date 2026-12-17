package prepare

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/pkg/build"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
)

// BuildGroupFunc compiles the function packages of one module, with one build
// tag set and one architecture, and returns the ZIP bytes keyed by source dir.
type BuildGroupFunc func(ctx context.Context, moduleRoot string, sourceDirs []string, buildTags, goarch string) (map[string][]byte, error)

// defaultBuildGroup is the batch compile: one go build for the group.
func defaultBuildGroup(ctx context.Context, moduleRoot string, sourceDirs []string, buildTags, goarch string) (map[string][]byte, error) {
	return build.BatchAndPackage(ctx, moduleRoot, sourceDirs, buildTags, goarch)
}

// target is one function of the service that the build has to compile.
type target struct {
	idx      int
	key      string
	src      string
	resolved config.ResolvedFunction
}

// unit is what one compile call builds: one function, or with a BuildGroupFunc
// the functions of one module, tags and architecture. Members have distinct
// package base names, because go build names each binary after it.
type unit struct {
	module  string
	tags    string
	goarch  string
	targets []target
	names   map[string]bool
}

// planUnits resolves every key and groups the ones a single compile can build.
// Without grouping each key is its own unit. Keys that fail to resolve get their
// error in errs, at their index, and are left out.
func planUnits(svc *config.ServiceConfig, serviceDir string, sourceOf func(string, string) (string, error), keys []string, group bool, errs []error) []*unit {
	type gkey struct{ module, tags, arch string }
	var units []*unit
	open := map[gkey][]*unit{}
	for i, key := range keys {
		resolved, err := svc.ResolveFunction(key)
		if err != nil {
			errs[i] = err
			continue
		}
		src, err := sourceOf(serviceDir, key)
		if err != nil {
			errs[i] = err
			continue
		}
		t := target{idx: i, key: key, src: src, resolved: resolved}
		if !group {
			units = append(units, &unit{targets: []target{t}})
			continue
		}
		module, err := build.ModuleRoot(src)
		if err != nil {
			errs[i] = err
			continue
		}
		goarch := deployer.GoArch(resolved.Architecture)
		gk := gkey{module, resolved.BuildTags, goarch}
		base := filepath.Base(src)
		var u *unit
		for _, cand := range open[gk] {
			if !cand.names[base] {
				u = cand
				break
			}
		}
		if u == nil {
			u = &unit{module: module, tags: resolved.BuildTags, goarch: goarch, names: map[string]bool{}}
			open[gk] = append(open[gk], u)
			units = append(units, u)
		}
		u.names[base] = true
		u.targets = append(u.targets, t)
	}
	return units
}

// compileUnit compiles one unit and returns the raw ZIP of each target, in the
// order of u.targets.
func compileUnit(ctx context.Context, d Deps, u *unit, group BuildGroupFunc) ([][]byte, error) {
	for _, t := range u.targets {
		log.Infof("[%s] compiling (%s)...", t.key, t.resolved.Architecture)
	}
	if group == nil {
		t := u.targets[0]
		raw, err := d.Build(ctx, t.src, t.resolved.BuildTags, deployer.GoArch(t.resolved.Architecture))
		if err != nil {
			return nil, fmt.Errorf("build %s: %w", t.key, err)
		}
		return [][]byte{raw}, nil
	}
	srcs := make([]string, len(u.targets))
	for i, t := range u.targets {
		srcs[i] = t.src
	}
	bySrc, err := group(ctx, u.module, srcs, u.tags, u.goarch)
	if err != nil {
		keys := make([]string, len(u.targets))
		for i, t := range u.targets {
			keys[i] = t.key
		}
		return nil, fmt.Errorf("build of %s: %w", strings.Join(keys, ", "), err)
	}
	raws := make([][]byte, len(u.targets))
	for i, t := range u.targets {
		raw, ok := bySrc[t.src]
		if !ok {
			return nil, fmt.Errorf("build %s: no binary returned for %s", t.key, t.src)
		}
		raws[i] = raw
	}
	return raws, nil
}
