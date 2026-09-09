package httpapi

import (
	"context"
	"fmt"
)

const KnownCFNTagsWarning = "Unable to update tags: Invalid tag key. Tag keys cannot start with 'aws:' (case insensitive) Ignoring."

// ReimportApi imports the desired definition and rejects every warning except
// the single warning known to be caused by CFN managed tags on adopted APIs.
func ReimportApi(ctx context.Context, client APIGatewayV2, desired Desired, adopted bool) error {
	warnings, err := client.ReimportAPI(ctx, desired.APIID, desired.OpenAPI)
	if err != nil {
		return fmt.Errorf("reimporting API %s: %w", desired.APIID, err)
	}
	for _, warning := range warnings {
		if adopted && warning == KnownCFNTagsWarning {
			continue
		}
		return fmt.Errorf("reimporting API %s returned unexpected warning: %s", desired.APIID, warning)
	}
	return nil
}
