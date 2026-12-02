//go:build parity

package parity

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

const (
	instant = "El fake crea la funcion directamente en Active y no informa LastUpdateStatus de una funcion recien creada (las actualizaciones si pasan por InProgress)."
)

// Scenarios is the table of the suite.
func Scenarios() []Scenario {
	return []Scenario{
		createFunction, createDuplicate, defaultsNormalization,
		updateCode, updateConfig, updateInProgressConflict,
		publishVersion, publishStale, versionImmutable,
		aliasLifecycle, aliasRouting, aliasErrors,
		reservedConcurrency, provisionedConcurrency, pcMove, pcPutDuringInProgress, getFunctionCarries,
		permissionsRevision, permissionsQualifier, permissionsDuplicate, revisionIDOps,
		tags, deleteFunction, listVersionsPaging,
		notFoundErrors, staleRevision412, validationErrors,
		tooManyRequests, resourceInUse, statesNotProvocable,
	}
}

var createFunction = Scenario{
	Name: "create_function_state",
	Doc:  "CreateFunction: Pending -> Active, LastUpdateStatus, version, defaults del response.",
	Run: func(c *Ctx) {
		name := c.Tgt.NewName(c.T, "create")
		out, err := c.Create(name, nil)
		c.Err("create", err)
		c.must(err, "CreateFunction")
		c.Rec("create.state", string(out.State))
		c.Rec("create.lastUpdateStatus", string(out.LastUpdateStatus))
		c.Rec("create.version", str(out.Version))
		c.Rec("create.revisionId", present(out.RevisionId))
		c.Rec("create.codeSha256", present(out.CodeSha256))
		c.Rec("create.runtime", string(out.Runtime))
		c.Rec("create.memory", num(out.MemorySize))
		c.Rec("create.timeout", num(out.Timeout))
		c.Rec("create.packageType", string(out.PackageType))
		c.Rec("create.architectures", archs(out.Architectures))
		cfg := c.Settle(name)
		c.Rec("settled.state", string(cfg.State))
		c.Rec("settled.lastUpdateStatus", string(cfg.LastUpdateStatus))
		c.Rec("settled.revisionIdChanged", changed(aws.ToString(out.RevisionId), aws.ToString(cfg.RevisionId)))
	},
	Expect: map[string]Expectation{
		"create.err":                ex("ok"),
		"create.state":              ex("Pending"),
		"create.lastUpdateStatus":   unsure(""),
		"create.version":            ex("$LATEST"),
		"create.revisionId":         ex("set"),
		"create.codeSha256":         ex("set"),
		"create.memory":             ex("128"),
		"create.timeout":            ex("3"),
		"create.packageType":        ex("Zip"),
		"create.architectures":      ex("x86_64"),
		"settled.state":             ex("Active"),
		"settled.lastUpdateStatus":  ex("Successful"),
		"settled.revisionIdChanged": unsure("changed"),
	},
	KnownFake: map[string]Known{
		"create.state":              {FakeVal: "Active", Reason: "El fake devuelve Active al crear; AWS devuelve Pending hasta que termina de crear. " + instant},
		"create.memory":             {FakeVal: "<nil>", Reason: "El fake no aplica el default MemorySize=128 cuando no se pide."},
		"create.timeout":            {FakeVal: "<nil>", Reason: "El fake no aplica el default Timeout=3 cuando no se pide."},
		"create.packageType":        {FakeVal: "", Reason: "El fake no completa PackageType=Zip."},
		"create.architectures":      {FakeVal: "<none>", Reason: "El fake no aplica el default x86_64 cuando no se pide arquitectura."},
		"settled.lastUpdateStatus":  {FakeVal: "", Reason: instant},
		"settled.revisionIdChanged": {FakeVal: "same", Reason: "AWS puede cambiar el RevisionId al pasar de Pending a Active; el fake no."},
	},
}

var createDuplicate = Scenario{
	Name: "create_duplicate_409",
	Doc:  "CreateFunction con un nombre que ya existe: 409 ResourceConflictException.",
	Run: func(c *Ctx) {
		name := c.Setup("dup")
		_, err := c.Create(name, nil)
		c.Err("create_again", err)
	},
	Expect: map[string]Expectation{
		"create_again.err":  ex("ResourceConflictException"),
		"create_again.http": ex("409"),
	},
}

var defaultsNormalization = Scenario{
	Name:       "defaults_normalization",
	Assumption: "X3",
	Doc:        "Supuesto no verificado de X3: los defaults que AWS devuelve para campos no pedidos (almacenamiento efimero 512, tracing PassThrough, SnapStart None).",
	Run: func(c *Ctx) {
		name := c.Setup("defaults")
		cfg := c.Latest(name)
		if cfg.EphemeralStorage != nil {
			c.Rec("get.ephemeralStorage", num(cfg.EphemeralStorage.Size))
		} else {
			c.Rec("get.ephemeralStorage", "<nil>")
		}
		if cfg.TracingConfig != nil {
			c.Rec("get.tracingMode", string(cfg.TracingConfig.Mode))
		} else {
			c.Rec("get.tracingMode", "<nil>")
		}
		if cfg.SnapStart != nil {
			c.Rec("get.snapStartApplyOn", string(cfg.SnapStart.ApplyOn))
		} else {
			c.Rec("get.snapStartApplyOn", "<nil>")
		}
		if cfg.LoggingConfig != nil {
			c.Rec("get.logFormat", string(cfg.LoggingConfig.LogFormat))
		} else {
			c.Rec("get.logFormat", "<nil>")
		}
		c.Rec("get.environment", envVars(cfg))
		c.Rec("get.layers", itoa(len(cfg.Layers)))
		c.Rec("get.architectures", archs(cfg.Architectures))
	},
	Expect: map[string]Expectation{
		"get.ephemeralStorage": unsure("512"),
		"get.tracingMode":      unsure("PassThrough"),
		"get.snapStartApplyOn": unsure("None"),
		"get.logFormat":        unsure("Text"),
		"get.environment":      unsure("<nil>"),
		"get.layers":           ex("0"),
		"get.architectures":    ex("x86_64"),
	},
	KnownFake: map[string]Known{
		"get.ephemeralStorage": {FakeVal: "<nil>", Reason: "El fake no completa el default (devuelve nil); X3 normaliza 512 por su cuenta."},
		"get.tracingMode":      {FakeVal: "<nil>", Reason: "El fake no completa el default PassThrough."},
		"get.snapStartApplyOn": {FakeVal: "<nil>", Reason: "El fake no completa el default None."},
		"get.logFormat":        {FakeVal: "<nil>", Reason: "El fake no modela LoggingConfig."},
		"get.architectures":    {FakeVal: "<none>", Reason: "El fake no completa x86_64."},
	},
}

