//go:build parity

package parity

import (
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// pause is a real wait on AWS (asynchronous effects need wall-clock time); the
// fake has no asynchronous effects, so it does not wait.
func (c *Ctx) pause(d time.Duration) {
	if c.Tgt.Fake() == nil {
		time.Sleep(d)
	}
}

// StableAfterSettle reads $LATEST twice more after the settled state, 3 s apart
// on AWS, and says whether the RevisionId stayed the one read right after settled.
// The fake settles by reads, so it is stable by construction (unconfirmed: measure).
func (c *Ctx) StableAfterSettle(name string, settled *types.FunctionConfiguration) string {
	c.T.Helper()
	want := aws.ToString(settled.RevisionId)
	stable := true
	for range 2 {
		c.pause(3 * time.Second)
		if aws.ToString(c.Latest(name).RevisionId) != want {
			stable = false
		}
	}
	return yes(stable)
}

// pcStatus reads the status of the provisioned concurrency of a qualifier.
func (c *Ctx) pcStatus(name, qualifier string) types.ProvisionedConcurrencyStatusEnum {
	c.T.Helper()
	g, err := c.Cl.GetProvisionedConcurrencyConfig(c.Ctx, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: aws.String(qualifier)})
	c.must(err, "GetProvisionedConcurrencyConfig")
	return g.Status
}

// waitPC polls until the provisioned concurrency of a qualifier is not
// IN_PROGRESS (6 minutes at most) and returns its status.
func (c *Ctx) waitPC(name, qualifier string) types.ProvisionedConcurrencyStatusEnum {
	c.T.Helper()
	deadline := time.Now().Add(6 * time.Minute)
	for {
		st := c.pcStatus(name, qualifier)
		if st != types.ProvisionedConcurrencyStatusEnumInProgress || time.Now().After(deadline) || c.Ctx.Err() != nil {
			return st
		}
		c.pause(5 * time.Second)
	}
}

// revSet is the RevisionId of the four places of the scenario.
type revSet struct{ v1, v2, alias, latest string }

var pcMove = Scenario{
	Name:       "provisioned_concurrency_alias_move",
	Assumption: driftAssumption,
	Doc: "Riesgo: mover un alias que tiene provisioned concurrency reasigna la PC a la version nueva y cambia el RevisionId de la version de forma asincrona. " +
		"Funcion con v1 y v2, alias live -> v1 con PC 1 (se espera READY); UpdateAlias live -> v2; se registran los RevisionId de v1, v2, el alias y $LATEST " +
		"justo despues de la llamada, cuando la PC del alias queda READY y ~3 s despues, cada uno 'same'/'changed' respecto de la lectura anterior. " +
		"El fake modela lo medido en T0 run 272be83e (la PC vuelve a IN_PROGRESS y los RevisionId se mueven al quedar READY). La PC se borra dentro del escenario (1 unidad, minutos).",
	Run: func(c *Ctx) {
		name := c.Setup("pcmove")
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
			c.SettleQ(name, q) // a version that was just published is Pending and its revision moves when it turns Active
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
		base := read()
		_, err = c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: live, FunctionVersion: aws.String(v2)})
		c.Err("move", err)
		if err != nil {
			return // nothing was moved: the error code is the measurement
		}
		immediate := read()
		rec("move", base, immediate)
		c.Rec("move.pcStatus", string(c.pcStatus(name, "live")))
		c.Rec("move.aliasVersionIsV2", yes(aliasVersion(c, name) == v2))
		c.Rec("move_ready.pcStatus", string(c.waitPC(name, "live")))
		ready := read()
		rec("move_ready", immediate, ready)
		c.pause(3 * time.Second)
		rec("move_later", ready, read())
	},
	// Measured against AWS in T0 run 272be83e. Moving the alias re-provisions the PC for the new version
	// (IN_PROGRESS, about 3 minutes) and moves the RevisionId of the new version right after the call; when the PC
	// is READY again the RevisionIds of the alias, v1 and v2 move. $LATEST never moves.
	Expect: map[string]Expectation{
		"setup.pcStatus":            ex("READY"),
		"move.err":                  ex("ok"),
		"move.aliasRevision":        ex("changed"),
		"move.v1Revision":           ex("same"),
		"move.v2Revision":           ex("changed"),
		"move.latestRevision":       ex("same"),
		"move.pcStatus":             ex("IN_PROGRESS"),
		"move_ready.pcStatus":       ex("READY"),
		"move_ready.v1Revision":     ex("changed"),
		"move_ready.v2Revision":     ex("changed"),
		"move_ready.aliasRevision":  ex("changed"),
		"move_ready.latestRevision": ex("same"),
		"move_later.v1Revision":     ex("same"),
		"move_later.v2Revision":     ex("same"),
		"move_later.aliasRevision":  ex("same"),
		"move_later.latestRevision": ex("same"),
	},
}

// aliasVersion reads the version the alias points to.
func aliasVersion(c *Ctx, name string) string {
	al, err := c.Cl.GetAlias(c.Ctx, &lambda.GetAliasInput{FunctionName: fnName(name), Name: aws.String("live")})
	c.must(err, "GetAlias")
	return aws.ToString(al.FunctionVersion)
}
