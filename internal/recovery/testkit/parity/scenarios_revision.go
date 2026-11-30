//go:build parity

package parity

import (
	"errors"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// revisionResources are the four places a RevisionId is read from.
var revisionResources = []string{"latest", "version", "aliasFn", "alias"}

const driftAssumption = "L1/L3 drift por RevisionId"

var revisionIDOps = Scenario{
	Name:       "revision_id_changing_operations",
	Assumption: driftAssumption,
	Doc: "Que operaciones cambian el RevisionId, y de que recurso: (latest) GetFunction($LATEST), (version) GetFunction con Qualifier=version publicada, " +
		"(aliasFn) GetFunction con Qualifier=alias, (alias) GetAlias. El drift de env se basa en las claves de env mas el RevisionId de la config publicada; " +
		"incluye cambiar el valor de una variable sin cambiar las claves. El reporte arma la tabla operacion x recurso. " +
		"Cada llamada se mide tras esperar a que la funcion quede Active e inactiva (si no, el RevisionId de Pending/InProgress confundiria la medicion).",
	Run: func(c *Ctx) {
		name := c.Setup("revops")
		c.Update(name, func(in *lambda.UpdateFunctionConfigurationInput) {
			in.Environment = &types.Environment{Variables: map[string]string{"PARITY_A": "1"}}
			in.MemorySize = aws.Int32(128)
		})
		v1 := c.PublishNew(name, "v1")
		_, err := c.Cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String(v1)})
		c.must(err, "CreateAlias live")
		live := aws.String("live")
		c.SettleQ(name, v1)
		c.SettleQ(name, "live")
		var v2 string
		// idle waits for every resource that is measured: $LATEST, the published
		// versions and the alias. A version that was just published is Pending for
		// a while and its revision moves when it turns Active; that must not be
		// read as an effect of the operation.
		idle := func() {
			c.Settle(name)
			c.SettleQ(name, v1)
			c.SettleQ(name, "live")
			if v2 != "" {
				c.SettleQ(name, v2)
			}
		}
		snap := func() [4]string {
			var r [4]string
			l, err := c.Cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: fnName(name)})
			c.must(err, "snap latest")
			r[0] = aws.ToString(l.Configuration.RevisionId)
			v, err := c.Cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: fnName(name), Qualifier: aws.String(v1)})
			c.must(err, "snap version")
			r[1] = aws.ToString(v.Configuration.RevisionId)
			a, err := c.Cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: fnName(name), Qualifier: live})
			c.must(err, "snap alias function")
			r[2] = aws.ToString(a.Configuration.RevisionId)
			al, err := c.Cl.GetAlias(c.Ctx, &lambda.GetAliasInput{FunctionName: fnName(name), Name: live})
			c.must(err, "snap alias")
			r[3] = aws.ToString(al.RevisionId)
			return r
		}
		// op measures one call: revisions before, call, wait until idle, revisions after.
		op := func(step string, call func() error) {
			idle()
			before := snap()
			err := call()
			c.Err(step, err)
			if errors.Is(err, errNotModeled) {
				for _, res := range revisionResources {
					c.Rec(step+"."+res, "NOT_MODELED")
				}
				return
			}
			if err != nil {
				// A failed call measured nothing: say so instead of "no cambia".
				code, _ := errInfo(err)
				for _, res := range revisionResources {
					c.Rec(step+"."+res, "error:"+code)
				}
				return
			}
			idle()
			after := snap()
			for i, res := range revisionResources {
				c.Rec(step+"."+res, changed(before[i], after[i]))
			}
		}
		upd := func(mut func(*lambda.UpdateFunctionConfigurationInput)) func() error {
			return func() error {
				in := &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name)}
				mut(in)
				_, err := c.Cl.UpdateFunctionConfiguration(c.Ctx, in)
				return err
			}
		}
		env := func(m map[string]string) func(*lambda.UpdateFunctionConfigurationInput) {
			return func(in *lambda.UpdateFunctionConfigurationInput) { in.Environment = &types.Environment{Variables: m} }
		}
		arn := aws.ToString(c.Latest(name).FunctionArn)

		op("update_config_nothing", upd(func(*lambda.UpdateFunctionConfigurationInput) {}))
		op("update_config_same_memory", upd(func(in *lambda.UpdateFunctionConfigurationInput) { in.MemorySize = aws.Int32(128) }))
		op("update_config_memory_only", upd(func(in *lambda.UpdateFunctionConfigurationInput) { in.MemorySize = aws.Int32(192) }))
		op("update_config_env_same_keys_same_values", upd(env(map[string]string{"PARITY_A": "1"})))
		op("update_config_env_same_keys_new_value", upd(env(map[string]string{"PARITY_A": "2"})))
		op("update_config_env_same_keys_same_length_value", upd(env(map[string]string{"PARITY_A": "3"})))
		op("update_config_env_new_key", upd(env(map[string]string{"PARITY_A": "3", "PARITY_B": "1"})))
		op("update_code_new_bytes", func() error {
			_, err := c.Cl.UpdateFunctionCode(c.Ctx, &lambda.UpdateFunctionCodeInput{FunctionName: fnName(name), ZipFile: Code("n1")})
			return err
		})
		op("update_code_same_bytes", func() error {
			_, err := c.Cl.UpdateFunctionCode(c.Ctx, &lambda.UpdateFunctionCodeInput{FunctionName: fnName(name), ZipFile: Code("n1")})
			return err
		})
		op("publish_version_with_changes", func() error {
			out, err := c.Cl.PublishVersion(c.Ctx, &lambda.PublishVersionInput{FunctionName: fnName(name), Description: aws.String("v2")})
			if err == nil {
				v2 = aws.ToString(out.Version)
			}
			return err
		})
		op("publish_version_unchanged", func() error {
			_, err := c.Cl.PublishVersion(c.Ctx, &lambda.PublishVersionInput{FunctionName: fnName(name)})
			return err
		})
		op("tag_resource", func() error {
			_, err := c.Cl.TagResource(c.Ctx, &lambda.TagResourceInput{Resource: aws.String(arn), Tags: map[string]string{"k1": "v1"}})
			return err
		})
		op("untag_resource", func() error {
			_, err := c.Cl.UntagResource(c.Ctx, &lambda.UntagResourceInput{Resource: aws.String(arn), TagKeys: []string{"k1"}})
			return err
		})
		op("put_function_concurrency", func() error {
			_, err := c.Cl.PutFunctionConcurrency(c.Ctx, &lambda.PutFunctionConcurrencyInput{FunctionName: fnName(name), ReservedConcurrentExecutions: aws.Int32(1)})
			return err
		})
		op("delete_function_concurrency", func() error {
			_, err := c.Cl.DeleteFunctionConcurrency(c.Ctx, &lambda.DeleteFunctionConcurrencyInput{FunctionName: fnName(name)})
			return err
		})
		op("put_event_invoke_config", func() error {
			_, err := c.Cl.PutFunctionEventInvokeConfig(c.Ctx, &lambda.PutFunctionEventInvokeConfigInput{FunctionName: fnName(name), MaximumRetryAttempts: aws.Int32(0)})
			return err
		})
		op("delete_event_invoke_config", func() error {
			_, err := c.Cl.DeleteFunctionEventInvokeConfig(c.Ctx, &lambda.DeleteFunctionEventInvokeConfigInput{FunctionName: fnName(name)})
			return err
		})
		provOn := false
		// Provisioned concurrency is billed while it exists: delete it on a fresh
		// context (the scenario one may have expired, which is the case the
		// timeouts exist for) and report a failure loudly.
		defer func() {
			if provOn {
				c.cleanupPC(name, "live")
			}
		}()
		// unconfirmed: measure. PutFunctionEventInvokeConfig with Qualifier=alias (only the
		// call without qualifier was measured); the config is deleted right after.
		op("put_event_invoke_config_alias", func() error {
			_, err := c.Cl.PutFunctionEventInvokeConfig(c.Ctx, &lambda.PutFunctionEventInvokeConfigInput{FunctionName: fnName(name), Qualifier: live, MaximumRetryAttempts: aws.Int32(0)})
			return err
		})
		op("delete_event_invoke_config_alias", func() error {
			_, err := c.Cl.DeleteFunctionEventInvokeConfig(c.Ctx, &lambda.DeleteFunctionEventInvokeConfigInput{FunctionName: fnName(name), Qualifier: live})
			return err
		})
		op("put_provisioned_concurrency_alias", func() error {
			_, err := c.Cl.PutProvisionedConcurrencyConfig(c.Ctx, &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: live, ProvisionedConcurrentExecutions: aws.Int32(1)})
			provOn = err == nil
			if err == nil {
				deadline := time.Now().Add(6 * time.Minute)
				for time.Now().Before(deadline) && c.Ctx.Err() == nil {
					g, gerr := c.Cl.GetProvisionedConcurrencyConfig(c.Ctx, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: live})
					if gerr != nil || g.Status != types.ProvisionedConcurrencyStatusEnumInProgress {
						break
					}
					time.Sleep(5 * time.Second)
				}
			}
			return err
		})
		op("delete_provisioned_concurrency_alias", func() error {
			_, err := c.Cl.DeleteProvisionedConcurrencyConfig(c.Ctx, &lambda.DeleteProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: live})
			provOn = err != nil // keep it set so the deferred delete retries and a failure is visible
			return err
		})
		op("add_permission", func() error {
			_, err := c.Cl.AddPermission(c.Ctx, c.perm(name, "p1", nil, nil))
			return err
		})
		op("remove_permission", func() error {
			_, err := c.Cl.RemovePermission(c.Ctx, &lambda.RemovePermissionInput{FunctionName: fnName(name), StatementId: aws.String("p1")})
			return err
		})
		op("add_permission_qualified_alias", func() error {
			_, err := c.Cl.AddPermission(c.Ctx, c.perm(name, "p2", nil, live))
			return err
		})
		op("remove_permission_qualified_alias", func() error {
			_, err := c.Cl.RemovePermission(c.Ctx, &lambda.RemovePermissionInput{FunctionName: fnName(name), StatementId: aws.String("p2"), Qualifier: live})
			return err
		})
		op("update_alias_routing", func() error {
			_, err := c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: live,
				RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{v2: 0.1}}})
			return err
		})
		op("update_alias_clear_routing", func() error {
			_, err := c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: live,
				RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{}}})
			return err
		})
		op("create_alias_other", func() error {
			_, err := c.Cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{FunctionName: fnName(name), Name: aws.String("other"), FunctionVersion: aws.String(v1)})
			return err
		})
	},
	// Beliefs, none verified by this scenario (it aborted in T0 run 19bf12f0 on the
	// environment key bug): code, configuration, publication and alias changes move
	// the revision; so do tags and concurrency (the T0 run showed that for tags and
	// reserved/provisioned concurrency Put in their own scenarios); the
	// asynchronous invocation config is not known to.
	Expect: map[string]Expectation{
		"update_config_memory_only.latest":             unsure("changed"),
		"update_config_env_same_keys_new_value.latest": unsure("changed"),
		"update_code_new_bytes.latest":                 unsure("changed"),
		"tag_resource.latest":                          unsure("changed"),
		"untag_resource.latest":                        unsure("changed"),
		"put_function_concurrency.latest":              unsure("changed"),
		"delete_function_concurrency.latest":           unsure("changed"),
		"put_event_invoke_config.latest":               unsure("same"),
		"delete_event_invoke_config.latest":            unsure("same"),
		"put_provisioned_concurrency_alias.latest":     unsure("changed"),
		// T0 run d15f566a: provisioned concurrency on an alias moves the version the alias points to, not the alias.
		"put_provisioned_concurrency_alias.version":    ex("changed"),
		"put_provisioned_concurrency_alias.aliasFn":    ex("changed"),
		"put_provisioned_concurrency_alias.alias":      ex("same"),
		"delete_provisioned_concurrency_alias.latest":  ex("changed"),
		"delete_provisioned_concurrency_alias.version": ex("changed"),
		"delete_provisioned_concurrency_alias.aliasFn": ex("changed"),
		"delete_provisioned_concurrency_alias.alias":   ex("same"),
		// T0 run d15f566a: a qualified permission moves the alias, nothing else.
		"add_permission_qualified_alias.latest":    ex("same"),
		"add_permission_qualified_alias.alias":     ex("changed"),
		"remove_permission_qualified_alias.latest": ex("same"),
		"remove_permission_qualified_alias.alias":  ex("changed"),
		"update_alias_routing.alias":               unsure("changed"),
		"put_event_invoke_config_alias.latest":     unsure("same"),
		"put_event_invoke_config_alias.version":    unsure("same"),
		"put_event_invoke_config_alias.aliasFn":    unsure("same"),
		"put_event_invoke_config_alias.alias":      unsure("same"),
		"update_alias_routing.latest":              unsure("same"),
		"add_permission.latest":                    unsure("same"), // T0 run 19bf12f0: update_with_pre_permission_revision accepted the old RevisionId
	},
}