var updateCode = Scenario{
	Name: "update_code",
	Doc:  "UpdateFunctionCode: cambia CodeSha256 y RevisionId, LastUpdateStatus InProgress; con Publish devuelve la version.",
	Run: func(c *Ctx) {
		name := c.Setup("code")
		before := c.Latest(name)
		out, err := c.Cl.UpdateFunctionCode(c.Ctx, &lambda.UpdateFunctionCodeInput{FunctionName: fnName(name), ZipFile: Code("b")})
		c.Err("update", err)
		c.must(err, "UpdateFunctionCode")
		c.Rec("update.codeSha256", changed(aws.ToString(before.CodeSha256), aws.ToString(out.CodeSha256)))
		c.Rec("update.revisionId", changed(aws.ToString(before.RevisionId), aws.ToString(out.RevisionId)))
		c.Rec("update.version", str(out.Version))
		c.Rec("update.lastUpdateStatus", string(out.LastUpdateStatus))
		cfg := c.Settle(name)
		c.Rec("settled.lastUpdateStatus", string(cfg.LastUpdateStatus))
		c.Rec("settled.codeSha256", changed(aws.ToString(before.CodeSha256), aws.ToString(cfg.CodeSha256)))
		// Does the RevisionId move between the InProgress response and the settled state?
		c.Rec("settled.revisionId", changed(aws.ToString(before.RevisionId), aws.ToString(cfg.RevisionId)))
		c.Rec("settled.revisionEqualsResponse", yes(aws.ToString(out.RevisionId) == aws.ToString(cfg.RevisionId)))
		// unconfirmed: measure. Two more reads (3 s apart on AWS): does the settled RevisionId stay?
		c.Rec("settled.stable", c.StableAfterSettle(name, cfg))
		afterRev := aws.ToString(cfg.RevisionId)
		// Same bytes again: the hash stays; does the revision move?
		out2, err := c.Cl.UpdateFunctionCode(c.Ctx, &lambda.UpdateFunctionCodeInput{FunctionName: fnName(name), ZipFile: Code("b")})
		c.Err("update_same", err)
		c.must(err, "UpdateFunctionCode same")
		c.Rec("update_same.codeSha256", changed(aws.ToString(cfg.CodeSha256), aws.ToString(out2.CodeSha256)))
		c.Rec("update_same.revisionId", changed(afterRev, aws.ToString(out2.RevisionId)))
		c.Settle(name)
		// Publish in the same call.
		out3, err := c.Cl.UpdateFunctionCode(c.Ctx, &lambda.UpdateFunctionCodeInput{FunctionName: fnName(name), ZipFile: Code("c"), Publish: true})
		c.Err("update_publish", err)
		c.must(err, "UpdateFunctionCode publish")
		c.Rec("update_publish.version", str(out3.Version))
	},
	Expect: map[string]Expectation{
		"update.err":               ex("ok"),
		"update.codeSha256":        ex("changed"),
		"update.revisionId":        ex("changed"),
		"update.version":           ex("$LATEST"),
		"update.lastUpdateStatus":  ex("InProgress"),
		"settled.lastUpdateStatus": ex("Successful"),
		"settled.codeSha256":       ex("changed"),
		// Measured in T0 run d15f566a: the settled RevisionId differs from the one of
		// the response, so production chains the settled one (steps/lambda).
		"settled.revisionId":             ex("changed"),
		"settled.revisionEqualsResponse": ex("no"),      // T0 run d15f566a: fake=yes aws=no (the settled RevisionId is not the one of the response)
		"settled.stable":                 unsure("yes"), // unconfirmed: measure
		"update_same.codeSha256":         ex("same"),
		"update_same.revisionId":         unsure("changed"),
		"update_publish.version":         ex("1"),
	},
}

var updateConfig = Scenario{
	Name: "update_config",
	Doc:  "UpdateFunctionConfiguration: campos pedidos cambian, el resto se conserva; RevisionId cambia.",
	Run: func(c *Ctx) {
		name := c.Setup("config")
		before := c.Latest(name)
		out, err := c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{
			FunctionName: fnName(name),
			MemorySize:   aws.Int32(256),
			Timeout:      aws.Int32(5),
			Description:  aws.String("parity"),
			Environment:  &types.Environment{Variables: map[string]string{"PARITY_A": "b"}},
		})
		c.Err("update", err)
		c.must(err, "UpdateFunctionConfiguration")
		c.Rec("update.memory", num(out.MemorySize))
		c.Rec("update.timeout", num(out.Timeout))
		c.Rec("update.description", str(out.Description))
		c.Rec("update.environment", envVars(&types.FunctionConfiguration{Environment: out.Environment}))
		c.Rec("update.handlerKept", yes(aws.ToString(out.Handler) == aws.ToString(before.Handler)))
		c.Rec("update.runtimeKept", yes(out.Runtime == before.Runtime))
		c.Rec("update.revisionId", changed(aws.ToString(before.RevisionId), aws.ToString(out.RevisionId)))
		c.Rec("update.lastUpdateStatus", string(out.LastUpdateStatus))
		cfg := c.Settle(name)
		c.Rec("settled.lastUpdateStatus", string(cfg.LastUpdateStatus))
		c.Rec("settled.memory", num(cfg.MemorySize))
		// Does the RevisionId move between the InProgress response and the settled state?
		c.Rec("settled.revisionId", changed(aws.ToString(before.RevisionId), aws.ToString(cfg.RevisionId)))
		c.Rec("settled.revisionEqualsResponse", yes(aws.ToString(out.RevisionId) == aws.ToString(cfg.RevisionId)))
		// unconfirmed: measure. Two more reads (3 s apart on AWS): does the settled RevisionId stay?
		c.Rec("settled.stable", c.StableAfterSettle(name, cfg))
		// Empty environment clears it.
		_, err = c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), Environment: &types.Environment{Variables: map[string]string{}}})
		c.Err("clear_env", err)
		c.must(err, "clear env")
		c.Rec("clear_env.environment", envVars(c.Settle(name)))
	},
	Expect: map[string]Expectation{
		"update.err":                     ex("ok"),
		"update.memory":                  ex("256"),
		"update.timeout":                 ex("5"),
		"update.description":             ex("parity"),
		"update.environment":             ex("PARITY_A=b"),
		"update.handlerKept":             ex("yes"),
		"update.runtimeKept":             ex("yes"),
		"update.revisionId":              ex("changed"),
		"update.lastUpdateStatus":        ex("InProgress"),
		"settled.lastUpdateStatus":       ex("Successful"),
		"settled.memory":                 ex("256"),
		"settled.revisionId":             ex("changed"),
		"settled.revisionEqualsResponse": ex("no"),      // T0 run d15f566a: fake=yes aws=no (the settled RevisionId is not the one of the response)
		"settled.stable":                 unsure("yes"), // unconfirmed: measure
		"clear_env.environment":          unsure("<nil>"),
	},
}

var updateInProgressConflict = Scenario{
	Name: "update_in_progress_409",
	Doc:  "Depende de una carrera: si el primer update termina antes del segundo no hay 409 (en la practica tarda segundos). Funcion ocupada: un segundo cambio de configuracion sin esperar a que termine el primero da 409 ResourceConflictException.",
	Run: func(c *Ctx) {
		name := c.Setup("busy")
		_, err := c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), MemorySize: aws.Int32(192)})
		c.Err("first", err)
		c.must(err, "first update")
		_, err = c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), MemorySize: aws.Int32(256)})
		c.Err("second_immediately", err)
		_, err = c.Cl.PublishVersion(c.Ctx, &lambda.PublishVersionInput{FunctionName: fnName(name)})
		c.Err("publish_immediately", err)
		_, err = c.Cl.UpdateFunctionCode(c.Ctx, &lambda.UpdateFunctionCodeInput{FunctionName: fnName(name), ZipFile: Code("z")})
		c.Err("code_immediately", err)
		c.Settle(name)
		_, err = c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), MemorySize: aws.Int32(256)})
		c.Err("second_after_settle", err)
	},
	Expect: map[string]Expectation{
		"first.err":               ex("ok"),
		"second_immediately.err":  ex("ResourceConflictException"),
		"second_immediately.http": ex("409"),
		// T0 run 19bf12f0: AWS answered 409 to both.
		"publish_immediately.err":  ex("ResourceConflictException"),
		"publish_immediately.http": ex("409"),
		"code_immediately.err":     ex("ResourceConflictException"),
		"code_immediately.http":    ex("409"),
		"second_after_settle.err":  ex("ok"),
	},
}

var publishVersion = Scenario{
	Name: "publish_version",
	Doc:  "PublishVersion (el State de la version publicada puede ser Pending un rato) con y sin cambios: sin cambios no crea una version nueva; con cambios crea la siguiente.",
	Run: func(c *Ctx) {
		name := c.Setup("publish")
		latestRev := c.Rev(name)
		p1, err := c.Cl.PublishVersion(c.Ctx, &lambda.PublishVersionInput{FunctionName: fnName(name), Description: aws.String("v1")})
		c.Err("publish1", err)
		c.must(err, "publish1")
		c.Rec("publish1.version", str(p1.Version))
		c.Rec("publish1.state", string(p1.State))
		c.Rec("publish1.revisionDiffersFromLatest", changed(latestRev, aws.ToString(p1.RevisionId)))
		c.Rec("after1.latestRevision", changed(latestRev, c.Rev(name)))
		latestRev = c.Rev(name)
		p2, err := c.Cl.PublishVersion(c.Ctx, &lambda.PublishVersionInput{FunctionName: fnName(name)})
		c.Err("publish_unchanged", err)
		c.must(err, "publish unchanged")
		c.Rec("publish_unchanged.version", str(p2.Version))
		c.Rec("publish_unchanged.newVersionCreated", yes(aws.ToString(p2.Version) != aws.ToString(p1.Version)))
		c.Rec("publish_unchanged.latestRevision", changed(latestRev, c.Rev(name)))
		out, err := c.Cl.ListVersionsByFunction(c.Ctx, &lambda.ListVersionsByFunctionInput{FunctionName: fnName(name)})
		c.must(err, "list")
		c.Rec("after_unchanged.versions", versions(out.Versions))
		v := c.PublishNew(name, "changed")
		c.Rec("publish_changed.version", v)
		// Publish with the CodeSha256 of $LATEST, and with a wrong one.
		sha := aws.ToString(c.Latest(name).CodeSha256)
		_, err = c.Cl.PublishVersion(c.Ctx, &lambda.PublishVersionInput{FunctionName: fnName(name), CodeSha256: aws.String(sha), Description: aws.String("sha")})
		c.Err("publish_right_sha", err)
		_, err = c.Cl.PublishVersion(c.Ctx, &lambda.PublishVersionInput{FunctionName: fnName(name), CodeSha256: aws.String("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="), Description: aws.String("sha")})
		c.Err("publish_wrong_sha", err)
	},
	Expect: map[string]Expectation{
		"publish1.err":                        ex("ok"),
		"publish1.version":                    ex("1"),
		"publish1.state":                      unsure("Active"),
		"publish1.revisionDiffersFromLatest":  unsure("changed"),
		"after1.latestRevision":               unsure("changed"),
		"publish_unchanged.version":           ex("1"),
		"publish_unchanged.newVersionCreated": ex("no"),
		"publish_unchanged.latestRevision":    unsure("same"),
		"after_unchanged.versions":            ex("$LATEST,1"),
		"publish_changed.version":             ex("2"),
		"publish_right_sha.err":               ex("ok"),
		"publish_wrong_sha.err":               ex("InvalidParameterValueException"),
		"publish_wrong_sha.http":              ex("400"),
	},
}

