package httpapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/config"
)

var (
	// ErrAmbiguousAPI means more than one HTTP API carries the name.
	ErrAmbiguousAPI = errors.New("ambiguous HTTP API")
	// ErrAPINotManaged means the only API with the name was not created by
	// draft-deploy. Naming it by apiId is the way to keep it.
	ErrAPINotManaged = errors.New("HTTP API is not managed by draft-deploy")
)

// AmbiguousAPIError lists every API that carries the name.
type AmbiguousAPIError struct {
	Name       string
	Candidates []API
}

func (e *AmbiguousAPIError) Error() string {
	return fmt.Sprintf("ambiguous HTTP API %q: candidates=%v", e.Name, e.Candidates)
}
func (e *AmbiguousAPIError) Unwrap() error { return ErrAmbiguousAPI }

// UnmanagedAPIError is the rejection of an existing API without the
// managedBy=draft-deploy tag.
type UnmanagedAPIError struct{ Name string }

func (e *UnmanagedAPIError) Error() string {
	return fmt.Sprintf("HTTP API %q exists but is not managed by %s", e.Name, config.ManagedBy)
}
func (e *UnmanagedAPIError) Unwrap() error { return ErrAPINotManaged }

func listAPIs(ctx context.Context, client APIGatewayV2, visit func(API)) error {
	for token := ""; ; {
		page, err := client.ListAPIs(ctx, token)
		if err != nil {
			return fmt.Errorf("listing HTTP APIs: %w", err)
		}
		for _, api := range page.Items {
			visit(api)
		}
		if page.Next == "" {
			return nil
		}
		token = page.Next
	}
}

// ResolveByName is the one rule that finds an API without an apiId, used by
// plan and by deploy so they never disagree: no API with the name is (nil,
// false), several are an AmbiguousAPIError, and a single one is returned only
// when it carries the managedBy=draft-deploy tag; otherwise it is an
// UnmanagedAPIError. It does not adopt an untagged API: naming it by apiId is
// the way to keep an existing one.
func ResolveByName(ctx context.Context, client APIGatewayV2, name string) (API, bool, error) {
	var matches []API
	if err := listAPIs(ctx, client, func(api API) {
		if api.Name == name {
			matches = append(matches, api)
		}
	}); err != nil {
		return API{}, false, err
	}
	switch {
	case len(matches) == 0:
		return API{}, false, nil
	case len(matches) > 1:
		return API{}, false, &AmbiguousAPIError{Name: name, Candidates: matches}
	}
	if matches[0].ManagedBy != config.ManagedBy {
		return API{}, false, &UnmanagedAPIError{Name: name}
	}
	return matches[0], true, nil
}
