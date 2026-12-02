package run

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// shaLambda makes the fake report what AWS reports for code that came from S3: the
// base64 SHA-256 of the object. The fake of B1 hashes with a toy function
// ("s3:<bucket>/<key>@<version>"), so X3's verification of the desired code never
// matches (G1-A reported it; B1/G2 own the fix). Only the outputs the Kit reads
// are rewritten; code that came from a ZIP in the fixture keeps the fake's value.
type shaLambda struct {
	*fakes.Lambda
	s3 *fakes.S3
	// fixture is the code each function was created with (ZIP), by AWS name.
	fixture map[string]string
}

func (l shaLambda) sha(ctx context.Context, name string, v *string) *string {
	if _, ok := strings.CutPrefix(aws.ToString(v), "zip:"); ok {
		if code, known := l.fixture[name]; known {
			sum := sha256.Sum256([]byte(code))
			return aws.String(base64.StdEncoding.EncodeToString(sum[:]))
		}
		return v
	}
	rest, ok := strings.CutPrefix(aws.ToString(v), "s3:")
	if !ok {
		return v
	}
	loc, ver, _ := strings.Cut(rest, "@")
	bucket, key, _ := strings.Cut(loc, "/")
	in := &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}
	if ver != "" {
		in.VersionId = aws.String(ver)
	}
	out, err := l.s3.GetObject(ctx, in)
	if err != nil {
		return v
	}
	defer func() { _ = out.Body.Close() }()
	body, err := io.ReadAll(out.Body)
	if err != nil {
		return v
	}
	sum := sha256.Sum256(body)
	return aws.String(base64.StdEncoding.EncodeToString(sum[:]))
}

func (l shaLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	out, err := l.Lambda.GetFunction(ctx, in, o...)
	if err == nil && out.Configuration != nil {
		out.Configuration.CodeSha256 = l.sha(ctx, aws.ToString(in.FunctionName), out.Configuration.CodeSha256)
	}
	return out, err
}

func (l shaLambda) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	out, err := l.Lambda.UpdateFunctionCode(ctx, in, o...)
	if err == nil {
		out.CodeSha256 = l.sha(ctx, aws.ToString(in.FunctionName), out.CodeSha256)
	}
	return out, err
}

func (l shaLambda) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, o ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	if in.CodeSha256 != nil {
		// The fake compares the guard with its own toy hash: translate a real one that
		// matches $LATEST into it, leave a different one to be refused as in AWS.
		cp := *in
		if cur, err := l.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: in.FunctionName}); err == nil && cur.Configuration != nil {
			if aws.ToString(l.sha(ctx, aws.ToString(in.FunctionName), cur.Configuration.CodeSha256)) == aws.ToString(in.CodeSha256) {
				cp.CodeSha256 = cur.Configuration.CodeSha256
			}
		}
		in = &cp
	}
	out, err := l.Lambda.PublishVersion(ctx, in, o...)
	if err == nil {
		out.CodeSha256 = l.sha(ctx, aws.ToString(in.FunctionName), out.CodeSha256)
	}
	return out, err
}

func (l shaLambda) CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, o ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	out, err := l.Lambda.CreateFunction(ctx, in, o...)
	if err == nil {
		out.CodeSha256 = l.sha(ctx, aws.ToString(in.FunctionName), out.CodeSha256)
	}
	return out, err
}

func (l shaLambda) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, o ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	out, err := l.Lambda.ListVersionsByFunction(ctx, in, o...)
	if err == nil {
		for i := range out.Versions {
			out.Versions[i].CodeSha256 = l.sha(ctx, aws.ToString(in.FunctionName), out.Versions[i].CodeSha256)
		}
	}
	return out, err
}

// execDeps is deps() with the Lambda client that reports real code hashes.
func (e *env) execDeps() Deps {
	d := e.deps()
	fixture := map[string]string{}
	for k, name := range e.names {
		fixture[name] = e.codes[k]
	}
	d.Clients.Lambda = shaLambda{Lambda: e.lam, s3: e.s3, fixture: fixture}
	return d
}
