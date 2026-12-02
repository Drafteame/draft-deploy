package baseline

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func findSnap(tag string) model.Snapshot {
	return model.Snapshot{Functions: map[string]model.FunctionSnapshot{"api": {Name: "svc-" + tag, Exists: true}}}
}

func TestFindLocatesTheBaselineOfAGenerationByItsNumber(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	b := NewS3(newFakeS3(), testBucket)
	if _, err := b.Find(ctx, "svc", "dev", 5); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty bucket: %v, want ErrNotFound", err)
	}
	ref5, err := b.Put(ctx, "svc", "dev", 5, findSnap("five"))
	noErr(t, err)
	// Generation 50 and another stage share the bucket and the digits: "5-" must not match them.
	_, err = b.Put(ctx, "svc", "dev", 50, findSnap("fifty"))
	noErr(t, err)
	_, err = b.Put(ctx, "svc", "prod", 5, findSnap("prod"))
	noErr(t, err)
	got, err := b.Find(ctx, "svc", "dev", 5)
	noErr(t, err)
	if got.URI != ref5.URI || got.SHA256 != ref5.SHA256 {
		t.Fatalf("Find = %+v, want %+v", got, ref5)
	}
	// What Find returns is what Get accepts, hash checked.
	doc, err := b.Get(ctx, "svc", "dev", got)
	noErr(t, err)
	if doc.Generation != 5 || doc.Snapshot.Functions["api"].Name != "svc-five" {
		t.Fatalf("doc = %+v", doc)
	}
}

func TestFindSeveralObjectsOfOneGenerationIsAnErrorNamingThem(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	b := NewS3(newFakeS3(), testBucket)
	a, err := b.Put(ctx, "svc", "dev", 3, findSnap("one"))
	noErr(t, err)
	o, err := b.Put(ctx, "svc", "dev", 3, findSnap("other")) // a close that failed after its Put left it
	noErr(t, err)
	_, err = b.Find(ctx, "svc", "dev", 3)
	if !errors.Is(err, ErrAmbiguous) {
		t.Fatalf("err = %v, want ErrAmbiguous", err)
	}
	for _, ref := range []Ref{a, o} {
		if !strings.Contains(err.Error(), keyOf(t, ref)) {
			t.Fatalf("err = %v, want it to name %s", err, keyOf(t, ref))
		}
	}
}

func TestFindNeedsAClientThatLists(t *testing.T) {
	t.Parallel()
	if _, err := NewS3(noListS3{newFakeS3()}, testBucket).Find(t.Context(), "svc", "dev", 1); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("err = %v, want ErrInvalidInput", err)
	}
	if _, err := NewS3(newFakeS3(), testBucket).Find(t.Context(), "svc", "dev", 0); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("generation 0: %v, want ErrInvalidInput", err)
	}
}

// noListS3 is an S3 client with no listing: only the three calls of awsapi.S3.
type noListS3 struct{ f *fakeS3 }

func (n noListS3) GetObject(ctx context.Context, in *s3.GetObjectInput, o ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return n.f.GetObject(ctx, in, o...)
}

func (n noListS3) PutObject(ctx context.Context, in *s3.PutObjectInput, o ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	return n.f.PutObject(ctx, in, o...)
}

func (n noListS3) HeadObject(ctx context.Context, in *s3.HeadObjectInput, o ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return n.f.HeadObject(ctx, in, o...)
}
