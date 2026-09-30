package aws

import (
	"context"
	"fmt"
	"sort"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

const ssmPrefix = "ssm:"

// ssmBatchSize is the maximum number of names GetParameters accepts per call.
const ssmBatchSize = 10

// SSMParameterGetter is the subset of the SSM client used to resolve refs.
type SSMParameterGetter interface {
	GetParameters(ctx context.Context, params *ssm.GetParametersInput, optFns ...func(*ssm.Options)) (*ssm.GetParametersOutput, error)
}

// ResolveSSMRefs replaces, in place, every "ssm:<name>" value in each env with
// the decrypted parameter value. Values without the prefix are left unchanged.
// Each distinct parameter is fetched once, in batches of up to ten names.
func ResolveSSMRefs(ctx context.Context, client SSMParameterGetter, envs ...map[string]string) error {
	names := ssmRefNames(envs)
	if len(names) == 0 {
		return nil
	}

	values := make(map[string]string, len(names))
	for start := 0; start < len(names); start += ssmBatchSize {
		batch := names[start:min(start+ssmBatchSize, len(names))]

		out, err := client.GetParameters(ctx, &ssm.GetParametersInput{
			Names:          batch,
			WithDecryption: awssdk.Bool(true),
		})
		if err != nil {
			return fmt.Errorf("resolving SSM parameters %s: %w", strings.Join(batch, ", "), err)
		}
		if len(out.InvalidParameters) > 0 {
			return fmt.Errorf("resolving SSM parameters: not found: %s", strings.Join(out.InvalidParameters, ", "))
		}

		for _, param := range out.Parameters {
			value := awssdk.ToString(param.Value)
			values[awssdk.ToString(param.Name)+awssdk.ToString(param.Selector)] = value
			if arn := awssdk.ToString(param.ARN); arn != "" {
				values[arn+awssdk.ToString(param.Selector)] = value
			}
		}
	}

	for _, env := range envs {
		for k, v := range env {
			name, ok := strings.CutPrefix(v, ssmPrefix)
			if !ok {
				continue
			}
			value, found := values[name]
			if !found {
				return fmt.Errorf("resolving SSM parameter %s: missing from GetParameters response", name)
			}
			env[k] = value
		}
	}

	return nil
}

// ssmRefNames returns the distinct parameter names referenced by envs, sorted
// so batches are deterministic.
func ssmRefNames(envs []map[string]string) []string {
	seen := map[string]bool{}
	var names []string
	for _, env := range envs {
		for _, v := range env {
			name, ok := strings.CutPrefix(v, ssmPrefix)
			if !ok || seen[name] {
				continue
			}
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}
