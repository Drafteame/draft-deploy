package run

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// The baseline STATE points at must be of the generation STATE is at (the close writes
// both together, so only a damaged or hand edited STATE breaks it): otherwise the run
// would plan against another generation's photo. It blocks with CHECK_FAILED and
// ErrIntegrity before any effect on AWS.
func TestRunBlocksWhenTheBaselineGenerationDiffersFromTheStateGeneration(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.realSHA = true
	ctx := t.Context()
	for _, name := range e.names {
		pub, err := e.lam.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.lam.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(name), Name: aws.String("live"), FunctionVersion: pub.Version}); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := e.observe(ctx, "live", e.targets())
	if err != nil {
		t.Fatal(err)
	}
	ref, err := e.bl.Put(ctx, rService, rStage, model.OnboardGeneration, snap) // a generation 1 photo
	if err != nil {
		t.Fatal(err)
	}
	if err := e.store.Do(ctx, store.Create(model.State{ // ... while STATE says generation 2
		Key: model.Key{PK: rPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 2,
		BaselineRef: ref.URI, BaselineSHA256: ref.SHA256,
	})); err != nil {
		t.Fatal(err)
	}
	before := e.mutations()
	h := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a2"})
	_, err = Run(ctx, e.deps(), e.input(h, "x1"))
	var be *BlockedError
	if !errors.As(err, &be) || be.Reason != model.BlockCheckFailed || !errors.Is(err, baseline.ErrIntegrity) {
		t.Fatalf("err = %v, want BLOCKED CHECK_FAILED wrapping ErrIntegrity", err)
	}
	if n := e.mutations(); n != before {
		t.Fatalf("%d Lambda mutations during the run, want none", n-before)
	}
	st, _ := e.store.GetState(ctx, rPK)
	if st.Availability != model.AvailabilityBlocked {
		t.Fatalf("state = %+v, want BLOCKED", st)
	}
}
