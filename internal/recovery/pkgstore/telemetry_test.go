package pkgstore_test

import (
	"go.opentelemetry.io/otel/codes"

	"context"
	"errors"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

const sentinelZip = "SENTINEL-ZIP-CONTENT-77d1c3a9"

func newSentinelPkg(t *testing.T) *pkg {
	t.Helper()
	zips := map[string][]byte{"a": []byte(sentinelZip + "-a"), "b": []byte(sentinelZip + "-bb")}
	m := model.Manifest{Version: model.ManifestVersion, Service: "svc", Stage: "dev", Account: "1", Region: "r",
		Functions: map[string]model.ManifestFunction{}}
	for k, z := range zips {
		m.Functions[k] = model.ManifestFunction{Name: "svc-dev-" + k, ZipSHA256: pkgstore.SHA256Hex(z)}
	}
	return finish(t, newVFake(), m, zips)
}

func TestVerifySpanOnSuccess(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	p := newSentinelPkg(t)
	if _, err := p.verify(ctx); err != nil {
		t.Fatal(err)
	}
	var bytes int64
	for _, z := range p.zips {
		bytes += int64(len(z))
	}
	sp := rec.One(t, telemetry.SpanPackageFetch)
	sp.RequireAttr(t, "package.hash", p.m.Hash)
	sp.RequireAttr(t, "package.bytes", bytes)
	sp.RequireAttr(t, "package.files", 2)
	ev := sp.EventsNamed(telemetry.EventPackageVerified)
	if len(ev) != 1 {
		t.Fatalf("got %d package.verified events, want 1", len(ev))
	}
	if got, want := rec.Tree(), "recovery.package.fetch\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	telemetrytest.AssertNoValue(t, rec, sentinelZip,
		pkgstore.ZipKey("svc", "dev", p.m.Hash, "a"), pkgstore.ManifestKey("svc", "dev", p.m.Hash), "svc-dev-a")
}

func TestVerifySpanNestsUnderTheRun(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy}, "")
	if _, err := newPkg(t).verify(ctx); err != nil {
		t.Fatal(err)
	}
	endRun(nil)
	if got, want := rec.Tree(), "deploy\n  recovery.package.fetch\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
}

func TestVerifySpanTamperedZipIsValidation(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	p := newPkg(t)
	p.f.put(p.m.Functions["a"].ZipKey, []byte("evil-zip-a"))
	if _, err := p.verify(ctx); !errors.Is(err, pkgstore.ErrZipTampered) {
		t.Fatalf("got %v", err)
	}
	sp := rec.One(t, telemetry.SpanPackageFetch)
	sp.RequireError(t, telemetry.ClassValidation)
	sp.RequireAttr(t, "package.hash", p.m.Hash)
	if len(sp.EventsNamed(telemetry.EventPackageVerified)) != 0 {
		t.Fatal("package.verified must not be emitted on failure")
	}
}

func TestVerifySpanMissingManifestIsNotFound(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	p := newPkg(t)
	p.f.del(pkgstore.ManifestKey(p.m.Service, p.m.Stage, p.m.Hash))
	if _, err := p.verify(ctx); !errors.Is(err, pkgstore.ErrPackageIncomplete) {
		t.Fatalf("got %v", err)
	}
	rec.One(t, telemetry.SpanPackageFetch).RequireError(t, telemetry.ClassNotFound)
}

func TestVerifySpanPermissionError(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	p := newPkg(t)
	p.f.getErr = func(string) error { return &smithy.GenericAPIError{Code: "AccessDenied", Message: "no"} }
	if _, err := p.verify(ctx); err == nil {
		t.Fatal("want error")
	}
	rec.One(t, telemetry.SpanPackageFetch).RequireError(t, telemetry.ClassPermission)
}

func TestVerifySpanCanceledContext(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := newPkg(t).verify(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	// A cancellation alone does not mark a span below the deploy span: the deploy span decides.
	if rec.One(t, telemetry.SpanPackageFetch).StatusCode == codes.Error {
		t.Fatal("a canceled span must not be marked")
	}
}

func TestVerifySpanInvalidHashHasNoHashAttribute(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	p := newPkg(t)
	const garbage = "not-a-hash-SENTINEL-9b2e"
	if _, err := p.st.Verify(ctx, "svc", "dev", "1", "r", garbage); err == nil {
		t.Fatal("want error")
	}
	sp := rec.One(t, telemetry.SpanPackageFetch)
	sp.RequireNoAttr(t, "package.hash")
	sp.RequireError(t, telemetry.ClassUnknown)
}

func TestVerifyWithoutProviderIsUnchanged(t *testing.T) {
	t.Parallel()
	if _, err := newPkg(t).verify(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestVerifySpanZipMissingIsNotFound(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	p := newPkg(t)
	p.f.del(p.m.Functions["a"].ZipKey)
	if _, err := p.verify(ctx); !errors.Is(err, pkgstore.ErrZipMissing) {
		t.Fatalf("got %v", err)
	}
	rec.One(t, telemetry.SpanPackageFetch).RequireError(t, telemetry.ClassNotFound)
}

func TestVerifySpanUnversionedBucketIsValidation(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	p := newPkg(t)
	p.f.vers[p.m.Functions["a"].ZipKey] = ""
	if _, err := p.verify(ctx); !errors.Is(err, pkgstore.ErrVersionIDMissing) {
		t.Fatalf("got %v", err)
	}
	rec.One(t, telemetry.SpanPackageFetch).RequireError(t, telemetry.ClassValidation)
}

func TestVerifySpanOtherAccountIsValidation(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	p := newPkg(t)
	if _, err := p.st.Verify(ctx, "svc", "dev", "2", "r", p.m.Hash); !errors.Is(err, pkgstore.ErrManifestIdentity) {
		t.Fatalf("got %v", err)
	}
	rec.One(t, telemetry.SpanPackageFetch).RequireError(t, telemetry.ClassValidation)
}

func TestVerifySpanZipTooLargeIsValidation(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	p := newPkg(t)
	if _, err := p.verify(ctx, pkgstore.WithMaxZipBytes(1)); !errors.Is(err, pkgstore.ErrZipTooLarge) {
		t.Fatalf("got %v", err)
	}
	rec.One(t, telemetry.SpanPackageFetch).RequireError(t, telemetry.ClassValidation)
}
