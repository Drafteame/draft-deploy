//go:build parity

package parity

import (
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
)

// getFunctionCarries is the AWS half of the "call diet" (docs/recovery/RATE-LIMIT.md): the deploy
// reads the tags and the reserved concurrency of a function from GetFunction (its own 100 req/s
// bucket) and no longer from ListTags and GetFunctionConcurrency (the 15 req/s control plane).
// T0 measured that GetFunction($LATEST).Tags carries the tags (scenario tags, get.tagK2). It did NOT
// measure the Concurrency block, and nothing measured that a qualified GetFunction carries them.
// MEASURED (T0): without Qualifier GetFunction carries both; with Qualifier = version or alias it carries NEITHER Tags NOR the Concurrency block, so the deploy reads them ONLY from the unqualified GetFunction.
var getFunctionCarries = Scenario{
	Name:       "getfunction_carries_tags_and_concurrency",
	Assumption: "Observation reads tags and reserved concurrency from GetFunction (call diet)",
	Doc: "Function with tag k=v and reserved concurrency 1: GetFunction($LATEST) Tags and Concurrency.ReservedConcurrentExecutions, and the same through GetFunction with Qualifier = a published version " +
		"and = an alias (the deploy does not rely on the qualified ones, they are recorded); an explicit reservation of 0 (is the Concurrency block present with 0, or absent?); " +
		"after DeleteFunctionConcurrency (the block must be absent: nil is 'no reservation'); and GetFunction Tags against ListTags right after a TagResource (the same tags at once?). " +
		"Needs lambda:ListTags in the role (without it AWS omits Tags silently: run/stackcheck.go reads ListTags on purpose; THE ROLE OF THE DEPLOY MUST HAVE IT, not measured here). " +
		"Reserved concurrency of 1 or 0 may be rejected in an account with little unreserved concurrency (the report shows it).",
	Run: func(c *Ctx) {
		name := c.Setup("getfn")
		v1 := c.PublishNew(name, "v1")
		_, err := c.Cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String(v1)})
		c.must(err, "CreateAlias")
		arn := aws.ToString(c.Latest(name).FunctionArn)
		_, err = c.Cl.TagResource(c.Ctx, &lambda.TagResourceInput{Resource: aws.String(arn), Tags: map[string]string{"k": "v"}})
		c.must(err, "TagResource")
		read := func(step string, q *string) *lambda.GetFunctionOutput {
			out, err := c.Cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: fnName(name), Qualifier: q})
			c.Err(step+".get", err)
			c.must(err, "GetFunction "+step)
			var reserved *int32
			if out.Concurrency != nil {
				reserved = out.Concurrency.ReservedConcurrentExecutions
			}
			c.Rec(step+".tagK", out.Tags["k"])
			c.Rec(step+".reserved", num(reserved))
			c.Rec(step+".concurrencyBlock", yes(out.Concurrency != nil))
			return out
		}
		l, err := c.Cl.ListTags(c.Ctx, &lambda.ListTagsInput{Resource: aws.String(arn)})
		c.must(err, "ListTags")
		c.Rec("latest.tagsEqualListTags", yes(l.Tags["k"] == read("latest_noreserve", nil).Tags["k"]))
		_, err = c.Cl.PutFunctionConcurrency(c.Ctx, &lambda.PutFunctionConcurrencyInput{FunctionName: fnName(name), ReservedConcurrentExecutions: aws.Int32(1)})
		c.Err("put1", err)
		if err == nil {
			read("latest", nil)
			read("version", aws.String(v1))
			read("alias", aws.String("live"))
		}
		_, err = c.Cl.PutFunctionConcurrency(c.Ctx, &lambda.PutFunctionConcurrencyInput{FunctionName: fnName(name), ReservedConcurrentExecutions: aws.Int32(0)})
		c.Err("put0", err)
		if err == nil {
			read("zero", nil)
		}
		_, err = c.Cl.DeleteFunctionConcurrency(c.Ctx, &lambda.DeleteFunctionConcurrencyInput{FunctionName: fnName(name)})
		c.Err("delete", err)
		read("deleted", nil)
	},
	Expect: map[string]Expectation{
		"latest_noreserve.tagK":             ex("v"), // T0 (scenario tags): GetFunction($LATEST) carries the tags
		"latest.tagsEqualListTags":          ex("yes"),
		"latest_noreserve.reserved":         ex("<nil>"),
		"latest_noreserve.concurrencyBlock": ex("no"),
		"put1.err":                          ex("ok"),
		"latest.reserved":                   ex("1"),
		"latest.tagK":                       ex("v"),
		"version.reserved":                  ex("<nil>"), // MEASURED T0: a qualified GetFunction has no Concurrency block
		"version.tagK":                      ex(""),      // MEASURED T0: a qualified GetFunction has no Tags
		"version.concurrencyBlock":          ex("no"),
		"alias.reserved":                    ex("<nil>"), // MEASURED T0
		"alias.tagK":                        ex(""),      // MEASURED T0
		"alias.concurrencyBlock":            ex("no"),
		"zero.reserved":                     ex("0"),
		"zero.concurrencyBlock":             ex("yes"),
		"delete.err":                        ex("ok"),
		"deleted.reserved":                  ex("<nil>"),
		"deleted.concurrencyBlock":          ex("no"),
	},
}