var publishStale = Scenario{
	Name: "publish_stale_revision_412",
	Doc:  "PublishVersion con RevisionId viejo: 412 PreconditionFailedException.",
	Run: func(c *Ctx) {
		name := c.Setup("pubstale")
		old := c.Rev(name)
		c.Update(name, func(in *lambda.UpdateFunctionConfigurationInput) { in.Description = aws.String("move") })
		_, err := c.Cl.PublishVersion(c.Ctx, &lambda.PublishVersionInput{FunctionName: fnName(name), RevisionId: aws.String(old)})
		c.Err("stale", err)
		_, err = c.Cl.PublishVersion(c.Ctx, &lambda.PublishVersionInput{FunctionName: fnName(name), RevisionId: aws.String(c.Rev(name))})
		c.Err("current", err)
	},
	Expect: map[string]Expectation{
		"stale.err": ex("PreconditionFailedException"), "stale.http": ex("412"),
		"current.err": ex("ok"),
	},
}

var versionImmutable = Scenario{
	Name: "version_immutable",
	Doc:  "Una version publicada no cambia cuando $LATEST cambia.",
	Run: func(c *Ctx) {
		name := c.Setup("immut")
		c.Update(name, func(in *lambda.UpdateFunctionConfigurationInput) { in.MemorySize = aws.Int32(192) })
		v := c.PublishNew(name, "v")
		c.Update(name, func(in *lambda.UpdateFunctionConfigurationInput) { in.MemorySize = aws.Int32(256) })
		out, err := c.Cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: fnName(name), Qualifier: aws.String(v)})
		c.Err("get_version", err)
		c.must(err, "get version")
		c.Rec("get_version.memory", num(out.Configuration.MemorySize))
		c.Rec("get_version.version", str(out.Configuration.Version))
		c.Rec("get_version.state", string(out.Configuration.State))
		c.Rec("latest.memory", num(c.Latest(name).MemorySize))
	},
	Expect: map[string]Expectation{
		"get_version.memory":  ex("192"),
		"get_version.version": ex("1"),
		"get_version.state":   ex("Active"),
		"latest.memory":       ex("256"),
	},
}

var aliasLifecycle = Scenario{
	Name: "alias_lifecycle",
	Doc:  "CreateAlias / GetAlias / UpdateAlias: version, RevisionId del alias, duplicado 409.",
	Run: func(c *Ctx) {
		name := c.Setup("alias")
		v1 := c.PublishNew(name, "v1")
		v2 := c.PublishNew(name, "v2")
		latestRev := c.Rev(name)
		a, err := c.Cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String(v1), Description: aws.String("d")})
		c.Err("create", err)
		c.must(err, "CreateAlias")
		c.Rec("create.functionVersion", str(a.FunctionVersion))
		c.Rec("create.revisionId", present(a.RevisionId))
		c.Rec("create.routing", routing(a.RoutingConfig))
		c.Rec("create.latestRevision", changed(latestRev, c.Rev(name)))
		_, err = c.Cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String(v1)})
		c.Err("create_dup", err)
		u, err := c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String(v2)})
		c.Err("update", err)
		c.must(err, "UpdateAlias")
		c.Rec("update.functionVersion", str(u.FunctionVersion))
		c.Rec("update.revisionId", changed(aws.ToString(a.RevisionId), aws.ToString(u.RevisionId)))
		c.Rec("update.descriptionKept", yes(aws.ToString(u.Description) == "d"))
		c.Rec("update.latestRevision", changed(latestRev, c.Rev(name)))
		g, err := c.Cl.GetAlias(c.Ctx, &lambda.GetAliasInput{FunctionName: fnName(name), Name: aws.String("live")})
		c.Err("get", err)
		c.must(err, "GetAlias")
		c.Rec("get.functionVersion", str(g.FunctionVersion))
		c.Rec("get.revisionIdMatchesUpdate", yes(aws.ToString(g.RevisionId) == aws.ToString(u.RevisionId)))
		// Alias on $LATEST.
		_, err = c.Cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{FunctionName: fnName(name), Name: aws.String("dev"), FunctionVersion: aws.String("$LATEST")})
		c.Err("create_on_latest", err)
	},
	Expect: map[string]Expectation{
		"create.err":                  ex("ok"),
		"create.functionVersion":      ex("1"),
		"create.revisionId":           ex("set"),
		"create.routing":              ex("none"),
		"create.latestRevision":       unsure("same"),
		"create_dup.err":              ex("ResourceConflictException"),
		"create_dup.http":             ex("409"),
		"update.functionVersion":      ex("2"),
		"update.revisionId":           ex("changed"),
		"update.descriptionKept":      unsure("yes"),
		"update.latestRevision":       unsure("same"),
		"get.functionVersion":         ex("2"),
		"get.revisionIdMatchesUpdate": ex("yes"),
		"create_on_latest.err":        ex("ok"),
	},
}

var aliasRouting = Scenario{
	Name: "alias_routing",
	Doc:  "Alias con RoutingConfig (peso adicional), limpieza del routing y reglas invalidas.",
	Run: func(c *Ctx) {
		name := c.Setup("route")
		v1 := c.PublishNew(name, "v1")
		v2 := c.PublishNew(name, "v2")
		a, err := c.Cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{
			FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String(v2),
			RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{v1: 0.25}},
		})
		c.Err("create", err)
		c.must(err, "CreateAlias routing")
		c.Rec("create.functionVersion", str(a.FunctionVersion))
		c.Rec("create.routing", routing(a.RoutingConfig))
		u, err := c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{}}})
		c.Err("clear", err)
		c.must(err, "clear routing")
		c.Rec("clear.routing", routing(u.RoutingConfig))
		c.Rec("clear.functionVersion", str(u.FunctionVersion))
		// Updating the version without a RoutingConfig keeps the routing it has.
		_, err = c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{v1: 0.5}}})
		c.must(err, "set routing")
		k, err := c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), Description: aws.String("only description")})
		c.Err("update_no_routing", err)
		c.must(err, "update no routing")
		c.Rec("update_no_routing.routing", routing(k.RoutingConfig))
		// Invalid: primary version inside the routing; routing to a missing version; routing on $LATEST.
		_, err = c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{v2: 0.5}}})
		c.Err("routing_includes_primary", err)
		_, err = c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{"99": 0.5}}})
		c.Err("routing_missing_version", err)
		_, err = c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String("$LATEST"), RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{v1: 0.5}}})
		c.Err("routing_on_latest", err)
		_, err = c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{v1: 1.5}}})
		c.Err("routing_weight_over_1", err)
	},
	Expect: map[string]Expectation{
		"create.err":                   ex("ok"),
		"create.functionVersion":       ex("2"),
		"create.routing":               ex("1=0.25"),
		"clear.routing":                ex("none"),
		"clear.functionVersion":        ex("2"),
		"update_no_routing.routing":    unsure("1=0.5"),
		"routing_includes_primary.err": unsure("InvalidParameterValueException"),
		"routing_missing_version.err":  ex("ResourceNotFoundException"), // T0 run 19bf12f0: fake and AWS agree
		"routing_on_latest.err":        unsure("InvalidParameterValueException"),
		"routing_weight_over_1.err":    unsure("ValidationException"),
		"routing_weight_over_1.http":   ex("400"), // T0 run 19bf12f0
	},
}

