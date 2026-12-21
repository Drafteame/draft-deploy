// Package plan implements the read-only plan command.
package plan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/pkg/aws"
	coreplan "github.com/Drafteame/draft-deploy/internal/plan"
	"github.com/Drafteame/draft-deploy/internal/resources"
	"github.com/Drafteame/draft-deploy/internal/secrets"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
	"github.com/Drafteame/draft-deploy/internal/recovery/lambdaclient"
)

type Options struct {
	ServiceDir    string
	ServiceName   string
	Stage         string
	Profile       string
	JSON          bool
	OtelConfigDir string
	// CheckRollout only validates the rollout block of service.pkl for every stage of RolloutStages, without AWS.
	CheckRollout bool
}

type ExitError struct {
	Code int
	Err  error
}

func (e ExitError) Error() string { return e.Err.Error() }
func (e ExitError) Unwrap() error { return e.Err }

func Exec(ctx context.Context, opts Options, out io.Writer) error {
	return ExecWith(ctx, opts, out, deployaction.DefaultDeps())
}

// ExecWith is Exec with the AWS configuration, the account lookup and the PKL evaluation supplied by the
// caller (the same seam as deploy.ExecWith); Exec runs it with deployaction.DefaultDeps.
func ExecWith(ctx context.Context, opts Options, out io.Writer, deps deployaction.Deps) error {
	if opts.CheckRollout {
		return CheckRollout(ctx, opts, out)
	}
	serviceDir, err := deployaction.ResolveService(opts.ServiceDir, opts.ServiceName)
	if err != nil {
		return ExitError{1, err}
	}
	cfg, err := deps.LoadAWSConfig(ctx, opts.Profile)
	if err != nil {
		return ExitError{1, err}
	}
	account, err := deps.GetAccountID(ctx, cfg)
	if err != nil {
		return ExitError{1, err}
	}
	svc, err := deps.LoadServiceConfig(ctx, serviceDir, opts.Stage, account, cfg.Region)
	if err != nil {
		return ExitError{1, err}
	}
	if err := resolveReadRole(svc, account); err != nil {
		return ExitError{1, err}
	}
	httpDesired, err := httpapi.Compile(svc)
	if err != nil {
		return ExitError{1, fmt.Errorf("compiling HTTP API: %w", err)}
	}
	if err := aws.ResolveSSMRefs(ctx, awsclient.SSM(cfg), svc.Environments()...); err != nil {
		return ExitError{1, fmt.Errorf("resolving SSM refs: %w", err)}
	}
	result := coreplan.Result{Schema: coreplan.SchemaVersion, Header: coreplan.Header{Service: svc.Name, Stage: svc.Stage, Account: account, Region: cfg.Region}}
	observedResources, resourceReadErr := observeResources(ctx, svc, cfg, account)
	if resourceReadErr != nil {
		return ExitError{1, resourceReadErr}
	}
	resourceChanges, resourceWarnings, resourceErr := coreplan.ResourceChanges(svc, observedResources)
	if resourceErr != nil {
		return ExitError{1, resourceErr}
	}
	result.SkippedFunctions = svc.Skipped
	result.Changes = append(result.Changes, resourceChanges...)
	result.Warnings = append(result.Warnings, resourceWarnings...)
	result.Warnings = append(result.Warnings, coreplan.Warning{Code: "lambda-delete-unverified", Message: "Lambda deletion is not proposed because no ownership inventory is available"})
	if opts.OtelConfigDir != "" {
		result.Warnings = append(result.Warnings, coreplan.Warning{Code: "otel-layer-unverified", Message: "generated OTel layer equivalence is not determined without publishing a layer version"})
	}
	reader := coreplan.LambdaReader{Client: lambdaclient.Lambda(cfg, nil), EventBridge: awsclient.EventBridge(cfg)}
	roles := deployer.New(cfg)
	functionKeys := make([]string, 0, len(svc.Functions))
	for key := range svc.Functions {
		functionKeys = append(functionKeys, key)
	}
	sort.Strings(functionKeys)
	// The same check as the deploy: a live Serverless schedule rule that no event declares with its ruleName
	// would run next to the one draft-deploy creates.
	if guardErr := coreplan.CheckServerlessSchedules(ctx, reader.EventBridge, svc, functionKeys); guardErr != nil {
		result.Errors = append(result.Errors, coreplan.ReadError{Resource: &coreplan.ResourceIdentity{Type: "EventBridge rule", Name: svc.Name + "-" + svc.Stage}, Operation: "Serverless schedule rules", Err: guardErr})
	}
	for key := range svc.Functions {
		desired, resolveErr := svc.ResolveFunction(key)
		if resolveErr != nil {
			return ExitError{1, resolveErr}
		}
		observed, readErr := reader.ReadLambda(ctx, desired.AWSName, desired.Alias)
		if readErr != nil {
			result.Errors = append(result.Errors, coreplan.ReadError{Resource: &coreplan.ResourceIdentity{Type: "Lambda", Name: desired.AWSName}, Operation: "Lambda", Err: readErr})
			continue
		}
		if observed.Exists {
			roleObservation := deployer.RoleObservation{
				FunctionName: desired.AWSName,
				Alias:        desired.Alias,
				LiveVersion:  observed.LiveVersion,
				SplitAlias:   observed.SplitAlias,
				Exists:       observed.Exists,
				AliasExists:  observed.LiveVersion != "",
			}
			if observed.Live != nil {
				roleObservation.CurrentRole = observed.Live.Role
			}
			if compatibilityErr := deployer.CheckRoleCompatibility(desired, roleObservation); compatibilityErr != nil {
				result.Errors = append(result.Errors, coreplan.ReadError{Resource: &coreplan.ResourceIdentity{Type: "Lambda", Name: desired.AWSName}, Operation: "execution role compatibility", Err: compatibilityErr})
				continue
			}
			if change, ok := deployer.RoleChangeOf(desired, roleObservation); ok {
				if verifyErr := roles.VerifyRoleChange(ctx, change); verifyErr != nil {
					result.Errors = append(result.Errors, coreplan.ReadError{Resource: &coreplan.ResourceIdentity{Type: "Lambda", Name: desired.AWSName}, Operation: "execution role change", Err: verifyErr})
					continue
				}
			}
		}
		change, warnings := coreplan.CompareLambda(desired, svc.Tags, observed)
		if len(change.Diffs) > 0 || change.Action == coreplan.Create {
			result.Changes = append(result.Changes, change)
		}
		if observed.AliasMissing {
			result.Changes = append(result.Changes, coreplan.AliasCreateOf(desired))
		}
		if latestChange, differs := coreplan.CompareLambdaLatest(desired, observed); differs {
			result.Changes = append(result.Changes, latestChange)
		}
		result.Warnings = append(result.Warnings, warnings...)
		resource := coreplan.ResourceIdentity{Type: "Lambda", Name: desired.AWSName}
		mappingsOn := desired.Alias
		if observed.AliasMissing {
			mappingsOn = "" // attached to the unqualified function until the deploy moves them to the alias
		}
		mappings, mappingsErr := reader.ReadEventMappings(ctx, desired.AWSName, mappingsOn)
		if mappingsErr != nil {
			result.Errors = append(result.Errors, coreplan.ReadError{Resource: &resource, Operation: "Lambda event source mappings", Err: mappingsErr})
		} else {
			var eventChanges []coreplan.Change
			var eventWarnings []coreplan.Warning
			if observed.AliasMissing {
				eventChanges, eventWarnings = coreplan.CompareEventMappingsMovingTo(desired, mappings, desired.AWSName+":"+desired.Alias)
			} else {
				eventChanges, eventWarnings = coreplan.CompareEventMappings(desired, mappings)
			}
			result.Changes = append(result.Changes, eventChanges...)
			result.Warnings = append(result.Warnings, eventWarnings...)
			if !observed.AliasMissing {
				unqualified, unqualifiedErr := reader.ReadUnqualifiedEventMappings(ctx, desired.AWSName)
				if unqualifiedErr != nil {
					result.Errors = append(result.Errors, coreplan.ReadError{Resource: &resource, Operation: "Lambda event source mappings of the unqualified function", Err: unqualifiedErr})
				} else {
					result.Warnings = append(result.Warnings, coreplan.DuplicateEventMappingWarnings(desired, mappings, unqualified)...)
				}
			}
		}
		if len(coreplan.DesiredEventRules(desired)) > 0 {
			rules, rulesErr := reader.ReadEventRules(ctx, desired)
			if rulesErr != nil {
				result.Errors = append(result.Errors, coreplan.ReadError{Resource: &resource, Operation: "EventBridge rules", Err: rulesErr})
			} else {
				policy, policyErr := reader.ReadAliasPolicy(ctx, desired.AWSName, desired.Alias)
				if policyErr != nil {
					result.Errors = append(result.Errors, coreplan.ReadError{Resource: &resource, Operation: "Lambda alias policy", Err: policyErr})
				} else {
					comparison := coreplan.CompareEventRules(desired, rules, policy)
					result.Changes = append(result.Changes, comparison.Changes...)
					result.Warnings = append(result.Warnings, comparison.Warnings...)
					result.Unchanged = append(result.Unchanged, comparison.Unchanged...)
				}
			}
		}
		result.Verifications = append(result.Verifications,
			coreplan.Verification{Resource: resource, Field: "memorySize", Supported: true},
			coreplan.Verification{Resource: resource, Field: "timeout", Supported: true},
			coreplan.Verification{Resource: resource, Field: "runtime", Supported: true},
			coreplan.Verification{Resource: resource, Field: "architecture", Supported: true},
			coreplan.Verification{Resource: resource, Field: "role", Supported: true},
			coreplan.Verification{Resource: resource, Field: "environment", Supported: true},
			coreplan.Verification{Resource: resource, Field: "layers", Supported: true},
			coreplan.Verification{Resource: resource, Field: "vpc", Supported: true},
			coreplan.Verification{Resource: resource, Field: "reservedConcurrency", Supported: true},
			coreplan.Verification{Resource: resource, Field: "provisionedConcurrency", Supported: true},
			coreplan.Verification{Resource: resource, Field: "tags", Supported: true},
			coreplan.Verification{Resource: resource, Field: "events", Supported: true},
			coreplan.Verification{Resource: resource, Field: "destinations", Supported: true},
		)
	}
	if svc.HTTPAPI != nil {
		httpClient := httpapi.NewAWSClientWithLambda(cfg, account, lambdaclient.ClassicLambda(cfg, nil))
		observed, observeErr := httpapi.Observe(ctx, httpClient, httpDesired)
		if observeErr != nil {
			changes, handled := plannedHTTPObservation(&httpDesired, observeErr)
			if handled {
				result.Changes = append(result.Changes, changes...)
			} else {
				result.Errors = append(result.Errors, coreplan.ReadError{Resource: &coreplan.ResourceIdentity{Type: "HTTP API", Name: httpDesired.Name}, Operation: "API Gateway", Err: observeErr})
			}
		} else {
			httpDesired.APIID = observed.APIID
			if httpDesired.Mapping != nil {
				httpDesired.Mapping.APIID = observed.APIID
			}
			changes, warnings := coreplan.CompareHTTP(httpDesired, observed)
			result.Changes = append(result.Changes, changes...)
			result.Warnings = append(result.Warnings, warnings...)
			result.Unchanged = append(result.Unchanged, coreplan.HTTPRoutesUnchanged(httpDesired, observed)...)
			if guardErr := httpapi.CheckReimport(ctx, httpClient, observed, httpDesired); guardErr != nil {
				result.Errors = append(result.Errors, coreplan.ReadError{Resource: &coreplan.ResourceIdentity{Type: "HTTP API", Name: httpDesired.Name}, Operation: "HTTP API reimport guard", Err: guardErr})
			}
		}
		if httpDesired.Mapping != nil {
			mappings, mappingErr := httpClient.ReadDomainMappings(ctx, httpDesired.Mapping.DomainName)
			mappingResource := coreplan.ResourceIdentity{Type: "HTTP mapping", Name: httpDesired.Mapping.DomainName + "/" + httpDesired.Mapping.Key}
			if mappingErr != nil {
				result.Errors = append(result.Errors, coreplan.ReadError{Resource: &mappingResource, Operation: "API Gateway domain mappings", Err: mappingErr})
			} else {
				for i := range mappings {
					// Name the API that owns a taken key (best effort: the id alone is still reported).
					if mappings[i].Key == httpDesired.Mapping.Key && mappings[i].APIID != httpDesired.Mapping.APIID {
						mappings[i].APIName = httpapiAPIName(ctx, httpClient, mappings[i].APIID)
					}
				}
				mappingChanges, mappingWarnings := coreplan.CompareAPIMapping(*httpDesired.Mapping, mappings)
				result.Changes = append(result.Changes, mappingChanges...)
				result.Warnings = append(result.Warnings, mappingWarnings...)
			}
			result.Verifications = append(result.Verifications,
				coreplan.Verification{Resource: mappingResource, Field: "domain", Supported: true},
				coreplan.Verification{Resource: mappingResource, Field: "mappingKey", Supported: true},
				coreplan.Verification{Resource: mappingResource, Field: "apiId", Supported: true},
				coreplan.Verification{Resource: mappingResource, Field: "stage", Supported: true},
			)
		}
		policies := map[string][]byte{}
		policyErrors := false
		for _, route := range httpDesired.Routes {
			if _, ok := policies[route.FunctionName]; ok {
				continue
			}
			policy, policyErr := reader.ReadAliasPolicy(ctx, route.FunctionName, strings.TrimPrefix(route.FunctionARN[strings.LastIndex(route.FunctionARN, ":")+1:], ""))
			if policyErr != nil {
				result.Errors = append(result.Errors, coreplan.ReadError{Resource: &coreplan.ResourceIdentity{Type: "HTTP permission", Name: route.FunctionName}, Operation: "Lambda alias policy", Err: policyErr})
				policyErrors = true
				continue
			}
			policies[route.FunctionName] = policy
		}
		if !policyErrors {
			permissionChanges, permissionWarnings, permissionUnchanged := coreplan.CompareHTTPPermissions(httpDesired, policies)
			result.Changes = append(result.Changes, permissionChanges...)
			result.Warnings = append(result.Warnings, permissionWarnings...)
			result.Unchanged = append(result.Unchanged, permissionUnchanged...)
		}
		metricsVerification := coreplan.Verification{Resource: coreplan.ResourceIdentity{Type: "HTTP stage", Name: observed.Stage}, Field: "metrics", Supported: observed.Metrics != nil}
		if !metricsVerification.Supported {
			metricsVerification.Reason = "stage metrics are not exposed by the current read adapter"
		}
		result.Verifications = append(result.Verifications, metricsVerification)
	}
	planSecrets(ctx, cfg, nil, svc, serviceDir, &result)
	result.Sort()
	if opts.JSON {
		err = coreplan.WriteJSON(out, result)
	} else {
		err = coreplan.WriteHuman(out, result)
	}
	if err != nil {
		return ExitError{1, err}
	}
	if len(result.Errors) > 0 {
		return ExitError{1, errors.New("plan failed with read errors")}
	}
	// A taken mapping key is not a difference to apply: a deploy refuses it before it writes anything, so the plan
	// fails the same way instead of reporting it as one more change.
	if err := mappingConflict(result); err != nil {
		return err
	}
	if result.HasChanges() {
		return ExitError{2, errors.New("differences detected")}
	}
	return nil
}

