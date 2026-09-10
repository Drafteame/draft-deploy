package resources

import (
	"context"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type API struct{ ID, Name, ManagedBy string }

type APICreator interface {
	FindAPI(context.Context, string) ([]API, error)
	CreateAPI(context.Context, string, map[string]string) (API, error)
}

// EnsureAPI creates only explicitly managed APIs and rejects ambiguous
// recovery instead of choosing an API by name.
func EnsureAPI(ctx context.Context, client APICreator, service, stage string, spec config.ResourceSpec) (API, bool, error) {
	if spec.Ref != "" {
		return API{ID: spec.Ref}, false, nil
	}
	name := service + "-" + stage + "-" + spec.Name
	found, err := client.FindAPI(ctx, name)
	if err != nil {
		return API{}, false, fmt.Errorf("finding API %q: %w", name, err)
	}
	if len(found) > 1 {
		return API{}, false, fmt.Errorf("API %q is ambiguous: found %d candidates", name, len(found))
	}
	if len(found) == 1 {
		if found[0].ManagedBy != config.ManagedBy {
			return API{}, false, fmt.Errorf("API %q exists but is not managed by %s", name, config.ManagedBy)
		}
		return found[0], false, nil
	}
	api, err := client.CreateAPI(ctx, name, map[string]string{"managedBy": config.ManagedBy, "service": service, "stage": stage})
	if err != nil {
		return API{}, false, fmt.Errorf("creating API %q: %w", name, err)
	}
	return api, true, nil
}
