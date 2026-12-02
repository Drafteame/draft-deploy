//go:build parity

package parity

import (
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
)

var pcPutDuringInProgress = Scenario{
	Name:       "provisioned_concurrency_put_during_in_progress",
	Assumption: "PC Put while the alias PC is re-provisioning",
	Doc: "Risk: a Put of the provisioned concurrency of an alias right after the alias moved (the PC is IN_PROGRESS) is rejected by AWS (measured), " +
		"and the runtime step that does this (steps/runtime ProvisionedConcurrency) must know which. Function with v1 and v2, alias live -> v1 with PC 1 (READY); " +
		"UpdateAlias live -> v2 (the PC goes IN_PROGRESS); IMMEDIATELY Put with a CHANGED value (2): error code and HTTP status, then the status and the " +
		"requested and allocated values; then a Put with the SAME value as before the move (1) during IN_PROGRESS: error and HTTP status; then wait for READY " +
		"(6 minutes at most) and record the final status and requested value, and the RevisionIds of v1, v2, the alias and $LATEST relative to the previous reading. " +
		"MEASURED on AWS: the Put is rejected (400 InvalidParameterValueException, changed or same value) and the fake does the same by default " +
		"(fakes.Lambda.SetRejectPutDuringProvisioning(\"\") makes it accept again). A Delete during IN_PROGRESS is not measured here. The PC is deleted inside the scenario (1 or 2 units, minutes, BILLABLE if the cleanup fails).",
	Run: func(c *Ctx) {
		name := c.Setup("pcput")
		v1 := c.PublishNew(name, "v1")
		v2 := c.PublishNew(name, "v2")
		live := aws.String("live")
		_, err := c.Cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{FunctionName: fnName(name), Name: live, FunctionVersion: aws.String(v1)})
		c.must(err, "CreateAlias live")
		_, err = c.Cl.PutProvisionedConcurrencyConfig(c.Ctx, &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: live, ProvisionedConcurrentExecutions: aws.Int32(1)})
		c.Err("put_pc", err)
		c.must(err, "PutProvisionedConcurrencyConfig on the alias")
		defer c.cleanupPC(name, "live") // billable: runs on a fresh context even when the scenario one expired
		c.Rec("setup.pcStatus", string(c.waitPC(name, "live")))
		for _, q := range []string{v1, v2, "live"} {
			c.SettleQ(name, q)
		}
		c.Settle(name)
		read := func() revSet {
			rev := func(q string) string {
				out, err := c.Cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: fnName(name), Qualifier: aws.String(q)})
				c.must(err, "read "+q)
				return aws.ToString(out.Configuration.RevisionId)
			}
			al, err := c.Cl.GetAlias(c.Ctx, &lambda.GetAliasInput{FunctionName: fnName(name), Name: live})
			c.must(err, "read alias")
			return revSet{v1: rev(v1), v2: rev(v2), alias: aws.ToString(al.RevisionId), latest: c.Rev(name)}
		}
		rec := func(step string, before, after revSet) {
			c.Rec(step+".v1Revision", changed(before.v1, after.v1))
			c.Rec(step+".v2Revision", changed(before.v2, after.v2))
			c.Rec(step+".aliasRevision", changed(before.alias, after.alias))
			c.Rec(step+".latestRevision", changed(before.latest, after.latest))
		}
		put := func(step string, value int32) {
			_, err := c.Cl.PutProvisionedConcurrencyConfig(c.Ctx, &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: live, ProvisionedConcurrentExecutions: aws.Int32(value)})
			c.Err(step, err)
		}
		status := func(step string) {
			g, err := c.Cl.GetProvisionedConcurrencyConfig(c.Ctx, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: live})
			c.must(err, "GetProvisionedConcurrencyConfig")
			c.Rec(step+".pcStatus", string(g.Status))
			c.Rec(step+".requested", itoa(int(aws.ToInt32(g.RequestedProvisionedConcurrentExecutions))))
			c.Rec(step+".allocated", itoa(int(aws.ToInt32(g.AllocatedProvisionedConcurrentExecutions))))
		}
		if f := c.Tgt.Fake(); f != nil {
			f.SetProvisionedReadyAfter(5) // AWS stays IN_PROGRESS for minutes: through both Puts and the reads between them
		}
		_, err = c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: live, FunctionVersion: aws.String(v2)})
		c.Err("move", err)
		if err != nil {
			return // nothing was moved: the error code is the measurement
		}
		moved := read()
		put("put_changed", 2) // right after the move, no wait
		status("put_changed")
		put("put_same", 1)
		status("put_same")
		afterPuts := read()
		rec("puts", moved, afterPuts)
		c.waitPC(name, "live")
		status("final")
		rec("final", afterPuts, read())
	},
	// Measured on real AWS (T0 parity run): a Put during IN_PROGRESS is rejected with 400 InvalidParameterValueException, with a CHANGED and
	// with the SAME value, and the config does not change. While the Puts are rejected only the alias RevisionId moves; when the
	// re-provisioning finishes v1, v2 and the alias move. A Delete during IN_PROGRESS is NOT in this scenario: it was not measured.
	Expect: map[string]Expectation{
		"setup.pcStatus":        ex("READY"),
		"move.err":              ex("ok"),
		"put_changed.err":       ex("InvalidParameterValueException"),
		"put_changed.http":      ex("400"),
		"put_changed.pcStatus":  ex("IN_PROGRESS"),
		"put_changed.requested": ex("1"),
		"put_changed.allocated": ex("0"),
		"put_same.err":          ex("InvalidParameterValueException"),
		"put_same.http":         ex("400"),
		"put_same.pcStatus":     ex("IN_PROGRESS"),
		"put_same.requested":    ex("1"),
		"put_same.allocated":    ex("0"),
		"puts.v2Revision":       ex("same"),
		"puts.aliasRevision":    ex("changed"),
		"puts.latestRevision":   ex("same"),
		"final.pcStatus":        ex("READY"),
		"final.requested":       ex("1"),
		"final.v1Revision":      ex("changed"),
		"final.v2Revision":      ex("changed"),
		"final.aliasRevision":   ex("changed"),
	},
}