func plannedHTTPObservation(desired *httpapi.Desired, err error) ([]coreplan.Change, bool) {
	var missingStage *httpapi.StageNotFoundError
	if errors.As(err, &missingStage) {
		desired.APIID = missingStage.APIID
		if desired.Mapping != nil {
			desired.Mapping.APIID = missingStage.APIID
		}
	}
	if errors.Is(err, httpapi.ErrAPINotFound) {
		return []coreplan.Change{{Resource: coreplan.ResourceIdentity{Type: "HTTP API", Name: desired.Name}, Action: coreplan.Create}}, true
	}
	if desired.Owned && errors.Is(err, httpapi.ErrStageNotFound) {
		return []coreplan.Change{{Resource: coreplan.ResourceIdentity{Type: "HTTP stage", Name: desired.APIID + "/" + string(httpapi.DefaultStage)}, Action: coreplan.Create}}, true
	}
	return nil, false
}

func resolveReadRole(service *config.ServiceConfig, account string) error {
	role, err := service.EffectiveRole(account)
	if err != nil {
		return fmt.Errorf("resolving service role for plan: %w", err)
	}
	service.Role = role
	return nil
}

func observeResources(ctx context.Context, service *config.ServiceConfig, cfg awssdk.Config, account string) (map[string]coreplan.ResourceObservation, error) {
	observed := map[string]coreplan.ResourceObservation{}
	if service.Resources == nil {
		return observed, nil
	}
	if role := service.Resources.Role; role != nil && role.Resource.Ref == "" {
		name := service.ResourceName(role.Resource.Name)
		value, err := resources.NewAWSIAM(cfg).GetRole(ctx, name)
		if err != nil && !errors.Is(err, resources.ErrNotFound) {
			return nil, fmt.Errorf("reading IAM role %q: %w", name, err)
		}
		if err == nil {
			observed[name] = coreplan.ResourceObservation{Exists: true, ManagedBy: value.ManagedBy, Name: value.Name, Trust: value.Trust, Policies: value.Policies}
		}
	}
	if api := service.Resources.HTTPAPI; api != nil && api.Ref == "" {
		client := httpapi.NewAWSClientWithLambda(cfg, account, lambdaclient.ClassicLambda(cfg, nil))
		name := service.ResourceName(api.Name)
		observation, found, err := observeHTTPAPIResource(ctx, client, name)
		if err != nil {
			return nil, err
		}
		if found {
			observed[name] = observation
		}
	}
	return observed, nil
}

