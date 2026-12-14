package httpapi

import (
	"context"
	"errors"
	"fmt"
	"strings"

	awsutil "github.com/Drafteame/draft-deploy/internal/pkg/aws"
	"github.com/aws/smithy-go"
)

var ErrAPINotFound = errors.New("HTTP API not found")
var ErrStageNotFound = errors.New("HTTP API stage not found")

type StageNotFoundError struct {
	APIID string
	Stage string
	Err   error
}

func (e *StageNotFoundError) Error() string {
	return fmt.Sprintf("stage %q not found for API %s: %v", e.Stage, e.APIID, e.Err)
}
func (e *StageNotFoundError) Unwrap() error { return ErrStageNotFound }

// Observe resolves exactly one API and loads its default stage, routes, and
// integrations. The client owns SDK conversion and pagination primitives.
func Observe(ctx context.Context, client APIGatewayV2, desired Desired) (Observed, error) {
	api, err := resolveAPI(ctx, client, desired)
	if err != nil {
		return Observed{}, err
	}
	state, err := client.GetStage(ctx, api.ID, string(DefaultStage))
	if err != nil {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && (apiErr.ErrorCode() == string(awsutil.ErrNotFound) || apiErr.ErrorCode() == string(awsutil.ErrResourceNotFound)) {
			return Observed{}, &StageNotFoundError{APIID: api.ID, Stage: string(DefaultStage), Err: err}
		}
		return Observed{}, fmt.Errorf("reading %s stage for API %s: %w", DefaultStage, api.ID, err)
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
		state.Stage = string(DefaultStage)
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
	if desired.APIID == "" {
		// Same criterion as deploy: one API with the name, managed by draft-deploy.
		api, found, err := ResolveByName(ctx, client, desired.Name)
		if err != nil {
			return API{}, err
		}
		if !found {
			return API{}, fmt.Errorf("%w (id=%q name=%q)", ErrAPINotFound, desired.APIID, desired.Name)
		}
		return api, nil
	}
	var matches []API
	err := listAPIs(ctx, client, func(api API) {
		if api.ID == desired.APIID {
			matches = append(matches, api)
		}
	})
	if err != nil {
		return API{}, err
	}
	if len(matches) == 0 {
		return API{}, fmt.Errorf("%w (id=%q name=%q)", ErrAPINotFound, desired.APIID, desired.Name)
	}
	if len(matches) > 1 {
		return API{}, &AmbiguousAPIError{Name: desired.Name, Candidates: matches}
	}
	return matches[0], nil
}
