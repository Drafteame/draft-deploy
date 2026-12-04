package run

// DEV-1015: a function whose code did not change keeps the release metadata that is deployed, so a commit that does not
// touch it has nothing to apply for it: no new version, no alias move.

import (
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func relCfg(version, sha string, extra map[string]string) map[string]model.ManifestField {
	cfg := baseConfig()
	env := map[string]string{"API_KEY": rSecret, "APP_VERSION": version, "DD_VERSION": version, "DD_GIT_COMMIT_SHA": sha}
	for k, v := range extra {
		env[k] = v
	}
	cfg["environment"] = set(env)
	return cfg
}

func TestUnchangedCodeKeepsTheDeployedReleaseMetadata(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()

	// The first release publishes the metadata (the live versions have none): nothing to keep yet.
	h1 := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a", config: relCfg("v1", "sha1", nil)}, pkgFn{key: "b", code: "code-b", config: relCfg("v1", "sha1", nil)})
	rep, err := rarDeploy(t, e, h1, "req-1", 0)
	if err != nil || rep.ExitCode != ExitOK || rep.NoChange {
		t.Fatalf("first release: %v %+v", err, rep)
	}
	va, vb := e.aliasVersion(t, "a"), e.aliasVersion(t, "b")
	if _, _, env := e.versionConfig(t, "a", va); env["APP_VERSION"] != "v1" || env["DD_GIT_COMMIT_SHA"] != "sha1" {
		t.Fatalf("first release env of a = %v", env)
	}

	// A commit that touches neither function: same code, new metadata. No function has a step.
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a", config: relCfg("v2", "sha2", nil)}, pkgFn{key: "b", code: "code-b", config: relCfg("v2", "sha2", nil)})
	mutations := e.mutations()
	rep, err = rarDeploy(t, e, h2, "req-2", 0)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("second release: %v %+v", err, rep)
	}
	if steps := e.steps(t, rep.OperationID); len(steps) != 0 {
		t.Fatalf("second release has %d steps, want none: every function is unchanged", len(steps))
	}
	e.requireNoWrite(t, mutations, "a release that does not touch the code of any function")
	if e.aliasVersion(t, "a") != va || e.aliasVersion(t, "b") != vb {
		t.Fatal("an alias moved")
	}

	// A commit that changes b only: b publishes with the new metadata, a keeps its version and the metadata it has.
	h3 := e.uploadPkg(i64(3), pkgFn{key: "a", code: "code-a", config: relCfg("v3", "sha3", nil)}, pkgFn{key: "b", code: "code-b-2", config: relCfg("v3", "sha3", nil)})
	rep, err = rarDeploy(t, e, h3, "req-3", 0)
	if err != nil || rep.ExitCode != ExitOK || rep.NoChange {
		t.Fatalf("third release: %v %+v", err, rep)
	}
	if got := e.aliasVersion(t, "a"); got != va {
		t.Fatalf("a published version %s, want to keep %s", got, va)
	}
	if got := e.aliasVersion(t, "b"); got == vb {
		t.Fatalf("b did not publish a new version")
	}
	if _, _, env := e.versionConfig(t, "a", va); env["APP_VERSION"] != "v1" || env["DD_VERSION"] != "v1" || env["DD_GIT_COMMIT_SHA"] != "sha1" {
		t.Fatalf("a env = %v, want the deployed metadata", env)
	}
	if _, _, env := e.versionConfig(t, "b", e.aliasVersion(t, "b")); env["APP_VERSION"] != "v3" || env["DD_GIT_COMMIT_SHA"] != "sha3" {
		t.Fatalf("b env = %v, want the metadata of its release", env)
	}
}

// Any other change still publishes, and the metadata of the unchanged code stays the deployed one.
func TestAnotherEnvChangeStillPublishesAndKeepsTheMetadata(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h1 := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a", config: relCfg("v1", "sha1", nil)})
	if rep, err := rarDeploy(t, e, h1, "req-1", 0); err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("first release: %v %+v", err, rep)
	}
	v1 := e.aliasVersion(t, "a")
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a", config: relCfg("v2", "sha2", map[string]string{"LOG_LEVEL": "debug"})})
	rep, err := rarDeploy(t, e, h2, "req-2", 0)
	if err != nil || rep.ExitCode != ExitOK || rep.NoChange {
		t.Fatalf("second release: %v %+v", err, rep)
	}
	v2 := e.aliasVersion(t, "a")
	if v2 == v1 {
		t.Fatal("a change of another variable did not publish")
	}
	_, _, env := e.versionConfig(t, "a", v2)
	if env["LOG_LEVEL"] != "debug" || env["APP_VERSION"] != "v1" || env["DD_GIT_COMMIT_SHA"] != "sha1" {
		t.Fatalf("env = %v, want the new variable and the deployed metadata", env)
	}
}

// The helper itself: it copies, never edits the manifest of the package, and leaves alone what it cannot compare.
func TestKeepDeployedReleaseMetadata(t *testing.T) {
	const sha = "0000000000000000000000000000000000000000000000000000000000000001"
	m := model.Manifest{Functions: map[string]model.ManifestFunction{
		"same":    {ZipSHA256: sha, Config: relCfg("new", "new", nil)},
		"changed": {ZipSHA256: sha, Config: relCfg("new", "new", nil)},
		"noenv":   {ZipSHA256: sha, Config: relCfg("new", "new", nil)},
		"absent":  {ZipSHA256: sha, Config: relCfg("new", "new", nil)},
	}}
	live := map[string]string{"API_KEY": rSecret, "APP_VERSION": "old", "DD_VERSION": "old", "DD_GIT_COMMIT_SHA": "old"}
	obs := model.Snapshot{Functions: map[string]model.FunctionSnapshot{
		"same":    {Exists: true, PublishedCodeSHA256: sha, Published: model.PublishedConfig{Env: live}},
		"changed": {Exists: true, PublishedCodeSHA256: strings.Repeat("0", 63) + "2", Published: model.PublishedConfig{Env: live}},
		"noenv":   {Exists: true, PublishedCodeSHA256: sha}, // the live environment was not read
	}}
	got := keepDeployedReleaseMetadata(m, obs)
	env := func(mm model.Manifest, k string) map[string]string { return cfgMap(mm.Functions[k], "environment") }
	if e := env(got, "same"); e["APP_VERSION"] != "old" || e["DD_VERSION"] != "old" || e["DD_GIT_COMMIT_SHA"] != "old" || e["API_KEY"] != rSecret {
		t.Fatalf("same code: %v", e)
	}
	for _, k := range []string{"changed", "noenv", "absent"} {
		if e := env(got, k); e["APP_VERSION"] != "new" {
			t.Fatalf("%s: %v, want the metadata of the release", k, e)
		}
	}
	if e := env(m, "same"); e["APP_VERSION"] != "new" {
		t.Fatalf("the manifest of the package was edited: %v", e)
	}
}
