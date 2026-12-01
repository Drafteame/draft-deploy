# Runbook: suite de paridad del fake de Lambda (T0, DEV-892)

**NUNCA en producción ni en cuentas con tráfico real.**

La suite `internal/recovery/testkit/parity` (etiqueta de build `parity`) ejecuta las mismas llamadas de Lambda contra el fake de B1 (`testkit/fakes`) y, solo si se pide, contra una funcion Lambda descartable en una cuenta de dev. Compara codigos de error, estado HTTP y los campos relevantes de cada respuesta, y escribe un reporte. Cada diferencia es una correccion del fake de B1 o del codigo que asumio ese comportamiento.

Quien escribio la suite no la ejecuto contra AWS. La corre Nico y devuelve el reporte.

## 1. Que hace y que no hace

- Sin `DRAFT_DEPLOY_PARITY_AWS=1` solo corre el fake (la mitad AWS se salta con `t.Skip`) y compara el fake contra el "esperado" documentado en cada escenario.
- Con `DRAFT_DEPLOY_PARITY_AWS=1` crea funciones `draft-deploy-parity-<run>-<escenario>` con el tag `draft-deploy-parity=<run>`, las usa y las borra (`t.Cleanup`). Un guard sobre el cliente rechaza, antes de enviar nada, cualquier llamada sobre una funcion que no se haya creado en esa corrida o que no tenga el prefijo, y solo permite una lista cerrada de operaciones de Lambda. Antes de borrar verifica el prefijo y el tag.
- No toca otras funciones, ni IAM, ni S3, ni API Gateway, ni produccion. La unica llamada que no es de Lambda es `sts:GetCallerIdentity`, para comprobar que el perfil es la cuenta que se declaro.
- No se fuerza el 429 (`too_many_requests_429`) ni `ResourceInUseException`, ni los estados `Inactive` y `Failed`: esos escenarios son "solo fake" y el reporte lo dice.

## 2. Prerrequisitos

1. Una cuenta de dev descartable (o un sandbox) donde sea aceptable crear unas 26 funciones Lambda pequenas durante unos minutos. No usar produccion ni una cuenta compartida con trafico real.
2. Un perfil de AWS CLI para esa cuenta (`AWS_PROFILE`). La suite se niega a correr si: el perfil es `default` o contiene `prod`; estan definidas `AWS_ACCESS_KEY_ID`, `AWS_SESSION_TOKEN`, `AWS_WEB_IDENTITY_TOKEN_FILE` o `AWS_ROLE_ARN` (en el SDK preceden al perfil); el id de cuenta no son 12 digitos; el ARN del rol o la identidad que devuelve STS contienen `prod` (sin distinguir mayusculas); o la cuenta esta en `DRAFT_DEPLOY_PARITY_DENY_ACCOUNTS`. Tambien se niega si esta definida cualquier `AWS_ENDPOINT_URL*` (incluidas `_STS` y `_LAMBDA`), `AWS_CONFIG_FILE`, `AWS_SHARED_CREDENTIALS_FILE`, `AWS_CONTAINER_CREDENTIALS_FULL_URI`/`_RELATIVE_URI`, `AWS_CONTAINER_AUTHORIZATION_TOKEN`, `AWS_CA_BUNDLE`, `AWS_USE_FIPS_ENDPOINT` o `AWS_USE_DUALSTACK_ENDPOINT`: el chequeo de cuenta (STS) solo prueba algo sobre Lambda si ambos usan las mismas credenciales y el mismo endpoint, y estas variables pueden separarlos. No se permiten ni siquiera con justificacion: no hacen falta para esta suite.
   Limite inherente: un perfil cuyo bloque tenga `endpoint_url`, `credential_process`, `source_profile` encadenado o `role_arn` tambien puede mandar STS y Lambda a destinos distintos, y la suite no lo ve. Usar un perfil limpio (SSO o credenciales de una sola cuenta de dev, sin esas claves).