var aliasErrors = Scenario{
	Name: "alias_errors",
	Doc:  "Errores de alias: 404 de alias o version inexistente, 412 con RevisionId viejo.",
	Run: func(c *Ctx) {
		name := c.Setup("aliaserr")
		v1 := c.PublishNew(name, "v1")
		v2 := c.PublishNew(name, "v2")
		_, err := c.Cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String(v1)})
		c.must(err, "CreateAlias")
		old, err := c.Cl.GetAlias(c.Ctx, &lambda.GetAliasInput{FunctionName: fnName(name), Name: aws.String("live")})
		c.must(err, "GetAlias")
		_, err = c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String(v2)})
		c.must(err, "UpdateAlias")
		_, err = c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String(v1), RevisionId: old.RevisionId})
		c.Err("update_stale", err)
		_, err = c.Cl.GetAlias(c.Ctx, &lambda.GetAliasInput{FunctionName: fnName(name), Name: aws.String("nope")})
		c.Err("get_missing", err)
		_, err = c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: aws.String("nope"), FunctionVersion: aws.String(v1)})
		c.Err("update_missing", err)
		_, err = c.Cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{FunctionName: fnName(name), Name: aws.String("ghost"), FunctionVersion: aws.String("99")})
		c.Err("create_missing_version", err)
		_, err = c.Cl.UpdateAlias(c.Ctx, &lambda.UpdateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String("99")})
		c.Err("update_missing_version", err)
	},
	Expect: map[string]Expectation{
		"update_stale.err": ex("PreconditionFailedException"), "update_stale.http": ex("412"),
		"get_missing.err": ex("ResourceNotFoundException"), "get_missing.http": ex("404"),
		"update_missing.err": ex("ResourceNotFoundException"), "update_missing.http": ex("404"),
		"create_missing_version.err": ex("ResourceNotFoundException"), "create_missing_version.http": ex("404"),
		"update_missing_version.err": ex("ResourceNotFoundException"), "update_missing_version.http": ex("404"),
	},
}

var reservedConcurrency = Scenario{
	Name: "reserved_concurrency",
	Doc:  "Concurrencia reservada: Put/Get/Delete; el Put mueve el RevisionId de $LATEST (T0 run 19bf12f0). En una cuenta con poca cuota AWS puede rechazar el Put; el reporte lo muestra.",
	Run: func(c *Ctx) {
		name := c.Setup("reserved")
		rev := c.Rev(name)
		p, err := c.Cl.PutFunctionConcurrency(c.Ctx, &lambda.PutFunctionConcurrencyInput{FunctionName: fnName(name), ReservedConcurrentExecutions: aws.Int32(1)})
		c.Err("put", err)
		if err == nil {
			c.Rec("put.value", num(p.ReservedConcurrentExecutions))
			g, err := c.Cl.GetFunctionConcurrency(c.Ctx, &lambda.GetFunctionConcurrencyInput{FunctionName: fnName(name)})
			c.Err("get", err)
			if err == nil {
				c.Rec("get.value", num(g.ReservedConcurrentExecutions))
			}
			c.Rec("put.latestRevision", changed(rev, c.Rev(name)))
			_, err = c.Cl.DeleteFunctionConcurrency(c.Ctx, &lambda.DeleteFunctionConcurrencyInput{FunctionName: fnName(name)})
			c.Err("delete", err)
			g, err = c.Cl.GetFunctionConcurrency(c.Ctx, &lambda.GetFunctionConcurrencyInput{FunctionName: fnName(name)})
			c.Err("get_after_delete", err)
			if err == nil {
				c.Rec("get_after_delete.value", num(g.ReservedConcurrentExecutions))
			}
		}
		_, err = c.Cl.PutFunctionConcurrency(c.Ctx, &lambda.PutFunctionConcurrencyInput{FunctionName: fnName(c.Tgt.NewName(c.T, "ghost")), ReservedConcurrentExecutions: aws.Int32(1)})
		c.Err("put_missing_function", err)
	},
	Expect: map[string]Expectation{
		"put.err":                   ex("ok"),
		"put.value":                 ex("1"),
		"get.value":                 ex("1"),
		"put.latestRevision":        ex("changed"), // T0 run 19bf12f0: fake=same aws=changed
		"delete.err":                ex("ok"),
		"get_after_delete.value":    ex("<nil>"),
		"put_missing_function.err":  ex("ResourceNotFoundException"),
		"put_missing_function.http": ex("404"),
	},
}

var provisionedConcurrency = Scenario{
	Name: "provisioned_concurrency",
	Doc:  "Provisioned concurrency: solo sobre version o alias, estado IN_PROGRESS -> READY, 404 al borrar lo inexistente. Se borra dentro del escenario para que el costo sea de minutos.",
	Run: func(c *Ctx) {
		name := c.Setup("prov")
		v1 := c.PublishNew(name, "v1")
		_, err := c.Cl.PutProvisionedConcurrencyConfig(c.Ctx, &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: aws.String("$LATEST"), ProvisionedConcurrentExecutions: aws.Int32(1)})
		c.Err("put_on_latest", err)
		rev := c.Rev(name)
		p, err := c.Cl.PutProvisionedConcurrencyConfig(c.Ctx, &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: aws.String(v1), ProvisionedConcurrentExecutions: aws.Int32(1)})
		c.Err("put", err)
		if err == nil {
			defer c.cleanupPC(name, v1)
			c.Rec("put.requested", num(p.RequestedProvisionedConcurrentExecutions))
			c.Rec("put.status", string(p.Status))
			deadline := time.Now().Add(6 * time.Minute)
			var g *lambda.GetProvisionedConcurrencyConfigOutput
			for {
				g, err = c.Cl.GetProvisionedConcurrencyConfig(c.Ctx, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: aws.String(v1)})
				c.must(err, "GetProvisionedConcurrencyConfig")
				if g.Status != types.ProvisionedConcurrencyStatusEnumInProgress || time.Now().After(deadline) {
					break
				}
				time.Sleep(5 * time.Second)
			}
			c.Rec("settled.status", string(g.Status))
			c.Rec("settled.allocated", num(g.AllocatedProvisionedConcurrentExecutions))
			c.Rec("settled.available", num(g.AvailableProvisionedConcurrentExecutions))
			c.Rec("latestRevision", changed(rev, c.Rev(name)))
			_, err = c.Cl.DeleteProvisionedConcurrencyConfig(c.Ctx, &lambda.DeleteProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: aws.String(v1)})
			c.Err("delete", err)
		}
		_, err = c.Cl.GetProvisionedConcurrencyConfig(c.Ctx, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: aws.String(v1)})
		c.Err("get_after_delete", err)
		_, err = c.Cl.DeleteProvisionedConcurrencyConfig(c.Ctx, &lambda.DeleteProvisionedConcurrencyConfigInput{FunctionName: fnName(name), Qualifier: aws.String(v1)})
		c.Err("delete_again", err)
	},
	Expect: map[string]Expectation{
		"put_on_latest.err":     ex("InvalidParameterValueException"),
		"put_on_latest.http":    ex("400"),
		"put.err":               ex("ok"),
		"put.requested":         ex("1"),
		"put.status":            ex("IN_PROGRESS"),
		"settled.status":        ex("READY"),
		"settled.allocated":     ex("1"),
		"settled.available":     ex("1"),
		"latestRevision":        ex("changed"), // T0 run 19bf12f0: fake=same aws=changed
		"delete.err":            ex("ok"),
		"get_after_delete.err":  ex("ProvisionedConcurrencyConfigNotFoundException"),
		"get_after_delete.http": ex("404"),
		"delete_again.err":      ex("ok"), // T0 run 19bf12f0: fake=404 aws=ok
	},
	KnownFake: map[string]Known{
		"put.status": {FakeVal: "READY", Reason: "El fake devuelve READY al instante (salvo SetProvisionedReadyAfter); AWS empieza en IN_PROGRESS."},
	},
}