// observeHTTPAPIResource reads resources.httpApi with the rule deploy uses to
// find an API by name (httpapi.ResolveByName): no API with the name is not
// found, one managed by draft-deploy is observed, and an untagged one or
// several are the same typed errors and text as in deploy.
func observeHTTPAPIResource(ctx context.Context, client httpapi.APIGatewayV2, name string) (coreplan.ResourceObservation, bool, error) {
	api, found, err := httpapi.ResolveByName(ctx, client, name)
	if err != nil {
		return coreplan.ResourceObservation{}, false, err
	}
	if !found {
		return coreplan.ResourceObservation{}, false, nil
	}
	return coreplan.ResourceObservation{Exists: true, ManagedBy: api.ManagedBy, Name: api.Name}, true, nil
}

// httpapiAPIName is the name of the API with that id, or "" when it cannot be read.
func httpapiAPIName(ctx context.Context, client *httpapi.AWSClient, id string) string {
	api, err := client.GetAPI(ctx, id)
	if err != nil {
		return ""
	}
	return api.Name
}

// mappingConflict is the failure of a plan whose mapping key is taken by another API or stage (exit 1): the message names
// the key, the domain and the API that owns it, as the warning does. nil when there is no such warning.
func mappingConflict(result coreplan.Result) error {
	for _, w := range result.Warnings {
		if w.Code == coreplan.MappingConflictCode {
			return ExitError{1, errors.New(w.Message)}
		}
	}
	return nil
}

