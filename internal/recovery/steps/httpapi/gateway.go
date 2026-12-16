package httpapi

import (
	"context"
	"errors"

	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
)

// gateway runs the lease guard right before every mutating call of the HTTP API
// client (rule 5) and delegates the rest. It implements the optional interfaces
// of internal/httpapi too, because Reconcile finds them with a type assertion:
// when the wrapped client lacks one, the method behaves as Reconcile does when
// the assertion fails (skip, or an error for what cannot be skipped).
type gateway struct {
	c     apiv2.APIGatewayV2
	guard func() error
}

var (
	errNoMappingReader    = errors.New("mapping reader is unavailable")
	errNoMappingWriter    = errors.New("mapping writer is unavailable")
	errNoCreator          = errors.New("client cannot create APIs")
	errNoAuthorizerReader = errors.New("authorizer reader is unavailable")
)

// Reads.

func (g gateway) ListAPIs(ctx context.Context, token string) (apiv2.APIPage, error) {
	return g.c.ListAPIs(ctx, token)
}

func (g gateway) GetStage(ctx context.Context, apiID, stage string) (apiv2.Observed, error) {
	return g.c.GetStage(ctx, apiID, stage)
}

func (g gateway) ListRoutes(ctx context.Context, apiID, token string) (apiv2.RoutePage, error) {
	return g.c.ListRoutes(ctx, apiID, token)
}

func (g gateway) ListAuthorizers(ctx context.Context, apiID, token string) (apiv2.AuthorizerPage, error) {
	if r, ok := g.c.(apiv2.AuthorizerReader); ok {
		return r.ListAuthorizers(ctx, apiID, token)
	}
	return apiv2.AuthorizerPage{}, errNoAuthorizerReader
}

func (g gateway) GetIntegration(ctx context.Context, apiID, id string) (apiv2.ObservedIntegration, error) {
	return g.c.GetIntegration(ctx, apiID, id)
}

func (g gateway) GetAPISettings(ctx context.Context, apiID string) (map[string]any, error) {
	if r, ok := g.c.(apiv2.APISettingsReader); ok {
		return r.GetAPISettings(ctx, apiID)
	}
	return nil, nil // Observe reads settings only when the client can; Reconcile does not use them
}

func (g gateway) GetDomain(ctx context.Context, domain string) error {
	if r, ok := g.c.(apiv2.APIMappingReader); ok {
		return r.GetDomain(ctx, domain)
	}
	return errNoMappingReader
}

func (g gateway) ListAPIMappings(ctx context.Context, domain, token string) (apiv2.MappingPage, error) {
	if r, ok := g.c.(apiv2.APIMappingReader); ok {
		return r.ListAPIMappings(ctx, domain, token)
	}
	return apiv2.MappingPage{}, errNoMappingReader
}

// WaitDeploymentReady is a read poll: not guarded; skipped when unavailable.
func (g gateway) WaitDeploymentReady(ctx context.Context, apiID, deploymentID string) error {
	if w, ok := g.c.(apiv2.DeploymentReadiness); ok {
		return w.WaitDeploymentReady(ctx, apiID, deploymentID)
	}
	return nil
}

// Mutations: the guard, then the call, nothing in between.

func (g gateway) UpdateStageAutoDeploy(ctx context.Context, apiID, stage string, on bool, deploymentID string) error {
	if err := g.guard(); err != nil {
		return err
	}
	return g.c.UpdateStageAutoDeploy(ctx, apiID, stage, on, deploymentID)
}

func (g gateway) ReimportAPI(ctx context.Context, apiID string, doc []byte) ([]string, error) {
	if err := g.guard(); err != nil {
		return nil, err
	}
	return g.c.ReimportAPI(ctx, apiID, doc)
}

func (g gateway) CreateDeployment(ctx context.Context, apiID, description string) (string, error) {
	if err := g.guard(); err != nil {
		return "", err
	}
	return g.c.CreateDeployment(ctx, apiID, description)
}

func (g gateway) PromoteStage(ctx context.Context, apiID, stage, deploymentID string) error {
	if err := g.guard(); err != nil {
		return err
	}
	return g.c.PromoteStage(ctx, apiID, stage, deploymentID)
}

func (g gateway) CreateAPI(ctx context.Context, name string) (apiv2.API, error) {
	c, ok := g.c.(apiv2.APICreator)
	if !ok {
		return apiv2.API{}, errNoCreator
	}
	if err := g.guard(); err != nil {
		return apiv2.API{}, err
	}
	return c.CreateAPI(ctx, name)
}

func (g gateway) EnsureAPIStage(ctx context.Context, apiID, stage string) error {
	e, ok := g.c.(apiv2.APIStageEnsurer)
	if !ok {
		return nil // Reconcile skips it when the client cannot
	}
	if err := g.guard(); err != nil {
		return err
	}
	return e.EnsureAPIStage(ctx, apiID, stage)
}

func (g gateway) CreateAPIMapping(ctx context.Context, m apiv2.MappingSpec) (string, error) {
	w, ok := g.c.(apiv2.APIMappingWriter)
	if !ok {
		return "", errNoMappingWriter
	}
	if err := g.guard(); err != nil {
		return "", err
	}
	return w.CreateAPIMapping(ctx, m)
}

// permissions guards the Lambda permission writes of the reconcile.
type permissions struct {
	p     apiv2.LambdaPermissions
	guard func() error
}

func (p permissions) GetAliasPolicy(ctx context.Context, fn, alias string) ([]byte, error) {
	return p.p.GetAliasPolicy(ctx, fn, alias)
}

func (p permissions) AddAPIGatewayPermission(ctx context.Context, fn, alias, apiID, statementID string) error {
	if err := p.guard(); err != nil {
		return err
	}
	return p.p.AddAPIGatewayPermission(ctx, fn, alias, apiID, statementID)
}