func permInput(name, sid string, rev *string, qualifier *string) *lambda.AddPermissionInput {
	return &lambda.AddPermissionInput{
		FunctionName: fnName(name), StatementId: aws.String(sid),
		Action: aws.String("lambda:InvokeFunction"), Principal: aws.String("events.amazonaws.com"),
		RevisionId: rev, Qualifier: qualifier,
	}
}

var permissionsRevision = Scenario{
	Name:       "permissions_revision",
	Assumption: "X7",
	Doc:        "Supuesto de X7: AddPermission/RemovePermission se guardan con el RevisionId de la POLICY (GetPolicy), que no es el de la funcion; el RevisionId de la funcion no se mueve (T0 run 19bf12f0); 409 por StatementId repetido; 412 con RevisionId viejo.",
	Run: func(c *Ctx) {
		name := c.Setup("perm")
		r0 := c.Rev(name)
		_, err := c.Cl.AddPermission(c.Ctx, c.perm(name, "s1", nil, nil))
		c.Err("add", err)
		r1 := ""
		if err == nil {
			r1 = c.Rev(name)
			c.Rec("add.latestRevision", changed(r0, r1))
			pol, err := c.Cl.GetPolicy(c.Ctx, &lambda.GetPolicyInput{FunctionName: fnName(name)})
			c.Err("policy", err)
			if err == nil {
				c.Rec("policy.revisionEqualsLatest", yes(aws.ToString(pol.RevisionId) == r1))
				c.Rec("policy.hasStatement", yes(strings.Contains(aws.ToString(pol.Policy), `"s1"`)))
			}
		}
		_, err = c.Cl.AddPermission(c.Ctx, c.perm(name, "s1", nil, nil))
		c.Err("add_duplicate_sid", err)
		_, err = c.Cl.AddPermission(c.Ctx, c.perm(name, "s2", aws.String(r0), nil))
		c.Err("add_stale_revision", err)
		// The revision AddPermission accepts is the policy's, not the function's.
		_, err = c.Cl.AddPermission(c.Ctx, c.perm(name, "s2", aws.String(c.PolicyRev(name, nil)), nil))
		c.Err("add_current_revision", err)
		r2 := c.PolicyRev(name, nil)
		fn2 := c.Rev(name)
		_, err = c.Cl.RemovePermission(c.Ctx, &lambda.RemovePermissionInput{FunctionName: fnName(name), StatementId: aws.String("s2"), RevisionId: aws.String(r0)})
		c.Err("remove_stale_revision", err)
		_, err = c.Cl.RemovePermission(c.Ctx, &lambda.RemovePermissionInput{FunctionName: fnName(name), StatementId: aws.String("s2"), RevisionId: aws.String(r2)})
		c.Err("remove", err)
		if err == nil {
			c.Rec("remove.latestRevision", changed(fn2, c.Rev(name)))
		}
		_, err = c.Cl.RemovePermission(c.Ctx, &lambda.RemovePermissionInput{FunctionName: fnName(name), StatementId: aws.String("s2")})
		c.Err("remove_again", err)
		_, err = c.Cl.RemovePermission(c.Ctx, &lambda.RemovePermissionInput{FunctionName: fnName(name), StatementId: aws.String("s1")})
		c.Err("remove_last", err)
		_, err = c.Cl.GetPolicy(c.Ctx, &lambda.GetPolicyInput{FunctionName: fnName(name)})
		c.Err("policy_empty", err)
		// A permission change must not break the next RevisionId-guarded update.
		_, err = c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), Description: aws.String("x"), RevisionId: aws.String(r0)})
		c.Err("update_with_pre_permission_revision", err)
	},
	Expect: map[string]Expectation{
		"add.err": ex("ok"),
		// The function's RevisionId stays: update_with_pre_permission_revision was accepted (T0 run 19bf12f0).
		"add.latestRevision":          unsure("same"),
		"policy.err":                  ex("ok"),
		"policy.revisionEqualsLatest": unsure("no"), // AWS 412 to the function RevisionId in AddPermission (T0 run 19bf12f0): the policy has its own
		"policy.hasStatement":         ex("yes"),
		"add_duplicate_sid.err":       ex("ResourceConflictException"),
		"add_duplicate_sid.http":      ex("409"),
		"add_stale_revision.err":      ex("PreconditionFailedException"),
		"add_stale_revision.http":     ex("412"),
		"add_current_revision.err":    ex("ok"),
		"remove_stale_revision.err":   ex("PreconditionFailedException"),
		"remove_stale_revision.http":  ex("412"),
		"remove.err":                  ex("ok"),
		"remove.latestRevision":       unsure("same"),
		"remove_again.err":            ex("ResourceNotFoundException"),
		"remove_again.http":           ex("404"),
		"remove_last.err":             ex("ok"),
		"policy_empty.err":            ex("ResourceNotFoundException"),
		"policy_empty.http":           ex("404"),
		// T0 run 19bf12f0: the update with the RevisionId read before the permission was accepted,
		// so a permission change does not move the function's RevisionId.
		"update_with_pre_permission_revision.err": ex("ok"),
	},
}

var permissionsQualifier = Scenario{
	Name:       "permissions_qualifier_revision",
	Assumption: "X7/X8",
	Doc:        "Supuesto no verificado de X7/X8: AddPermission con Qualifier (alias live). De donde sale el RevisionId que Lambda acepta: (a) GetFunction sin qualifier, (b) GetFunction con Qualifier, (c) GetPolicy(Qualifier), (d) GetAlias. Cual da 412 y si un permiso calificado mueve el RevisionId de $LATEST.",
	Run: func(c *Ctx) {
		name := c.Setup("permq")
		v1 := c.PublishNew(name, "v1")
		_, err := c.Cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String(v1)})
		c.must(err, "CreateAlias")
		live := aws.String("live")
		getQ := func() string {
			out, err := c.Cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: fnName(name), Qualifier: live})
			c.must(err, "GetFunction(live)")
			return aws.ToString(out.Configuration.RevisionId)
		}
		getAlias := func() string {
			out, err := c.Cl.GetAlias(c.Ctx, &lambda.GetAliasInput{FunctionName: fnName(name), Name: live})
			c.must(err, "GetAlias")
			return aws.ToString(out.RevisionId)
		}
		a0, b0 := c.Rev(name), getQ()
		c.Rec("before.getFunctionQualifierEqualsLatest", yes(a0 == b0))
		// First qualified permission, without RevisionId: creates the policy.
		aliasBefore := getAlias()
		_, err = c.Cl.AddPermission(c.Ctx, c.perm(name, "q0", nil, live))
		c.Err("add_first", err)
		if errors.Is(err, errNotModeled) {
			return
		}
		if err == nil {
			c.Rec("add_first.latestRevision", changed(a0, c.Rev(name)))
			c.Rec("add_first.getFunctionQualifierRevision", changed(b0, getQ()))
			c.Rec("add_first.aliasRevision", changed(aliasBefore, getAlias()))
		}
		stale := a0
		policyQ := func() string {
			p, err := c.Cl.GetPolicy(c.Ctx, &lambda.GetPolicyInput{FunctionName: fnName(name), Qualifier: live})
			c.must(err, "GetPolicy(live)")
			return aws.ToString(p.RevisionId)
		}
		c.Rec("policy.qualifierEqualsLatest", yes(policyQ() == c.Rev(name)))
		c.Rec("policy.qualifierEqualsGetFunctionQualifier", yes(policyQ() == getQ()))
		c.Rec("policy.qualifierEqualsAlias", yes(policyQ() == getAlias()))
		c.Rec("getFunctionQualifier.equalsLatest", yes(getQ() == c.Rev(name)))
		kinds := []struct {
			name string
			rev  func() string
		}{
			{"a_latest", func() string { return c.Rev(name) }},
			{"b_getFunctionQualifier", getQ},
			{"c_getPolicyQualifier", policyQ},
			{"d_alias", getAlias},
			{"e_stale_before_first_add", func() string { return stale }},
		}
		for i, k := range kinds {
			rev := k.rev()
			before := c.Rev(name)
			_, err = c.Cl.AddPermission(c.Ctx, c.perm(name, "q"+itoa(i+1), aws.String(rev), live))
			c.Err("add_with_"+k.name, err)
			if err == nil {
				c.Rec("add_with_"+k.name+".latestRevision", changed(before, c.Rev(name)))
			}
		}
		// Same question for RemovePermission.
		_, err = c.Cl.RemovePermission(c.Ctx, &lambda.RemovePermissionInput{FunctionName: fnName(name), StatementId: aws.String("q0"), Qualifier: live, RevisionId: aws.String(stale)})
		c.Err("remove_with_stale", err)
		_, err = c.Cl.RemovePermission(c.Ctx, &lambda.RemovePermissionInput{FunctionName: fnName(name), StatementId: aws.String("q0"), Qualifier: live, RevisionId: aws.String(policyQ())})
		c.Err("remove_with_policy_revision", err)
		_, err = c.Cl.RemovePermission(c.Ctx, &lambda.RemovePermissionInput{FunctionName: fnName(name), StatementId: aws.String("q1"), Qualifier: live, RevisionId: aws.String(getQ())})
		c.Err("remove_with_getFunctionQualifier", err)
		// The step above removes a statement that was never added. Same call for one
		// that exists (q4, added with the alias RevisionId): which RevisionId does
		// RemovePermission take, the alias's (policy's) or GetFunction(qualifier)'s?
		// The fake says the alias's, so GetFunction(qualifier)'s is a 412 (unconfirmed: measure).
		_, err = c.Cl.RemovePermission(c.Ctx, &lambda.RemovePermissionInput{FunctionName: fnName(name), StatementId: aws.String("q4"), Qualifier: live, RevisionId: aws.String(getQ())})
		c.Err("remove_existing_with_getFunctionQualifier", err)
	},
	Expect: map[string]Expectation{
		"add_first.err":                          ex("ok"),
		"add_first.latestRevision":               unsure("same"),
		"add_first.aliasRevision":                ex("changed"), // T0 run d15f566a: fake=same aws=changed
		"policy.qualifierEqualsAlias":            ex("yes"),     // T0 run d15f566a: the policy revision of an alias IS the alias revision
		"add_with_a_latest.err":                  ex("PreconditionFailedException"),
		"add_with_b_getFunctionQualifier.err":    ex("PreconditionFailedException"),
		"add_with_c_getPolicyQualifier.err":      ex("ok"),
		"add_with_d_alias.err":                   ex("ok"), // T0 run d15f566a: fake=412 aws=ok
		"add_with_d_alias.latestRevision":        ex("same"),
		"add_with_e_stale_before_first_add.err":  ex("PreconditionFailedException"),
		"add_with_e_stale_before_first_add.http": ex("412"),
		// T0 run d15f566a: AWS answered 404 (fake=412). The statement q1 had never been added (its AddPermission was
		// the 412 of add_with_a_latest), so the 404 says a missing statement wins over the revision check.
		"remove_with_getFunctionQualifier.err":  ex("ResourceNotFoundException"),
		"remove_with_getFunctionQualifier.http": ex("404"),
		// unconfirmed: measure
		"remove_existing_with_getFunctionQualifier.err":  unsure("PreconditionFailedException"),
		"remove_existing_with_getFunctionQualifier.http": unsure("412"),
	},
}