// planSecrets reports what the recoverable deploy would sync to the Secrets Manager secret of the service: key names only,
// never values. A decryption, read or refusal error is a read error, the same the deploy stops with. It never writes.
func planSecrets(ctx context.Context, cfg awssdk.Config, store secrets.Store, svc *config.ServiceConfig, serviceDir string, result *coreplan.Result) {
	if svc.Secrets == nil {
		return
	}
	resource := coreplan.ResourceIdentity{Type: "Secret", Name: svc.SecretsName()}
	desired, err := deployaction.PlanSecrets(ctx, cfg, store, svc, serviceDir)
	if err != nil {
		result.Errors = append(result.Errors, coreplan.ReadError{Resource: &resource, Operation: "secrets", Err: err})
		return
	}
	ch := desired.Changes
	if ch.Empty() {
		return
	}
	action := coreplan.Update
	if ch.Created {
		action = coreplan.Create
	}
	change := coreplan.Change{Resource: resource, Action: action}
	for _, k := range []struct {
		field string
		keys  []string
	}{{"keys.added", ch.Added}, {"keys.modified", ch.Modified}, {"keys.deleted", ch.Deleted}} {
		if len(k.keys) > 0 {
			change.Diffs = append(change.Diffs, coreplan.Difference{Field: k.field, Observed: nil, Desired: k.keys})
		}
	}
	result.Changes = append(result.Changes, change)
	if len(ch.Deleted) > 0 {
		result.Warnings = append(result.Warnings, coreplan.Warning{Resource: &resource, Code: "secret-keys-deleted-after-deploy", Message: "keys removed from the EJSON file are deleted once the deploy completes"})
	}
}
