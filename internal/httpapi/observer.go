package httpapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

var ErrAPINotFound = errors.New("HTTP API not found")

// Observe resolves exactly one API and loads its default stage, routes, and
// integrations. The client owns SDK conversion and pagination primitives.
func Observe(ctx context.Context, client APIGatewayV2, desired Desired) (Observed, error) {
	api, err := resolveAPI(ctx, client, desired)
	if err != nil {
		return Observed{}, err
	}
	state, err := client.GetStage(ctx, api.ID, "$default")
	if err != nil {
		return Observed{}, fmt.Errorf("reading $default stage for API %s: %w", api.ID, err)
	}
	state.APIID, state.Name = api.ID, api.Name
	state.OwnershipConfirmed = desired.APIID != ""
	if settings, ok := client.(APISettingsReader); ok {
		cors, err := settings.GetAPISettings(ctx, api.ID)
		if err != nil {
			return Observed{}, fmt.Errorf("reading API %s settings: %w", api.ID, err)
		}
		state.CORS, state.CORSObserved = cors, true
	}
	if state.Stage == "" {
		state.Stage = "$default"
	}

	var token string
	for {
		page, err := client.ListRoutes(ctx, api.ID, token)
		if err != nil {
			return Observed{}, fmt.Errorf("reading routes for API %s: %w", api.ID, err)
		}
		for _, route := range page.Items {
			state.Routes = append(state.Routes, route)
			if route.Target == "" {
				return Observed{}, fmt.Errorf("route %s has no integration target", route.RouteKey)
			}
			integrationID := strings.TrimPrefix(route.Target, "integrations/")
			if integrationID == route.Target || integrationID == "" {
				return Observed{}, fmt.Errorf("route %s has invalid integration target %q", route.RouteKey, route.Target)
			}
			integration, err := client.GetIntegration(ctx, api.ID, integrationID)
			if err != nil {
				return Observed{}, fmt.Errorf("reading integration %s for route %s: %w", integrationID, route.RouteKey, err)
			}
			state.Integrations = append(state.Integrations, integration)
		}
		if page.Next == "" {
			break
		}
		token = page.Next
	}
	return state, nil
}

func resolveAPI(ctx context.Context, client APIGatewayV2, desired Desired) (API, error) {
	var matches []API
	var token string
	for {
		page, err := client.ListAPIs(ctx, token)
		if err != nil {
			return API{}, fmt.Errorf("listing HTTP APIs: %w", err)
		}
		for _, api := range page.Items {
			if desired.APIID != "" && api.ID == desired.APIID || desired.APIID == "" && api.Name == desired.Name {
				matches = append(matches, api)
			}
		}
		if page.Next == "" {
			break
		}
		token = page.Next
	}
	if len(matches) == 0 {
		return API{}, fmt.Errorf("%w (id=%q name=%q)", ErrAPINotFound, desired.APIID, desired.Name)
	}
	if len(matches) > 1 {
		return API{}, fmt.Errorf("ambiguous HTTP API %q: candidates=%v", desired.Name, matches)
	}
	return matches[0], nil
}