var permissionsDuplicate = Scenario{
	Name:       "permissions_duplicate_vs_stale",
	Assumption: "X7/X8",
	Doc:        "Supuesto no verificado de X7/X8: AddPermission repetido con el mismo StatementId. Da ResourceConflictException (409)? Con un RevisionId viejo, que gana: el 412 o el 409? (Importa para reintentar un AddPermission cuya respuesta se perdio.)",
	Run: func(c *Ctx) {
		name := c.Setup("permdup")
		r0 := c.Rev(name)
		// The first AddPermission carries no RevisionId: a function with no policy
		// yet has no policy revision, and AWS answered 412 to the function's
		// RevisionId here (T0 run 19bf12f0). AddPermission is guarded by the
		// revision of the POLICY (GetPolicy), not by the function's.
		_, err := c.Cl.AddPermission(c.Ctx, c.perm(name, "d1", nil, nil))
		c.Err("first", err)
		if errors.Is(err, errNotModeled) {
			return
		}
		c.must(err, "first AddPermission")
		afterFirst := c.Rev(name)
		_, err = c.Cl.AddPermission(c.Ctx, c.perm(name, "d1", nil, nil))
		c.Err("dup_no_revision", err)
		_, err = c.Cl.AddPermission(c.Ctx, c.perm(name, "d1", aws.String(c.PolicyRev(name, nil)), nil))
		c.Err("dup_current_revision", err)
		_, err = c.Cl.AddPermission(c.Ctx, c.perm(name, "d1", aws.String(r0), nil))
		c.Err("dup_stale_revision", err)
		_, err = c.Cl.AddPermission(c.Ctx, c.perm(name, "d2", aws.String(r0), nil))
		c.Err("new_sid_stale_revision", err)
		// The first call again with its own (now old) RevisionId, as a retry after a lost response would do.
		_, err = c.Cl.AddPermission(c.Ctx, c.perm(name, "d1", aws.String(r0), nil))
		c.Err("retry_same_call", err)
		c.Rec("function.revisionAfterRejections", changed(afterFirst, c.Rev(name)))
	},
	Expect: map[string]Expectation{
		"first.err":                ex("ok"),
		"dup_no_revision.err":      ex("ResourceConflictException"),
		"dup_no_revision.http":     ex("409"),
		"dup_current_revision.err": ex("ResourceConflictException"),
		// T0 run d15f566a: fake=412 aws=409: the duplicate statement id is evaluated before the revision.
		"dup_stale_revision.err":           ex("ResourceConflictException"),
		"dup_stale_revision.http":          ex("409"),
		"new_sid_stale_revision.err":       ex("PreconditionFailedException"),
		"new_sid_stale_revision.http":      ex("412"),
		"retry_same_call.err":              ex("ResourceConflictException"), // T0 run d15f566a: fake=412 aws=409
		"retry_same_call.http":             ex("409"),
		"function.revisionAfterRejections": unsure("same"),
	},
}

var tags = Scenario{
	Name: "tags",
	Doc:  "TagResource/UntagResource/ListTags sobre el ARN de la funcion; mueven el RevisionId de $LATEST (T0 run 19bf12f0; la SPEC decia que no); 404 en una funcion inexistente. El tag de la suite nunca se toca.",
	Run: func(c *Ctx) {
		name := c.Setup("tags")
		arn := aws.ToString(c.Latest(name).FunctionArn)
		rev := c.Rev(name)
		_, err := c.Cl.TagResource(c.Ctx, &lambda.TagResourceInput{Resource: aws.String(arn), Tags: map[string]string{"k1": "v1", "k2": "v2"}})
		c.Err("tag", err)
		l, err := c.Cl.ListTags(c.Ctx, &lambda.ListTagsInput{Resource: aws.String(arn)})
		c.Err("list", err)
		c.must(err, "ListTags")
		c.Rec("list.k1", l.Tags["k1"])
		c.Rec("list.suiteTagKept", yes(l.Tags[TagKey] == c.Tgt.RunID()))
		c.Rec("tag.latestRevision", changed(rev, c.Rev(name)))
		g, err := c.Cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: fnName(name)})
		c.must(err, "GetFunction")
		c.Rec("get.tagK2", g.Tags["k2"])
		_, err = c.Cl.UntagResource(c.Ctx, &lambda.UntagResourceInput{Resource: aws.String(arn), TagKeys: []string{"k1"}})
		c.Err("untag", err)
		l, err = c.Cl.ListTags(c.Ctx, &lambda.ListTagsInput{Resource: aws.String(arn)})
		c.must(err, "ListTags")
		_, hasK1 := l.Tags["k1"]
		c.Rec("untag.k1Gone", yes(!hasK1))
		c.Rec("untag.latestRevision", changed(rev, c.Rev(name)))
		ghost := c.Tgt.NewName(c.T, "tagghost")
		ghostARN := "arn:aws:lambda:" + regionOf(arn) + ":" + accountOf(arn) + ":function:" + ghost
		_, err = c.Cl.TagResource(c.Ctx, &lambda.TagResourceInput{Resource: aws.String(ghostARN), Tags: map[string]string{"k": "v"}})
		c.Err("tag_missing", err)
	},
	Expect: map[string]Expectation{
		"tag.err":              ex("ok"),
		"list.k1":              ex("v1"),
		"list.suiteTagKept":    ex("yes"),
		"tag.latestRevision":   ex("changed"), // T0 run 19bf12f0: fake=same aws=changed
		"get.tagK2":            ex("v2"),
		"untag.err":            ex("ok"),
		"untag.k1Gone":         ex("yes"),
		"untag.latestRevision": ex("changed"), // T0 run 19bf12f0: fake=same aws=changed (measured against the revision before the tag)
		"tag_missing.err":      ex("ResourceNotFoundException"),
		"tag_missing.http":     ex("404"),
	},
}

