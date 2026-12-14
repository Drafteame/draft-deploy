//go:build faultinject

package fault

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

// WrapDynamoDB returns an awsapi.DynamoDB whose calls go through inj before reaching inner.
func WrapDynamoDB(inj *Injector, inner awsapi.DynamoDB) awsapi.DynamoDB {
	return &dynamoDBClient{inj: inj, inner: inner}
}

type dynamoDBClient struct {
	inj   *Injector
	inner awsapi.DynamoDB
}

func (c *dynamoDBClient) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return call(c.inj, "GetItem", func() (*dynamodb.GetItemOutput, error) { return c.inner.GetItem(ctx, in, opts...) })
}

func (c *dynamoDBClient) PutItem(ctx context.Context, in *dynamodb.PutItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return call(c.inj, "PutItem", func() (*dynamodb.PutItemOutput, error) { return c.inner.PutItem(ctx, in, opts...) })
}

func (c *dynamoDBClient) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	return call(c.inj, "UpdateItem", func() (*dynamodb.UpdateItemOutput, error) { return c.inner.UpdateItem(ctx, in, opts...) })
}

func (c *dynamoDBClient) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	return call(c.inj, "DeleteItem", func() (*dynamodb.DeleteItemOutput, error) { return c.inner.DeleteItem(ctx, in, opts...) })
}

func (c *dynamoDBClient) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	return call(c.inj, "Query", func() (*dynamodb.QueryOutput, error) { return c.inner.Query(ctx, in, opts...) })
}

func (c *dynamoDBClient) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	return call(c.inj, "TransactWriteItems", func() (*dynamodb.TransactWriteItemsOutput, error) {
		return c.inner.TransactWriteItems(ctx, in, opts...)
	})
}

// WrapS3 returns an awsapi.S3 whose calls go through inj before reaching inner.
func WrapS3(inj *Injector, inner awsapi.S3) awsapi.S3 {
	return &s3Client{inj: inj, inner: inner}
}

type s3Client struct {
	inj   *Injector
	inner awsapi.S3
}

func (c *s3Client) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return call(c.inj, "GetObject", func() (*s3.GetObjectOutput, error) { return c.inner.GetObject(ctx, in, opts...) })
}

func (c *s3Client) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	return call(c.inj, "PutObject", func() (*s3.PutObjectOutput, error) { return c.inner.PutObject(ctx, in, opts...) })
}

func (c *s3Client) HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return call(c.inj, "HeadObject", func() (*s3.HeadObjectOutput, error) { return c.inner.HeadObject(ctx, in, opts...) })
}

// WrapLambda returns an awsapi.Lambda whose calls go through inj before reaching inner.
func WrapLambda(inj *Injector, inner awsapi.Lambda) awsapi.Lambda {
	return &lambdaClient{inj: inj, inner: inner}
}

type lambdaClient struct {
	inj   *Injector
	inner awsapi.Lambda
}

func (c *lambdaClient) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	return call(c.inj, "GetFunction", func() (*lambda.GetFunctionOutput, error) { return c.inner.GetFunction(ctx, in, opts...) })
}

func (c *lambdaClient) GetAlias(ctx context.Context, in *lambda.GetAliasInput, opts ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	return call(c.inj, "GetAlias", func() (*lambda.GetAliasOutput, error) { return c.inner.GetAlias(ctx, in, opts...) })
}

func (c *lambdaClient) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, opts ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	return call(c.inj, "ListVersionsByFunction", func() (*lambda.ListVersionsByFunctionOutput, error) {
		return c.inner.ListVersionsByFunction(ctx, in, opts...)
	})
}

func (c *lambdaClient) GetFunctionConcurrency(ctx context.Context, in *lambda.GetFunctionConcurrencyInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionConcurrencyOutput, error) {
	return call(c.inj, "GetFunctionConcurrency", func() (*lambda.GetFunctionConcurrencyOutput, error) {
		return c.inner.GetFunctionConcurrency(ctx, in, opts...)
	})
}

func (c *lambdaClient) GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	return call(c.inj, "GetProvisionedConcurrencyConfig", func() (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
		return c.inner.GetProvisionedConcurrencyConfig(ctx, in, opts...)
	})
}

func (c *lambdaClient) GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	return call(c.inj, "GetFunctionEventInvokeConfig", func() (*lambda.GetFunctionEventInvokeConfigOutput, error) {
		return c.inner.GetFunctionEventInvokeConfig(ctx, in, opts...)
	})
}

func (c *lambdaClient) ListTags(ctx context.Context, in *lambda.ListTagsInput, opts ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	return call(c.inj, "ListTags", func() (*lambda.ListTagsOutput, error) { return c.inner.ListTags(ctx, in, opts...) })
}

func (c *lambdaClient) CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, opts ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	return call(c.inj, "CreateFunction", func() (*lambda.CreateFunctionOutput, error) { return c.inner.CreateFunction(ctx, in, opts...) })
}

func (c *lambdaClient) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	return call(c.inj, "DeleteFunction", func() (*lambda.DeleteFunctionOutput, error) { return c.inner.DeleteFunction(ctx, in, opts...) })
}

func (c *lambdaClient) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, opts ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	return call(c.inj, "UpdateFunctionCode", func() (*lambda.UpdateFunctionCodeOutput, error) { return c.inner.UpdateFunctionCode(ctx, in, opts...) })
}