3. Un rol de ejecucion para las funciones (solo necesita ser asumible por `lambda.amazonaws.com`; no necesita ningun permiso, ni siquiera logs). Ejemplo de trust policy:
   `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
4. Permisos minimos del perfil sobre `arn:aws:lambda:<region>:<cuenta>:function:draft-deploy-parity-*` (y sus versiones y alias):
   `lambda:CreateFunction`, `lambda:DeleteFunction`, `lambda:GetFunction`, `lambda:UpdateFunctionCode`, `lambda:UpdateFunctionConfiguration`, `lambda:PublishVersion`, `lambda:ListVersionsByFunction`, `lambda:CreateAlias`, `lambda:UpdateAlias`, `lambda:GetAlias`, `lambda:PutFunctionConcurrency`, `lambda:DeleteFunctionConcurrency`, `lambda:GetFunctionConcurrency`, `lambda:PutProvisionedConcurrencyConfig`, `lambda:DeleteProvisionedConcurrencyConfig`, `lambda:GetProvisionedConcurrencyConfig`, `lambda:PutFunctionEventInvokeConfig`, `lambda:DeleteFunctionEventInvokeConfig`, `lambda:GetFunctionEventInvokeConfig`, `lambda:AddPermission`, `lambda:RemovePermission`, `lambda:GetPolicy`, `lambda:TagResource`, `lambda:UntagResource`, `lambda:ListTags`.
   Mas `iam:PassRole` sobre el rol de ejecucion (condicion `iam:PassedToService=lambda.amazonaws.com`). `sts:GetCallerIdentity` no requiere permiso.
   `lambda:ListFunctions` (recurso `*`) va en una politica aparte, adjuntada solo cuando se corre el sweep de la seccion 8: la suite normal no lo necesita. `lambda:ListProvisionedConcurrencyConfigs` va en la politica principal (sobre las funciones `draft-deploy-parity-*`) porque la limpieza de cada funcion la usa para borrar explicitamente la provisioned concurrency antes de `DeleteFunction`, y tambien la usa la verificacion manual de la seccion 8; con permiso denegado la limpieza lo reporta como `BILLABLE?`.
5. Go y el repo en esta rama. Para compilar la suite sin ejecutarla: `go vet -tags parity ./internal/recovery/testkit/parity/...`.

## 3. Variables de entorno

| Variable | Obligatoria con AWS | Para que |
|---|---|---|
| `DRAFT_DEPLOY_PARITY_AWS` | si, exactamente `1` | Activa la mitad AWS. Cualquier otro valor no vacio falla. |
| `AWS_PROFILE` | si | Perfil de la cuenta de dev. |
| `AWS_REGION` | si | Region de las funciones. |
| `DRAFT_DEPLOY_PARITY_ROLE_ARN` | si | Rol de ejecucion (debe ser de la misma cuenta). |
| `DRAFT_DEPLOY_PARITY_ACCOUNT_ID` | si | Id de 12 digitos de la cuenta de dev; se compara con STS antes de crear nada. |
| `DRAFT_DEPLOY_PARITY_DENY_ACCOUNTS` | no | Cuentas prohibidas separadas por coma (por ejemplo las de produccion): la suite falla si la del perfil o la del rol coincide. Recomendado. |
| `DRAFT_DEPLOY_PARITY_REPORT_DIR` | no | Carpeta del reporte (por defecto `parity-report/` junto a los tests, ignorada por git). |
| `DRAFT_DEPLOY_PARITY_SWEEP` | no | Con `1` (y `..._AWS=1`) `TestParitySweep` borra restos de corridas interrumpidas. Solo se exporta para el sweep: con `1` exportado `TestParity` se niega a correr, y el sweep se niega si `-run` no es exactamente `^TestParitySweep$` (si no, una corrida normal barreria las funciones de todas las corridas). |

Si falta una variable, la suite falla con un mensaje que lista todo lo que falta, sin llamar a AWS.

## 4. Comando exacto

Solo el fake (lo que corre CI, sin AWS):

```
go test -tags parity -run TestParity -v ./internal/recovery/testkit/parity/...
```

Fake y AWS. **`-timeout 60m` es obligatorio**: el default de `go test` (10 minutos) corta con un panic y en ese caso `t.Cleanup` NO corre y quedan funciones (y provisioned concurrency, que cuesta) en la cuenta. La suite tiene ademas su propio limite global de 45 minutos (15 por escenario), para que sus llamadas fallen y la limpieza corra antes de que `go test` mate el proceso. `-p 1` evita correr dos paquetes a la vez.

```
DRAFT_DEPLOY_PARITY_AWS=1 AWS_PROFILE=<perfil-dev> AWS_REGION=<region> \
  DRAFT_DEPLOY_PARITY_ROLE_ARN=arn:aws:iam::<cuenta>:role/<rol-de-ejecucion> \
  DRAFT_DEPLOY_PARITY_ACCOUNT_ID=<cuenta> \
  go test -tags parity -timeout 60m -p 1 -run '^TestParity$' -v ./internal/recovery/testkit/parity/...