var deleteFunction = Scenario{
	Name: "delete_function",
	Doc:  "DeleteFunction: borrar version, version en uso por un alias, alias como qualifier, $LATEST como qualifier, y la funcion entera; despues 404.",
	Run: func(c *Ctx) {
		name := c.Setup("delete")
		v1 := c.PublishNew(name, "v1")
		v2 := c.PublishNew(name, "v2")
		_, err := c.Cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{FunctionName: fnName(name), Name: aws.String("live"), FunctionVersion: aws.String(v1)})
		c.must(err, "CreateAlias")
		_, err = c.Cl.DeleteFunction(c.Ctx, &lambda.DeleteFunctionInput{FunctionName: fnName(name), Qualifier: aws.String(v1)})
		c.Err("delete_version_used_by_alias", err)
		_, err = c.Cl.DeleteFunction(c.Ctx, &lambda.DeleteFunctionInput{FunctionName: fnName(name), Qualifier: aws.String("live")})
		c.Err("delete_alias_as_qualifier", err)
		_, err = c.Cl.DeleteFunction(c.Ctx, &lambda.DeleteFunctionInput{FunctionName: fnName(name), Qualifier: aws.String("$LATEST")})
		c.Err("delete_latest_qualifier", err)
		_, err = c.Cl.DeleteFunction(c.Ctx, &lambda.DeleteFunctionInput{FunctionName: fnName(name), Qualifier: aws.String(v2)})
		c.Err("delete_free_version", err)
		_, err = c.Cl.DeleteFunction(c.Ctx, &lambda.DeleteFunctionInput{FunctionName: fnName(name), Qualifier: aws.String("99")})
		c.Err("delete_missing_version", err)
		out, err := c.Cl.ListVersionsByFunction(c.Ctx, &lambda.ListVersionsByFunctionInput{FunctionName: fnName(name)})
		c.must(err, "list")
		c.Rec("after.versions", versions(out.Versions))
		_, err = c.Cl.DeleteFunction(c.Ctx, &lambda.DeleteFunctionInput{FunctionName: fnName(name)})
		c.Err("delete", err)
		_, err = c.Cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: fnName(name)})
		c.Err("get_after_delete", err)
		_, err = c.Cl.DeleteFunction(c.Ctx, &lambda.DeleteFunctionInput{FunctionName: fnName(name)})
		c.Err("delete_again", err)
	},
	Expect: map[string]Expectation{
		"delete_version_used_by_alias.err": unsure("ResourceConflictException"),
		"delete_alias_as_qualifier.err":    unsure("InvalidParameterValueException"),
		"delete_latest_qualifier.err":      unsure("InvalidParameterValueException"),
		"delete_free_version.err":          ex("ok"),
		"delete_missing_version.err":       ex("ok"), // T0 run 19bf12f0: fake=404 aws=ok
		"after.versions":                   ex("$LATEST,1"),
		"delete.err":                       ex("ok"),
		"get_after_delete.err":             ex("ResourceNotFoundException"),
		"get_after_delete.http":            ex("404"),
		"delete_again.err":                 ex("ResourceNotFoundException"),
		"delete_again.http":                ex("404"),
	},
}

var listVersionsPaging = Scenario{
	Name: "list_versions_paging",
	Doc:  "ListVersionsByFunction con MaxItems=2: Marker/NextMarker, orden con $LATEST primero.",
	Run: func(c *Ctx) {
		name := c.Setup("paging")
		for _, d := range []string{"v1", "v2", "v3"} {
			c.PublishNew(name, d)
		}
		p1, err := c.Cl.ListVersionsByFunction(c.Ctx, &lambda.ListVersionsByFunctionInput{FunctionName: fnName(name), MaxItems: aws.Int32(2)})
		c.Err("page1", err)
		c.must(err, "page1")
		c.Rec("page1.versions", versions(p1.Versions))
		c.Rec("page1.hasNextMarker", yes(aws.ToString(p1.NextMarker) != ""))
		if aws.ToString(p1.NextMarker) == "" {
			return
		}
		p2, err := c.Cl.ListVersionsByFunction(c.Ctx, &lambda.ListVersionsByFunctionInput{FunctionName: fnName(name), MaxItems: aws.Int32(2), Marker: p1.NextMarker})
		c.Err("page2", err)
		c.must(err, "page2")
		c.Rec("page2.versions", versions(p2.Versions))
		c.Rec("page2.hasNextMarker", yes(aws.ToString(p2.NextMarker) != ""))
	},
	Expect: map[string]Expectation{
		"page1.err":           ex("ok"),
		"page1.versions":      ex("$LATEST,1"),
		"page1.hasNextMarker": ex("yes"),
		"page2.versions":      ex("2,3"),
		"page2.hasNextMarker": ex("no"),
	},
}

var notFoundErrors = Scenario{
	Name: "not_found_404",
	Doc:  "404 ResourceNotFoundException en cada llamada sobre una funcion (o version) inexistente.",
	Run: func(c *Ctx) {
		ghost := c.Tgt.NewName(c.T, "ghost")
		cl := c.Cl
		_, err := cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: fnName(ghost)})
		c.Err("get_function", err)
		_, err = cl.UpdateFunctionCode(c.Ctx, &lambda.UpdateFunctionCodeInput{FunctionName: fnName(ghost), ZipFile: Code("x")})
		c.Err("update_code", err)
		_, err = cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(ghost), MemorySize: aws.Int32(256)})
		c.Err("update_config", err)
		_, err = cl.PublishVersion(c.Ctx, &lambda.PublishVersionInput{FunctionName: fnName(ghost)})
		c.Err("publish", err)
		_, err = cl.DeleteFunction(c.Ctx, &lambda.DeleteFunctionInput{FunctionName: fnName(ghost)})
		c.Err("delete", err)
		_, err = cl.GetAlias(c.Ctx, &lambda.GetAliasInput{FunctionName: fnName(ghost), Name: aws.String("a")})
		c.Err("get_alias", err)
		_, err = cl.CreateAlias(c.Ctx, &lambda.CreateAliasInput{FunctionName: fnName(ghost), Name: aws.String("a"), FunctionVersion: aws.String("1")})
		c.Err("create_alias", err)
		_, err = cl.ListVersionsByFunction(c.Ctx, &lambda.ListVersionsByFunctionInput{FunctionName: fnName(ghost)})
		c.Err("list_versions", err)
		_, err = cl.GetFunctionConcurrency(c.Ctx, &lambda.GetFunctionConcurrencyInput{FunctionName: fnName(ghost)})
		c.Err("get_concurrency", err)
		_, err = cl.AddPermission(c.Ctx, c.perm(ghost, "s", nil, nil))
		c.Err("add_permission", err)
		name := c.Setup("nf")
		_, err = cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: fnName(name), Qualifier: aws.String("99")})
		c.Err("get_missing_version", err)
		_, err = cl.GetFunctionEventInvokeConfig(c.Ctx, &lambda.GetFunctionEventInvokeConfigInput{FunctionName: fnName(name)})
		c.Err("get_event_invoke_config", err)
	},
	Expect: nf404(),
}

func nf404() map[string]Expectation {
	m := map[string]Expectation{}
	for _, s := range []string{"get_function", "update_code", "update_config", "publish", "delete", "get_alias", "create_alias", "list_versions", "get_concurrency", "add_permission", "get_missing_version", "get_event_invoke_config"} {
		m[s+".err"] = ex("ResourceNotFoundException")
		m[s+".http"] = ex("404")
	}
	return m
}