func (c *lambdaClient) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, opts ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	return call(c.inj, "UpdateFunctionConfiguration", func() (*lambda.UpdateFunctionConfigurationOutput, error) {
		return c.inner.UpdateFunctionConfiguration(ctx, in, opts...)
	})
}

func (c *lambdaClient) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, opts ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	return call(c.inj, "PublishVersion", func() (*lambda.PublishVersionOutput, error) { return c.inner.PublishVersion(ctx, in, opts...) })
}

func (c *lambdaClient) CreateAlias(ctx context.Context, in *lambda.CreateAliasInput, opts ...func(*lambda.Options)) (*lambda.CreateAliasOutput, error) {
	return call(c.inj, "CreateAlias", func() (*lambda.CreateAliasOutput, error) { return c.inner.CreateAlias(ctx, in, opts...) })
}

func (c *lambdaClient) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, opts ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	return call(c.inj, "UpdateAlias", func() (*lambda.UpdateAliasOutput, error) { return c.inner.UpdateAlias(ctx, in, opts...) })
}

func (c *lambdaClient) PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, opts ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error) {
	return call(c.inj, "PutFunctionConcurrency", func() (*lambda.PutFunctionConcurrencyOutput, error) {
		return c.inner.PutFunctionConcurrency(ctx, in, opts...)
	})
}

func (c *lambdaClient) DeleteFunctionConcurrency(ctx context.Context, in *lambda.DeleteFunctionConcurrencyInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionConcurrencyOutput, error) {
	return call(c.inj, "DeleteFunctionConcurrency", func() (*lambda.DeleteFunctionConcurrencyOutput, error) {
		return c.inner.DeleteFunctionConcurrency(ctx, in, opts...)
	})
}

func (c *lambdaClient) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	return call(c.inj, "PutProvisionedConcurrencyConfig", func() (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
		return c.inner.PutProvisionedConcurrencyConfig(ctx, in, opts...)
	})
}

func (c *lambdaClient) DeleteProvisionedConcurrencyConfig(ctx context.Context, in *lambda.DeleteProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
	return call(c.inj, "DeleteProvisionedConcurrencyConfig", func() (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
		return c.inner.DeleteProvisionedConcurrencyConfig(ctx, in, opts...)
	})
}

func (c *lambdaClient) PutFunctionEventInvokeConfig(ctx context.Context, in *lambda.PutFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error) {
	return call(c.inj, "PutFunctionEventInvokeConfig", func() (*lambda.PutFunctionEventInvokeConfigOutput, error) {
		return c.inner.PutFunctionEventInvokeConfig(ctx, in, opts...)
	})
}

func (c *lambdaClient) DeleteFunctionEventInvokeConfig(ctx context.Context, in *lambda.DeleteFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
	return call(c.inj, "DeleteFunctionEventInvokeConfig", func() (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
		return c.inner.DeleteFunctionEventInvokeConfig(ctx, in, opts...)
	})
}

func (c *lambdaClient) TagResource(ctx context.Context, in *lambda.TagResourceInput, opts ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	return call(c.inj, "TagResource", func() (*lambda.TagResourceOutput, error) { return c.inner.TagResource(ctx, in, opts...) })
}

func (c *lambdaClient) UntagResource(ctx context.Context, in *lambda.UntagResourceInput, opts ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error) {
	return call(c.inj, "UntagResource", func() (*lambda.UntagResourceOutput, error) { return c.inner.UntagResource(ctx, in, opts...) })
}

// WrapCloudFormation returns an awsapi.CloudFormation whose calls go through inj before reaching inner.
func WrapCloudFormation(inj *Injector, inner awsapi.CloudFormation) awsapi.CloudFormation {
	return &cloudFormationClient{inj: inj, inner: inner}
}

type cloudFormationClient struct {
	inj   *Injector
	inner awsapi.CloudFormation
}

func (c *cloudFormationClient) DescribeStacks(ctx context.Context, in *cloudformation.DescribeStacksInput, opts ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	return call(c.inj, "DescribeStacks", func() (*cloudformation.DescribeStacksOutput, error) { return c.inner.DescribeStacks(ctx, in, opts...) })
}

// WrapGitHub returns an awsapi.GitHub whose calls go through inj before reaching inner.
func WrapGitHub(inj *Injector, inner awsapi.GitHub) awsapi.GitHub {
	return &githubClient{inj: inj, inner: inner}
}

type githubClient struct {
	inj   *Injector
	inner awsapi.GitHub
}

func (c *githubClient) RunAttemptStatus(ctx context.Context, repo string, runID int64, attempt int) (awsapi.RunStatus, error) {
	st, err := call(c.inj, "RunAttemptStatus", func() (*awsapi.RunStatus, error) {
		s, err := c.inner.RunAttemptStatus(ctx, repo, runID, attempt)
		return &s, err
	})
	if err != nil {
		return "", err
	}
	return *st, nil
}

func (c *githubClient) CancelRunAttempt(ctx context.Context, repo string, runID int64, attempt int) error {
	_, err := call(c.inj, "CancelRunAttempt", func() (*struct{}, error) {
		return &struct{}{}, c.inner.CancelRunAttempt(ctx, repo, runID, attempt)
	})
	return err
}
