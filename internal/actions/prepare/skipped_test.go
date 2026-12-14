package prepare_test

import (
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/actions/prepare"
	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore/s3fake"
)

func serviceIn(t *testing.T, stage string) *config.ServiceConfig {
	t.Helper()
	svc, err := config.Parse([]byte(`{"stage":"` + stage + `","name":"svc","region":"us-east-1","alias":"live",
		"runtime":"provided.al2023","architecture":"arm64","timeout":10,"memorySize":128,
		"role":"arn:aws:iam::123456789012:role/r","functions":{
		"api":{},"valkeyload":{"enabled":{"dev":true,"prod":false}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func prepareIn(t *testing.T, stage, function string) (*prepare.Result, *s3fake.S3, *atomic.Int64, error) {
	t.Helper()
	s3c := s3fake.New()
	build, calls := builder(map[string]string{"bootstrap": "x"})
	d := deps(s3c, build)
	d.Service = serviceIn(t, stage)
	res, err := prepare.Run(t.Context(), prepare.Options{Bucket: "b", Function: function}, d)
	return res, s3c, calls, err
}

// A function the stage disables is not built or uploaded, and the manifest lists it as skipped.
// The same service in a stage that enables it packages both.
func TestPrepareDoesNotBuildAFunctionDisabledForTheStage(t *testing.T) {
	res, _, calls, err := prepareIn(t, "prod", "")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || len(res.Manifest.Functions) != 1 || res.Manifest.Functions["api"].Name == "" {
		t.Fatalf("built %d, functions %v", calls.Load(), res.Manifest.Functions)
	}
	if !slices.Equal(res.Manifest.Skipped, []string{"valkeyload"}) {
		t.Fatalf("skipped = %v", res.Manifest.Skipped)
	}
	enabled, _, calls, err := prepareIn(t, "dev", "")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || len(enabled.Manifest.Functions) != 2 || len(enabled.Manifest.Skipped) != 0 {
		t.Fatalf("dev: built %d, %d functions, skipped %v", calls.Load(), len(enabled.Manifest.Functions), enabled.Manifest.Skipped)
	}
	if res.Manifest.Hash == enabled.Manifest.Hash {
		t.Fatal("the hash must tell the two packages apart")
	}
}

func TestPrepareRefusesFunctionDisabledForTheStageBeforeBuilding(t *testing.T) {
	_, s3c, calls, err := prepareIn(t, "prod", "valkeyload")
	if err == nil || !strings.Contains(err.Error(), "disabled for stage") {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 0 || len(s3c.Keys()) != 0 {
		t.Fatalf("built %d, uploaded %v", calls.Load(), s3c.Keys())
	}
	res, _, _, err := prepareIn(t, "prod", "api")
	if err != nil || len(res.Manifest.Skipped) != 0 || res.Manifest.Scope != "api" {
		t.Fatalf("--function of an enabled one: %v %+v", err, res)
	}
}