```

Para una sola area: `-run '^TestParity$/permissions'` (el filtro es por nombre de escenario; ver `scenarios.go`).

Duracion estimada: 8 a 20 minutos (esperas de Pending y de provisioned concurrency; `revision_id_changing_operations` espera a que la funcion quede idle tras cada una de ~25 operaciones).

## 5. Costos

Despreciables: unas 26 funciones de 128 MB que casi no se invocan (la suite no invoca ninguna), y una configuracion de provisioned concurrency de 1 unidad sobre una version que dura unos minutos y se borra dentro del escenario (centavos como mucho). Lambda no cobra por funciones sin invocar.

## 6. Como leer el reporte

Se escribe en `parity-report/parity-report.md` y `.json` (tambien sin AWS). Una fila por hecho:

| Columna | Significado |
|---|---|
| Escenario | Nombre del escenario (`Scenarios()` en `scenarios.go`). |
| Supuesto que sostiene | Supuesto no verificado de otra tarea (X3, X5, X7, X8) que el escenario confirma o refuta. |
| Hecho | `paso.campo`. `.err` es el codigo de error de smithy (`ok` si no hubo), `.http` el estado HTTP. Los valores volatiles (ids, fechas, ARNs con cuenta, hashes) no se guardan: solo `changed`/`same`/`set` o el valor estable. |
| Fake / AWS | Lo observado en cada lado. `<missing>` = el hecho no se registro en ese lado. `NOT_MODELED` = el fake no implementa la llamada. |
| Esperado | Lo que se cree de Lambda real; `(no verificado)` si es creencia y no hecho comprobado. |
| Estado | `IGUAL`, `DIFERENTE (conocida)` (el fake esta declarado como distinto, con la razon en Nota), `DIFERENTE (NUEVA)` (falla el test), `SIN AWS`, `SOLO FAKE`. |

Al final del `.md` hay una tabla **operacion x recurso** (`revision_id_changing_operations`, supuesto "L1/L3 drift por RevisionId"): para cada operacion, si cambia el RevisionId de `$LATEST`, de la version publicada, del alias visto con `GetFunction(Qualifier=alias)` y de `GetAlias`, como `fake / AWS` ("cambia" / "no cambia" / `NOT_MODELED`). Una celda `error:<codigo>` significa que la llamada fallo (AccessDenied, ValidationException, 409...) y no midio nada: no es "no cambia". Incluye el cambio de una variable de entorno sin cambiar las claves.

Una `DIFERENTE (NUEVA)` hace fallar el test: es un descubrimiento. Una `conocida` no falla mientras el fake siga dando exactamente el valor declarado (`KnownFake` fija el valor del fake, no solo la clave): si el fake cambia de valor, o si la divergencia desaparece (fake y AWS, o fake y esperado, coinciden), el test falla hasta actualizar o borrar la declaracion. Las llamadas que el fake no implementa se declaran con `NotModeled`, que falla cuando el fake deja de devolver `NOT_MODELED`. Es una deuda: el fake devuelve algo distinto de AWS. Si la Nota dice que AWS devolvio algo distinto del "esperado", hay que corregir `Expect` en el escenario.

## 7. Como anotar divergencias

Por cada fila `DIFERENTE` (conocida o nueva), una entrada con: escenario y hecho, valor del fake, valor de AWS, y la decision:

1. Corregir el fake de B1 (`testkit/fakes/lambda.go`), en un PR de B1, cuando el codigo de produccion se apoya en ese comportamiento.
2. Corregir el codigo que asumio el comportamiento (X3, X5, X7, X8...), cuando AWS contradice el supuesto.
3. Dejar la divergencia declarada (`KnownFake` del escenario, con el valor que da el fake) cuando no importa para el producto.

Despues de corregir, volver a correr la suite: la fila debe pasar a `IGUAL` y se borra la entrada de `KnownFake`. Pegar el reporte en STATUS.md o en el PR.

> **Measured on AWS (T0 parity run):** a `PutProvisionedConcurrencyConfig` on an alias right after it moved to another version (the PC is IN_PROGRESS) is REJECTED with HTTP 400 `InvalidParameterValueException`, both with a changed value and with the same value; afterwards the config is unchanged (requested 1, allocated 0, IN_PROGRESS). While the Puts are rejected only the alias's own RevisionId changes (v2 and $LATEST do not); when the re-provisioning finishes, v1, v2 and the alias change. The fake does the same by default (`SetRejectPutDuringProvisioning("")` / `SetAcceptPutDuringProvisioning` bring the old accepting behavior back for tests). The message text was not recorded; the fake's text is its own. **Still NOT measured:** a `DeleteProvisionedConcurrencyConfig` during IN_PROGRESS (the fake accepts it, unsure). Because a 400 `InvalidParameterValueException` is also what a real validation error looks like, the runtime step re-reads the PC after such an error before it decides (see CONTRACTS.md).

## 8. Limpieza si algo quedo

La suite borra al terminar cada escenario y al final de la corrida. Si se interrumpio (Ctrl-C, corte de red, `go test` mato el proceso por timeout) o el reporte dice `cleanup ... delete it by hand`:

1. Listar por prefijo (solo lectura, necesita `lambda:ListFunctions`):
   `aws lambda list-functions --profile <perfil-dev> --region <region> --query "Functions[?starts_with(FunctionName, 'draft-deploy-parity-')].FunctionName" --output text`
2. Borrado automatico (solo funciones con prefijo Y tag `draft-deploy-parity`). **El sweep borra las funciones con ese prefijo y tag de TODAS las corridas, incluidas las de otra persona que este corriendo la suite al mismo tiempo en la misma cuenta.** Coordinar antes.
   `DRAFT_DEPLOY_PARITY_SWEEP=1 DRAFT_DEPLOY_PARITY_AWS=1 AWS_PROFILE=<perfil-dev> AWS_REGION=<region> DRAFT_DEPLOY_PARITY_ROLE_ARN=<rol> DRAFT_DEPLOY_PARITY_ACCOUNT_ID=<cuenta> go test -tags parity -timeout 60m -p 1 -run '^TestParitySweep$' -v ./internal/recovery/testkit/parity/...`
3. A mano, si hace falta: `aws lambda delete-function --function-name <nombre>` solo para nombres que empiecen con `draft-deploy-parity-`.
4. Ni `cleanupPC` (escenarios) ni `deleteOwned` (limpieza de cada funcion) reintentan: una provisioned concurrency que todavia esta `IN_PROGRESS` puede rechazar el borrado. El error `BILLABLE` es visible en la salida del test; el remedio es manual: listar y borrar por prefijo (pasos 1 a 3 y el comando de abajo).
5. **Verificar que no quedo provisioned concurrency** (cuesta): antes de borrar la funcion, `aws lambda list-provisioned-concurrency-configs --function-name <nombre> --profile <perfil-dev> --region <region>` debe devolver una lista vacia (si no, borrarla con `aws lambda delete-provisioned-concurrency-config --function-name <nombre> --qualifier <alias-o-version>`). Que borrar una funcion borre tambien su provisioned concurrency es lo esperado pero **no esta verificado**; si la funcion ya no existe, mirar la factura (Cost Explorer, Lambda, "Provisioned Concurrency") al dia siguiente.

## 9. Escenarios

| Escenario | Que comprueba | Supuesto |
|---|---|---|
| `create_function_state` | CreateFunction, Pending -> Active, LastUpdateStatus, defaults de la respuesta | |
| `create_duplicate_409` | 409 al crear una funcion que existe | |
| `defaults_normalization` | Defaults que AWS devuelve: ephemeral 512, tracing PassThrough, SnapStart None | X3 |
| `update_code` | UpdateFunctionCode: CodeSha256, RevisionId, InProgress, Publish | |
| `update_config` | UpdateFunctionConfiguration: campos pedidos cambian, el resto se conserva | |
| `update_in_progress_409` | Funcion ocupada: 409 ResourceConflictException. **Depende de una carrera**: si el primer update termina antes de que llegue el segundo no hay 409 (en la practica un update tarda segundos); si sale `ok` en AWS, repetir la corrida antes de concluir nada | |
| `publish_version` | Publicar con y sin cambios: sin cambios no crea version; RevisionId; CodeSha256. El `State` de la version publicada puede ser `Pending` un rato | |
| `publish_stale_revision_412`, `stale_revision_412` | 412 con RevisionId viejo | |
| `version_immutable` | Las versiones publicadas no cambian | |
| `alias_lifecycle`, `alias_routing`, `alias_errors` | Alias, RoutingConfig, RevisionId del alias, 404/412 | |
| `reserved_concurrency`, `provisioned_concurrency` | Concurrencia y estado IN_PROGRESS -> READY | |
| `provisioned_concurrency_alias_move` | UpdateAlias of an alias that has provisioned concurrency (1 unit, deleted inside the scenario, about 95 s): RevisionIds of v1, v2, the alias and $LATEST right after the call, when the PC is READY and 3 s later. Answered by run 272be83e (see section 11): the PC goes IN_PROGRESS, v2 moves at once, and alias, v1 and v2 move when it is READY | L1/L3 drift por RevisionId |
| `provisioned_concurrency_put_during_in_progress` | PutProvisionedConcurrencyConfig on an alias right after it moved (PC IN_PROGRESS): with a CHANGED value (2) and with the SAME value as before the move (1): error code and HTTP status of each, the PC status and the requested and allocated values after each, the final status and requested value once READY (6 minutes at most), and the RevisionIds of v1, v2, the alias and $LATEST relative to the previous reading. **Measured on AWS**: both Puts get 400 `InvalidParameterValueException`, the config stays IN_PROGRESS with requested 1 and allocated 0, only the alias RevisionId moves while they are rejected, and v1, v2 and the alias move at READY; the expectations are firm and the fake rejects by default. A Delete during IN_PROGRESS is not part of this scenario (unmeasured). Run just this one (about 5 to 8 minutes, 1 or 2 PC units deleted inside the scenario): `-run 'TestParity/provisioned_concurrency_put_during_in_progress'` | PC Put during re-provisioning |
| `getfunction_carries_tags_and_concurrency` | Call diet (docs/recovery/RATE-LIMIT.md): the observation reads tags and reserved concurrency from `GetFunction` (own 100 req/s bucket) instead of `ListTags` / `GetFunctionConcurrency` (15 req/s control plane). Records `GetFunction($LATEST)` Tags and `Concurrency` with no reservation, with 1, with an explicit 0 and after the delete; the same through `Qualifier` = version and = alias (recorded, not relied on); GetFunction Tags against ListTags right after a TagResource. Only `GetFunction($LATEST).Tags` is MEASURED (scenario `tags`); everything else is marked `unsure`. Needs `lambda:ListTags` in the role (AWS omits Tags silently without it). Reserved concurrency 1 / 0 may be rejected in an account with little unreserved concurrency. Run just this one: `-run 'TestParity/getfunction_carries_tags_and_concurrency'` | Call diet: GetFunction carries tags and concurrency |
| `permissions_revision` | Un cambio de permisos mueve el RevisionId de la funcion | X7 |
| `permissions_qualifier_revision` | De donde sale el RevisionId aceptado con Qualifier (a: GetFunction sin qualifier, b: GetFunction con Qualifier, c: GetPolicy, d: GetAlias, e: viejo) y si un permiso calificado mueve el de $LATEST | X7/X8 |
| `permissions_duplicate_vs_stale` | AddPermission repetido: 409; con RevisionId viejo, 412 o 409 primero | X7/X8 |
| `revision_id_changing_operations` | Operacion x recurso: que cambia el RevisionId de $LATEST, de la version, del alias y de GetAlias (config sin cambios, solo memoria, env con mismas claves y valor nuevo, codigo, publicar, tags, concurrencia, async config, provisioned, permisos con y sin Qualifier, alias) | L1/L3 drift por RevisionId |
| `tags` | Tag/Untag/ListTags, RevisionId no se mueve | |
| `delete_function` | Borrar version, version en uso por alias, qualifier invalido, funcion; 404 despues | |
| `list_versions_paging` | MaxItems, Marker, NextMarker | |
| `not_found_404` | 404 en cada llamada sobre funcion o version inexistente | |
| `validation_errors` | ValidationException / InvalidParameterValueException | |
| `too_many_requests_429`, `resource_in_use` | Solo fake (no se provocan en AWS) | |
| `states_inactive_failed` | Solo fake: el fake no puede representar Inactive ni Failed | X3/X5 |

## 10. Known fake divergences after the first T0 run (run 19bf12f0, us-east-2)

The fake was corrected for what that run confirmed: RevisionId of $LATEST moves with PutFunctionConcurrency, PutProvisionedConcurrencyConfig, TagResource and UntagResource; updates leave the function InProgress (409 on a change until it settles, `SetUpdateSettleReads`); resource policies (AddPermission, RemovePermission, GetPolicy) have their own RevisionId and do not move the function's; ListVersionsByFunction pages (default 50, Marker/NextMarker); DeleteFunction of a missing version and a repeated DeleteProvisionedConcurrencyConfig return OK; invalid inputs return a ValidationException (HTTP 400); environment keys must match `[a-zA-Z]([a-zA-Z0-9_])+`.

Still unconfirmed until the next owner run (the `revision_id_changing_operations` scenario aborted on the environment key): whether DeleteFunctionConcurrency, DeleteProvisionedConcurrencyConfig, the event invoke config calls, UpdateAlias and qualified permissions move the RevisionId of $LATEST, the version, the alias and GetAlias; the order of the checks when a request is both stale and a duplicate; the exact error code of the validations other than the environment keys.

Remaining declared divergences are listed in `KnownFake` of each scenario (defaults of CreateFunction, Pending state, provisioned concurrency READY at once, the states Inactive and Failed).

## 11. Known fake divergences after the second T0 run (run d15f566a, us-east-2)

The fake was corrected for what that run confirmed:

- The settled RevisionId of an update is not the one of its response (`settled.revisionEqualsResponse` = no in `update_code` and `update_config`). The fake models it with `SetRevisionMovesOnSettle`, ON by default, and production chains the settled RevisionId. The open question is whether the settled RevisionId is STABLE afterwards (`settled.stable`, measured by the next run).
- PutProvisionedConcurrencyConfig on an alias changes the RevisionId of the version the alias points to (and the one of $LATEST); DeleteProvisionedConcurrencyConfig on an alias changes the one of the version, of $LATEST and of GetFunction(alias). The alias RevisionId does not change.
- For a qualifier that is an alias, the RevisionId of the policy IS the alias RevisionId (`policy.qualifierEqualsAlias` = yes): AddPermission accepts it, and AddPermission and RemovePermission with that Qualifier change it (and not the one of $LATEST). GetFunction(qualifier)'s and $LATEST's RevisionIds are a 412.
- RemovePermission of a statement that does not exist is a 404 whatever the RevisionId; AddPermission of a duplicate statement id is a 409 even with a stale RevisionId (the duplicate is evaluated first).

Unconfirmed, measured by the third owner run (marked `unconfirmed: measure` in the scenarios): whether the RevisionId read right after settled stays stable (`settled.stable`); PutFunctionEventInvokeConfig with Qualifier=alias (`put_event_invoke_config_alias` in `revision_id_changing_operations`); RemovePermission of an existing statement with GetFunction(qualifier)'s RevisionId (`remove_existing_with_getFunctionQualifier`); provisioned concurrency on a version qualifier; the first AddPermission of an alias carrying a RevisionId. The fake models none of these as an asynchronous or extra RevisionId movement.

Answered by the third owner run (run 272be83e, us-east-2), `provisioned_concurrency_alias_move`: moving an alias that has provisioned concurrency to another version (UpdateAlias) re-provisions the PC for the new version. Right after the call the PC status is IN_PROGRESS (about 3 minutes in the scenario) and the RevisionId of the new version (v2) has changed; the alias RevisionId changed too, and v1 and $LATEST did not. When the PC is READY again the RevisionIds of the alias, v1 and v2 all change again; $LATEST never moves. Once READY, nothing moves any more (`move_later` is `same`). The fake models it (`reprovision` and `finishMove` in `fakes/lambda.go`): UpdateAlias to a different version on an alias with a PC sets it IN_PROGRESS (for `SetProvisionedReadyAfter` reads, at least one) and moves the new version's RevisionId; at the READY transition the alias, the old version and the new version move. A rollback behaves the same. A move of an alias without a PC changes nothing new. The first Put's IN_PROGRESS to READY does not move RevisionIds (unchanged).

What the alias step (X6) does about it: the alias RevisionId can move between its `GetAlias` and its `UpdateAlias` when the PC of a moved alias turns READY. A 412 is then re-read: if the version and the weights of the alias are exactly what the step read before, the call is sent again with the new RevisionId (at most 3 `UpdateAlias` calls per move, no sleep, `Lease.Guard` before each); if the routing is different somebody else moved the alias and the step is closed as before (verified, FAILED, nothing overwritten). The same applies to the rollback and restore moves. The close of a deploy and of a rollback also waits (bounded, 15 minutes) for a PC that is IN_PROGRESS and observes once more after it is READY, because the alias, v1 and v2 RevisionIds that go into the baseline settle only then.