var staleRevision412 = Scenario{
	Name: "stale_revision_412",
	Doc:  "412 PreconditionFailedException al mandar un RevisionId viejo a UpdateFunctionCode y UpdateFunctionConfiguration; con el vigente funciona.",
	Run: func(c *Ctx) {
		name := c.Setup("stale")
		r0 := c.Rev(name)
		_, err := c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), MemorySize: aws.Int32(192), RevisionId: aws.String(r0)})
		c.Err("config_current", err)
		c.must(err, "config current")
		c.Settle(name)
		_, err = c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), MemorySize: aws.Int32(256), RevisionId: aws.String(r0)})
		c.Err("config_stale", err)
		_, err = c.Cl.UpdateFunctionCode(c.Ctx, &lambda.UpdateFunctionCodeInput{FunctionName: fnName(name), ZipFile: Code("q"), RevisionId: aws.String(r0)})
		c.Err("code_stale", err)
		_, err = c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), MemorySize: aws.Int32(256), RevisionId: aws.String("00000000-0000-4000-8000-000000000000")})
		c.Err("config_unknown_id", err)
		c.Rec("memory_after_rejections", num(c.Latest(name).MemorySize))
		_, err = c.Cl.UpdateFunctionCode(c.Ctx, &lambda.UpdateFunctionCodeInput{FunctionName: fnName(name), ZipFile: Code("q"), RevisionId: aws.String(c.Rev(name))})
		c.Err("code_current", err)
	},
	Expect: map[string]Expectation{
		"config_current.err": ex("ok"),
		"config_stale.err":   ex("PreconditionFailedException"), "config_stale.http": ex("412"),
		"code_stale.err": ex("PreconditionFailedException"), "code_stale.http": ex("412"),
		"config_unknown_id.err": ex("PreconditionFailedException"), "config_unknown_id.http": ex("412"),
		"memory_after_rejections": ex("192"),
		"code_current.err":        ex("ok"),
	},
}

var validationErrors = Scenario{
	Name: "validation_errors",
	Doc:  "ValidationException / InvalidParameterValueException ante parametros fuera de rango. El fake casi no valida: cada diferencia es una validacion que el codigo de produccion no puede probar con el fake.",
	Run: func(c *Ctx) {
		name := c.Setup("valid")
		_, err := c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), MemorySize: aws.Int32(1)})
		c.Err("memory_too_small", err)
		c.Settle(name) // an accepted update leaves the function busy
		_, err = c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), Timeout: aws.Int32(100000)})
		c.Err("timeout_too_big", err)
		c.Settle(name)
		_, err = c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), Runtime: types.Runtime("pythonx.y")})
		c.Err("invalid_runtime", err)
		c.Settle(name)
		bad := c.Tgt.NewName(c.T, "bad name!")
		_, err = c.Create(bad, nil)
		c.Err("create_invalid_name", err)
		_, err = c.Create(c.Tgt.NewName(c.T, "badrole"), func(in *lambda.CreateFunctionInput) { in.Role = aws.String("not-an-arn") })
		c.Err("create_invalid_role", err)
		_, err = c.Cl.PublishVersion(c.Ctx, &lambda.PublishVersionInput{FunctionName: fnName(name), CodeSha256: aws.String("nope")})
		c.Err("publish_bad_sha", err)
		_, err = c.Cl.PutFunctionConcurrency(c.Ctx, &lambda.PutFunctionConcurrencyInput{FunctionName: fnName(name), ReservedConcurrentExecutions: aws.Int32(-1)})
		c.Err("reserved_negative", err)
		c.Rec("memory_after", num(c.Latest(name).MemorySize))
	},
	Expect: map[string]Expectation{
		// T0 run 19bf12f0: AWS answered 400 to each of these; the code is from the documentation.
		"memory_too_small.http":    ex("400"),
		"timeout_too_big.http":     ex("400"),
		"invalid_runtime.http":     ex("400"),
		"create_invalid_name.http": ex("400"),
		"create_invalid_role.http": ex("400"),
		"reserved_negative.http":   ex("400"),
		"memory_too_small.err":     unsure("ValidationException"),
		"timeout_too_big.err":      unsure("ValidationException"),
		"invalid_runtime.err":      unsure("ValidationException"),
		"create_invalid_name.err":  unsure("ValidationException"),
		"create_invalid_role.err":  unsure("ValidationException"),
		"publish_bad_sha.err":      unsure("InvalidParameterValueException"),
		"reserved_negative.err":    unsure("ValidationException"),
		"memory_after":             ex("128"),
	},
	KnownFake: map[string]Known{
		"memory_after": {FakeVal: "<nil>", Reason: "El fake no aplica el default MemorySize=128 al crear (ver create_function_state)."},
	},
}

var tooManyRequests = Scenario{
	Name:     "too_many_requests_429",
	Doc:      "429 TooManyRequestsException. Provocarlo en AWS exige saturar la cuota de la cuenta; no se fuerza.",
	FakeOnly: "No se puede provocar de forma segura en AWS (exigiria saturar cuota); solo se verifica que el fake devuelve el codigo y el estado documentados.",
	Run: func(c *Ctx) {
		name := c.Setup("throttle")
		c.fake().RejectNext("UpdateFunctionConfiguration", &types.TooManyRequestsException{Message: aws.String("Rate exceeded")})
		_, err := c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), MemorySize: aws.Int32(256)})
		c.Err("throttled", err)
		c.Rec("throttled.changeApplied", yes(aws.ToInt32(c.Latest(name).MemorySize) == 256))
		_, err = c.Cl.UpdateFunctionConfiguration(c.Ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: fnName(name), MemorySize: aws.Int32(256)})
		c.Err("retry", err)
	},
	Expect: map[string]Expectation{
		"throttled.err": ex("TooManyRequestsException"), "throttled.http": ex("429"),
		"throttled.changeApplied": ex("no"),
		"retry.err":               ex("ok"),
	},
}

var resourceInUse = Scenario{
	Name:     "resource_in_use",
	Doc:      "ResourceInUseException (no es lo mismo que ResourceConflictException). No se conoce una llamada segura que lo provoque sobre una funcion descartable.",
	FakeOnly: "No hay forma segura y barata de provocarlo en AWS; solo se verifica el codigo y el estado documentados.",
	Run: func(c *Ctx) {
		name := c.Setup("inuse")
		c.fake().RejectNext("DeleteFunction", &types.ResourceInUseException{Message: aws.String("The operation conflicts with the resource's availability")})
		_, err := c.Cl.DeleteFunction(c.Ctx, &lambda.DeleteFunctionInput{FunctionName: fnName(name)})
		c.Err("delete", err)
	},
	Expect: map[string]Expectation{
		"delete.err": ex("ResourceInUseException"), "delete.http": ex("400"),
	},
}

var statesNotProvocable = Scenario{
	Name:       "states_inactive_failed",
	Assumption: "X3/X5",
	Doc:        "Supuesto de X3/X5: una version en State=Inactive se acepta en reuso y LastUpdateStatus=Failed se trata como fallo. Inactive aparece tras semanas sin uso y Failed exige romper la funcion a proposito: ninguno se provoca. Este escenario deja constancia de que el fake no puede representarlos.",
	FakeOnly:   "Inactive y Failed no se pueden provocar de forma segura en una funcion descartable.",
	Run: func(c *Ctx) {
		name := c.Setup("states")
		cfg := c.Latest(name)
		c.Rec("fake.canReportInactive", yes(cfg.State == types.StateInactive))
		c.Rec("fake.canReportFailed", yes(cfg.State == types.StateFailed || cfg.LastUpdateStatus == types.LastUpdateStatusFailed))
		c.Rec("fake.reportsLastUpdateStatus", yes(cfg.LastUpdateStatus != ""))
	},
	Expect: map[string]Expectation{
		"fake.canReportInactive":       ex("no"),
		"fake.canReportFailed":         ex("no"),
		"fake.reportsLastUpdateStatus": unsure("yes"),
	},
	KnownFake: map[string]Known{
		"fake.reportsLastUpdateStatus": {FakeVal: "no", Reason: instant + " El codigo que espera Successful/InProgress/Failed solo ve estados vacios con el fake."},
	},
}

// ---- small formatting helpers ----------------------------------------------

func yes(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func itoa(n int) string {
	return strconv.Itoa(n)
}

func archs(a []types.Architecture) string {
	out := make([]string, 0, len(a))
	for _, x := range a {
		out = append(out, string(x))
	}
	if len(out) == 0 {
		return "<none>"
	}
	return strings.Join(out, ",")
}

func envVars(cfg *types.FunctionConfiguration) string {
	if cfg.Environment == nil || len(cfg.Environment.Variables) == 0 {
		return "<nil>"
	}
	parts := []string{}
	for k, v := range cfg.Environment.Variables {
		parts = append(parts, k+"="+v)
	}
	return strings.Join(parts, ",")
}

func routing(r *types.AliasRoutingConfiguration) string {
	if r == nil {
		return "none"
	}
	return weights(r.AdditionalVersionWeights)
}

func versions(vs []types.FunctionConfiguration) string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, aws.ToString(v.Version))
	}
	return strings.Join(out, ",")
}

func regionOf(arn string) string  { return strings.Split(arn, ":")[3] }
func accountOf(arn string) string { return strings.Split(arn, ":")[4] }
