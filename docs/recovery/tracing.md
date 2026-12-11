# Guía de diagnóstico con trazas (deploys recuperables)

Para quien está de guardia. Responde tres preguntas sin abrir logs: dónde se fue el tiempo, qué falló y por qué, y qué
pasó entre re-runs de la misma operación.

Fuente de verdad de los nombres: `internal/recovery/telemetry` (`names.go`, `attrs.go`, `errors.go`, `correlation.go`) y
la sección "Telemetry" de [CONTRACTS.md](CONTRACTS.md). Esta guía no define nada: si un nombre no está en el código, no existe.
El catálogo es cerrado (ver sección 6).

> **Detail (read first).** By default (`DRAFT_DEPLOY_OTEL_DETAIL` unset or `phases`) a run exports the phase model:
> `deploy` > `deploy.preflight`, `deploy.package`, `deploy.prepare`, `deploy.publish` > `deploy.function` (one per function), `deploy.traffic_swap` >
> `deploy.stage`, `deploy.finalize`. A step, a ledger write, an observation or a validation is not a span there: it is
> added to the span of its phase as attributes and events, and the AWS calls are the counters `aws.calls`,
> `aws.retries` and `aws.throttles`. The tree and the queries below, with `recovery.step`, `recovery.observe`,
> `recovery.plan` and the rest, describe `DRAFT_DEPLOY_OTEL_DETAIL=full`, a debug mode for one deploy run by hand (too many spans for CI Visibility: backend-ci never sets it). The phase model keeps `deploy.strategy`, the class counts, `traffic.percent`, the stage validation and `rollout.decision`. See
> "Detail: the phase model" in [CONTRACTS.md](CONTRACTS.md).

Convenciones de esta guía:

- `valor` entre comillas de código es literal. Un nombre de span, atributo o evento se escribe tal cual está en el código.
- **[T3]** = "verificar en T3" (día de prueba en dev): la sintaxis o el comportamiento depende de Datadog y no se pudo
  probar sin consultarlo. Se prueba una vez en dev y se corrige acá.
- **[cuando lo cablee X]** = el contrato lo exige, pero la tarea X todavía no lo implementó.

## 0. Dos vistas, dos límites (leer primero)

Las trazas llegan a Datadog por dos caminos y no ven lo mismo. Saber cuál estás mirando evita perder media hora.

| | CI Visibility (replay de `otel-ci-spans`) | APM (exporter `otlp`) **[T3: confirmar que el servicio exporta por OTLP a APM]** |
|---|---|---|
| Qué es | El archivo OTLP del runner se reenvía como spans custom del job de GitHub (`backend-ci`, `docs/pipeline-tracing.md`). | Los spans llegan directo a Datadog con el exporter `otlp` de draft-deploy #23. |
| Atributos string y bool | Tags: `deploy.service:platform-test`, `step.already_applied:true`. | Atributos del span: `@deploy.service:platform-test`. |
| Atributos numéricos | **Measures** (se buscan con `@`): `@step.wait_ms:>30000`. | Atributos numéricos: `@step.wait_ms:>30000`. |
| Eventos (`retry`, `lease.lost`...) | **No se replican** (solo se mira `exception`, que no usamos). Usá los contadores (`step.retry.count`...). | Se ven en la pestaña de eventos del span. |
| Span link (`deploy.resumed`) | **No se replica.** Unir re-runs con `deploy.op.id`. | Se ve en Span Links. |
| `error.message` | El replay pisa el tag con la descripción del status, que es la **clase** (`throttle`...), no el texto. El texto completo solo está en APM. | Texto completo (hasta 1 KiB) + `error.type` + `error.stack` (hasta 4 KiB). |
| Presupuesto | `max-spans` = 200 **por replay (por job)**, gana lo más superficial. Un deploy de 14 funciones y 31 pasos genera unos 450-500 spans: con el tope se conservan `deploy` y `recovery.step` pero se pierden las fases (`recovery.step.*`), las llamadas AWS, los polls y los últimos pasos. | Sin recorte propio; depende del sampling del backend. |

Por eso cada query de la sección 4 trae las dos formas cuando existen. Los atributos numéricos siempre van con `@`.

Consecuencias prácticas:

- Para deploys de más de ~10 pasos, la cascada completa (fases, llamadas AWS, polls) solo se ve en APM.
- Q1-Q7 siguen sirviendo en CI Visibility: los atributos que usan están en `deploy` y `recovery.step`, que sobreviven al tope. Los pasos finales de un deploy grande pueden faltar.
- En CI Visibility, `error.type` y `error.stack` llegan como tags string truncados; `error.message` llega pisado por la clase.
- `plan.drift.functions` (lista) llega a CI Visibility como un único tag con los valores unidos por coma **[T3: confirmar el formato]**.
- **Recomendación para O3**: evaluar subir `--max-spans` solo para draft-deploy (por ejemplo 500) o filtrar los spans de polling. Costo: una request HTTPS por span, `concurrency` 4, `deadline` 180 s.

## 1. Qué es una traza de un deploy recuperable

Cada comando que actúa sobre una operación abre **un `deploy`**: `deploy`, `resume`, `rollback`, `takeover`,
`adopt`, `reauthorize` o `cancel` (atributo `deploy.command`). Una operación que se corta y se retoma tiene **varios
runs**, cada uno en su propia traza, unidos por `deploy.op.id` y por un span link.

Los nombres de span son fijos. Lo variable (servicio, función, paso) está en atributos, nunca en el nombre.

```text
draft-deploy deploy                      raíz de #23 (hijo del TRACEPARENT de CI)
└── deploy                         un run de una operación
    ├── recovery.package.fetch           S3 get + verificación de hash
    ├── recovery.lease.acquire           lease.outcome: acquired | busy | stale_takeover_required
    ├── recovery.lease.renew             uno por renovación (cada 1 min)
    ├── recovery.onboard                 solo primer deploy
    ├── recovery.observe
    │   └── recovery.observe.function    una por función
    ├── recovery.plan                    clasificación + drift + generación + regla IAM
    ├── recovery.step                    UNO POR PASO
    │   ├── recovery.step.intent         escritura INTENT en DynamoDB
    │   ├── <span de otelaws>            p. ej. Lambda.UpdateFunctionCode (de #23)
    │   ├── recovery.step.wait           polling hasta que Lambda termina de actualizar
    │   ├── recovery.step.verify         solo si quedó UNKNOWN o se retoma
    │   └── recovery.step.confirm        escritura CONFIRMED/FAILED en DynamoDB
    ├── recovery.validate                healthcheck + tasa de errores
    ├── recovery.prune
    ├── recovery.close                   transacción de cierre + baseline
    ├── recovery.baseline.put / .get
    ├── recovery.takeover
    ├── recovery.adopt
    ├── recovery.reauthorize
    └── recovery.cancel
```

Los últimos cuatro (`takeover`, `adopt`, `reauthorize`, `cancel`) son agregados al catálogo del PLAN (ver CONTRACTS.md,
"Catalog additions"): describen la acción dentro del run correspondiente.

Tipos de paso (`step.kind`, valores de `model.StepKind`): `CREATE_FUNCTION`, `UPDATE_CODE`, `UPDATE_PUBLISHED_CONFIG`,
`PUBLISH_VERSION`, `UPDATE_UNPUBLISHED_FIELD`, `PREFLIGHT`, `UPDATE_ALIAS`, `VALIDATE_STAGE`, `VALIDATE_SERVICE`,
`ENSURE_IAM`, `RECONCILE_HTTP_API`, `SYNC_TRIGGERS`, `DELETE_FUNCTION`, `TAKEOVER`, `ADOPT`.

### Traza sana (resumida)

Un deploy de 2 funciones que cierra a la primera. Los tiempos son ilustrativos.

```text
deploy                  deploy.command=deploy deploy.service=platform-test deploy.stage=dev
|                             deploy.resumed=false deploy.outcome=succeeded deploy.steps.count=5   41.2s
├─ recovery.package.fetch     package.hash=9f2c... package.bytes=18331204 package.files=2        1.1s
├─ recovery.lease.acquire     lease.outcome=acquired deploy.lease.epoch=7                        0.1s
├─ recovery.observe           observe.functions.count=2                                          1.0s
├─ recovery.plan              plan.functions.changed_code=2 plan.drift.detected=false            0.2s
├─ recovery.step              step.seq=1 step.kind=UPDATE_CODE step.function=api-handler          9.8s
|  |                          step.status=CONFIRMED step.attempts=1 step.retry.count=0
|  |                          step.throttled.count=0 step.already_applied=false
|  |                          step.wait_ms=7900 step.wait.polls=8
|  ├─ recovery.step.intent                                                                       0.04s
|  ├─ Lambda.UpdateFunctionCode                                                                  1.6s
|  ├─ recovery.step.wait      step.wait_ms=7900 step.wait.polls=8                                7.9s
|  └─ recovery.step.confirm                                                                      0.05s
├─ recovery.step              step.seq=2 ... (igual para la otra función)
├─ recovery.step              step.seq=5 step.kind=UPDATE_ALIAS ...
├─ recovery.validate          validation.traffic_class=with_traffic validation.error_rate=0
|                             validation.threshold=0.01 validation.decision=promote            12.0s
├─ recovery.prune             prune.deleted=1                                                    0.3s
└─ recovery.close             db.transaction.items=3                                             0.1s
```

Cómo se lee: el tiempo se va en `recovery.step.wait` (Lambda terminando de actualizar) y en `recovery.validate`. Eso es
normal. Un `recovery.lease.renew` corto aparece cada minuto en deploys largos.

### Traza con un paso en UNKNOWN

El runner murió (o AWS no contestó) a mitad de un paso. Son **dos trazas**: la del run cortado y la del re-run.

Run 1 (cortado): el paso quedó en `INTENT`/`UNKNOWN` y no hay `recovery.step.confirm`.

```text
deploy                  deploy.resumed=false deploy.outcome=failed  (o falta si el proceso murió)
└─ recovery.step              step.seq=2 step.kind=UPDATE_CODE step.function=api-handler
   |                          step.status=UNKNOWN error.class=timeout (o lost_response)
   ├─ recovery.step.intent
   ├─ Lambda.UpdateFunctionCode      <- la llamada salió; no sabemos si AWS la aplicó
   └─ (sin recovery.step.confirm)
```

Run 2 (re-run, `deploy.command=resume`): tiene un span link a la traza del run 1 y primero pregunta a AWS.

```text
deploy                  deploy.resumed=true deploy.run.attempt=2 deploy.lease.epoch=8
├─ recovery.lease.acquire     lease.outcome=acquired
├─ recovery.step              step.seq=2 step.status=CONFIRMED step.already_applied=true
|  └─ recovery.step.verify    evento verify.already_applied    <- AWS ya tenía el cambio: no se repitió la llamada
└─ recovery.step              step.seq=3 ... continúa
```

Si en vez de `already_applied=true` ves una llamada nueva de `otelaws` bajo el paso, AWS no tenía el cambio y se aplicó
ahora. Un paso que **sigue** en `UNKNOWN` tras el verify, o un `deploy.outcome=blocked` con
`deploy.block.reason=AWS_RESULT_UNKNOWN`, es un caso para una persona (ver sección 5, escenario 3).

## 2. Atributos, eventos y clases de error

El tipo es el de OpenTelemetry: **n** = entero, **f** = decimal, **s** = string, **b** = bool, **s[]** = lista de strings.
Regla general: **los ceros se omiten** salvo donde se indica "siempre" (ver sección 7).

### 2.1 Comunes: en `deploy` y copiados a cada `recovery.step`

| Atributo | Tipo | Cuándo está | Ejemplo |
|---|---|---|---|
| `deploy.command` | s | siempre | `deploy`, `resume`, `rollback`, `takeover`, `adopt`, `reauthorize`, `cancel` |
| `deploy.service` | s | siempre | `platform-test` |
| `deploy.stage` | s | siempre | `dev` |
| `deploy.op.id` | s | cuando el run conoce la operación | `op-42` |
| `deploy.op.kind` | s | idem | `DEPLOY`, `ONBOARD`, `ADOPT` |
| `deploy.op.direction` | s | idem | `FORWARD`, `ROLLBACK` |
| `deploy.request.hash` | s | cuando se conoce el pedido | `9f2c...` |
| `deploy.release.id` | s | si hay release | `rel-2026-11-25` |
| `deploy.generation.base` | n | si > 0 | `12` |
| `deploy.generation.closed` | n | si > 0, al cerrar | `13` |
| `deploy.lease.epoch` | n | si > 0, tras tomar la reserva | `7` |
| `deploy.run.attempt` | n | si > 0 | `2` |
| `deploy.resumed` | b | **siempre** (`false` también) | `true` |
| `deploy.functions.count` | n | si > 0 | `14` |
| `deploy.steps.count` | n | si > 0 | `31` |

Solo en `deploy` (no se copian a los pasos):

| Atributo | Tipo | Cuándo está | Ejemplo |
|---|---|---|---|
| `deploy.outcome` | s | al terminar el run | `succeeded`, `blocked`, `rolled_back`, `failed`, `busy` |
| `deploy.block.reason` | s | solo si `blocked` | `DRIFT`, `UNSUPPORTED_CHANGE`, `AWS_RESULT_UNKNOWN`, `AWS_ERROR`, `CHECK_FAILED`, `LEASE_LOST`, `ARTIFACT_UNAVAILABLE`, `INCOMPATIBLE_EXECUTOR`, `CODE_STORAGE_QUOTA`, `MANUAL_INTERVENTION` |
| `deploy.block.step` | s | solo si `blocked` por un paso | `op-42#STEP#000000000007` |
| `busy.waited_s` | n | span `deploy.wait` (`--wait-busy`) | `210` |
| `deploy.error.id` | s | solo si el deploy no terminó bien (catálogo de outcomes) | `rolled_back.no_data`, `stale_package`, `busy`, `blocked.drift` |
| `deploy.error.title` | s | junto con `deploy.error.id` | `tracehttp was rolled back: the new version could not be validated` |
| `deploy.error.action` | s | junto con `deploy.error.id` | `Check the logs and metrics of the green version, then re-deploy or call platform.` |

`deploy.outcome` no tiene valor `canceled`: un cancelado se ve por `deploy.command:cancel` (span `recovery.cancel`) y por
`error.class:canceled` en el span donde se detectó (sección 5, escenario 11).

### 2.2 `recovery.step`

| Atributo | Tipo | Cuándo está | Ejemplo |
|---|---|---|---|
| `step.seq` | n | siempre (al abrir) | `7` |
| `step.kind` | s | si se conoce | `UPDATE_CODE` |
| `step.function` | s | si el paso es de una función | `api-handler` |
| `step.status` | s | al cerrar el paso | `CONFIRMED`, `FAILED`, `UNKNOWN` (el modelo tiene además `INTENT`) |
| `step.attempts` | n | siempre (al cerrar) | `2` |
| `step.retry.count` | n | siempre | `1` |
| `step.retry.backoff_ms` | n | siempre; total en backoff | `800` |
| `step.throttled.count` | n | siempre | `3` |
| `step.already_applied` | b | siempre | `true` |
| `step.wait_ms` | n | solo si el paso esperó | `7900` |
| `step.wait.polls` | n | solo si el paso esperó | `8` |
| `lambda.revision_id.before` | s | pasos que miran la revisión | `a1b2...` |
| `lambda.revision_id.after` | s | idem | `c3d4...` |
| `lambda.version` | s | al publicar versión | `42` |
| `lambda.code_sha256` | s | pasos de código (es un digest, nunca código) | `Zm9v...` |
| `lambda.code_size_bytes` | n | pasos de código | `18331204` |
| `lambda.memory_mb` | n | solo si el paso lo cambia | `512` |
| `lambda.timeout_s` | n | solo si el paso lo cambia | `30` |
| `lambda.provisioned.requested` | n | solo si el paso lo cambia | `5` |
| `lambda.reserved.requested` | n | solo si el paso lo cambia | `20` |
| `error.class`, `error.message`, `error.type`, `error.stack` | s | solo si el span falló (sección 2.5) | `throttle` |

### 2.3 Otros spans

| Span | Atributos (tipo; cuándo) |
|---|---|
| `recovery.step.intent`, `recovery.step.confirm`, `recovery.close` | `db.condition_failed` (b), `db.own_write` (b), `db.transaction.items` (n; solo si > 0). Los dos bools se escriben siempre. |
| `recovery.lease.acquire` / `.renew` | `lease.outcome` (s: `acquired`, `busy`, `stale_takeover_required` en acquire; `renewed`, `lost` en renew), `lease.remaining_ms` (n; en renew), `lease.holder.run_id` (s; si está ocupada), `deploy.lease.epoch` (n) |
| `recovery.plan` | `plan.functions.new`, `.changed_code`, `.changed_config`, `.runtime_only`, `.unchanged`, `.delete` (n; siempre, ceros incluidos), `plan.drift.detected` (b), `plan.drift.functions` (s[]; ordenada, máx. 20, después `…+N`), `plan.iam.removals` (n) |
| `recovery.validate` | `validation.traffic_class` (s: `low`, `with_traffic`, `unmeasured`), `validation.traffic_class_reason` (s; solo con `unmeasured`: `metrics_read_failed`, `new_alias`), `validation.invocations` (n), `validation.window_s` (n), `validation.traffic_rate_rps` y `validation.traffic_required_rps` (f; solo en el Baseline: la mediana de los minutos completos del lookback y la tasa que pide `with_traffic`), `validation.error_rate` y `validation.threshold` (f; **solo** `with_traffic`), `validation.healthcheck.status` (n) y `validation.healthcheck.latency_ms` (n; solo si corrió healthcheck), `validation.cloudwatch_error` (b), `validation.decision` (s: `promote`, `rollback`, `insufficient_data`: sin datapoint de la versión nueva en una etapa relajada, decidió el healthcheck) |
| `recovery.package.fetch` | `package.hash` (s), `package.bytes` (n), `package.files` (n) |
| `recovery.prune` | `prune.deleted`, `prune.kept.baseline`, `prune.kept.open_op` (n) |
| `recovery.observe` | `observe.functions.count` (n) |
| `recovery.observe.function` | `function.name` (s) y los `lambda.*` leídos de AWS |
| `recovery.baseline.put` / `.get` | `baseline.sha256` (s), `baseline.bytes` (n) |

Atributos propios de eventos: `attempt` (n), `backoff_ms` (n).

### 2.4 Eventos

Un evento es una ocurrencia puntual dentro de un span. Los agregados se consultan por atributo; los eventos dan el detalle
de cada ocurrencia. **Solo se ven en APM** (sección 0).

| Evento | Span donde está | Atributos | Qué significa |
|---|---|---|---|
| `retry` | `recovery.step` | `attempt`, `backoff_ms`, `error.class` | Un reintento (uno por reintento). |
| `throttled` | `recovery.step` | `attempt`, `error.class` | AWS limitó la llamada. |
| `lease.renew_failed` | `recovery.lease.renew` | `error.class` | Una renovación falló; todavía puede haber margen. |
| `lease.lost` | `recovery.lease.renew` | `deploy.lease.epoch` | Se perdió la reserva: el run se detiene. |
| `takeover` | `recovery.takeover` | `lease.holder.run_id`, `deploy.lease.epoch` | Este run tomó el control de otro. |
| `drift.detected` | `recovery.plan` | `plan.drift.functions` | Lambda difiere de lo que registró el último deploy. |
| `release_metadata` | `recovery.plan` | `function.name`, `function.release_metadata`, `function.release_metadata_reason` | Una por función del plan: `kept` (se mantiene el `APP_VERSION`, `DD_VERSION` y `DD_GIT_COMMIT_SHA` desplegado) o `reset` (rige el del paquete) y por qué. Los mismos atributos van en el span `deploy.function` cuando la función tiene pasos. |
| `final_check` | rollout (gradual estricto) | `function.name`, `validation.decision` (`data_present`, `waited_<n>s`, `no_data`), `validation.grace_waited_ms` | Una por función juzgada por métricas, siempre en un plan estricto: qué encontró la verificación después del 100%. `data_present`: ya había datos en una etapa anterior y la gracia no esperó. `waited_<n>s`: el primer datapoint llegó n segundos después. `no_data`: se agotó `StrictDataGrace` (rollback `rolled_back.no_data`). |
| `blocked` | `deploy` | `deploy.block.reason`, `deploy.block.step` | La operación se bloqueó acá. |
| `own_write_recognized` | el span de la escritura | `db.own_write` | Regla 4: la condición falló pero la escritura era propia; sigue. No es un error. |
| `verify.already_applied` | `recovery.step.verify` | `step.already_applied` | AWS ya tenía el cambio: no se repitió. |
| `package.verified` | `recovery.package.fetch` | `package.hash` | El hash del paquete coincide. |

### 2.5 `error.class` (enum cerrado) y qué hacer

Un span que falla lleva status Error, `error.message`, `error.type` (tipo Go), `error.stack` y `error.class`. Nunca hay
evento `exception` (no se usa `RecordError`).

| Clase | Qué significa | Qué hacer |
|---|---|---|
| `throttle` | AWS limitó (Lambda, DynamoDB, S3). | Normal con `--parallel`. Si el deploy cerró, nada. Si bloqueó, re-run. Escenario 8. |
| `timeout` | Vencimiento (`DeadlineExceeded`, 408, timeout de red). | Si el paso quedó `UNKNOWN`, el re-run pregunta a AWS. Mirar si AWS está degradado. |
| `server_5xx` | Error del servicio AWS (5xx). | Reintentos ya hechos. Re-run; si persiste, estado de AWS. |
| `conditional_failed` | Falló una condición de DynamoDB: otro escritor (reserva, generación) o escritura propia. | Mirar `lease.outcome` y `db.own_write`. Si fue carrera real, el otro deploy tiene la reserva (escenarios 2, 4). |
| `lost_response` | La respuesta se perdió: puede o no haberse aplicado. | Re-run: el verify decide. **Hoy casi no aparece** (sección 7). |
| `validation` | AWS rechazó el pedido (400, parámetro inválido). | Es un problema del paquete o de la config, no de infraestructura: reintentar no sirve. Leer `error.message` (solo en APM; en CI Visibility mirá `error.type` y `error.stack`). |
| `permission` | Acceso denegado o credenciales vencidas (401/403). | Revisar el rol del deploy; no reintentar. Si son credenciales vencidas, re-run. |
| `not_found` | No existe (función, objeto S3, versión). | Paquete borrado (escenario 9) o función eliminada a mano (no hay escenario propio: abrir el paso y `recovery.observe.function`; el escenario 6 trata solo drift de configuración). |
| `conflict` | Conflicto de concurrencia (409/412, transacción en curso). | Otro proceso tocó el recurso a la vez; mirar `lambda.revision_id.before/after` y los `recovery.lease.*` del otro run; si es un cambio externo de configuración, escenario 6. |
| `canceled` | El contexto se canceló (SIGTERM, timeout del job, cancelación). | Esperado en cancelaciones. Si no cancelaste, el runner murió: re-run (escenario 11). |
| `unknown` | No encaja en ninguna. | Leer `error.message` y `error.type`; si se repite, pedir una clase nueva vía O0 (sección 6). |

## 3. Correlación

| Qué | Dónde | Estado |
|---|---|---|
| Trace id de la operación | Salida de `status` | **[cuando lo cablee R6]**. `status` imprime el trace id de la operación (el de `Op.TraceParent`). |
| Trace id en el archivo de resultado | Campo `traceId` del archivo que lee C3 | **[cuando lo cablee G1]**. |
| Trace id en el aviso de Slack | Lo agrega C3 desde el archivo de resultado | **[cuando lo cablee C3]**. |
| Span link entre re-runs | `deploy` de un `resume`, `takeover`, `rollback` o re-run apunta al **primer** run de la operación | Ya definido: `Op.TraceParent` guarda el traceparent del primer run y `StartRun` crea el link y marca `deploy.resumed=true`. |
| Logs | `trace_id`, `span_id`, `dd.trace_id`, `dd.span_id` en cada log estructurado | El helper `telemetry.LogFields(ctx)` existe. **[cuando lo cablee G1]** que cada log lo agregue. |

Hasta que G1/C3/R6 lo cableen, no hay trace id en `status`, resultado ni Slack: buscá por `deploy.op.id` o
`deploy.service` + `deploy.stage` + ventana de tiempo.

Notas:

- El link apunta siempre al **primer** run, no al anterior. En APM, abrí Span Links desde el `deploy` del re-run.
  Para ver todos los runs de una operación: `deploy.op.id:op-42` (sirve en las dos vistas, y es lo único que sirve en CI
  Visibility).
- `dd.trace_id` es el decimal de los 64 bits bajos del trace id y `dd.span_id` el decimal del span id. `LogFields` no
  emite `dd.p.tid` (los 64 bits altos): si Datadog no une un log con su traza, es lo primero a revisar **[T3]**.
- En CI Visibility el replay reconstruye los ids de los spans (`--id-mode short`): el trace id que imprima `status` es el
  de OpenTelemetry y puede no coincidir con el trace de CI Visibility **[T3]**. Buscá por `deploy.op.id`.

## 4. Queries listas para copiar

Convenciones: en **APM** la búsqueda va en Trace Explorer > Spans y el nombre de span se busca con
`resource_name:recovery.step` **[T3: confirmar si en nuestro servicio el nombre del span queda en `resource_name` o en
`operation_name`]**. En **CI Visibility** la búsqueda va en el explorador de ejecuciones (spans custom del job) y el nombre
se busca como `recovery.step`; los spans que fallaron aparecen con `✗` agregado al nombre **[T3: nivel/facet exacto que usan
los spans custom en nuestra org]**. Tags (string/bool) se buscan `clave:valor`; measures (numéricos) con `@clave`.
Si Datadog no deja agrupar por un atributo, hay que crearlo como facet/measure desde el panel del span **[T3]**.
Los "Group by" y "Measure" se configuran en el widget Timeseries/Top list/Table del explorador (Visualize as).

### Q1. p95 de duración por `step.kind`

- Búsqueda: `recovery.step` (CI Visibility) | `resource_name:recovery.step` (APM)
- Medida: duración del span (`@duration` en APM; la duración del span custom en CI Visibility), agregación **p95**
- Group by: `step.kind` (CI Visibility) | `@step.kind` (APM)
- Se usa: ordenar de mayor a menor; el `step.kind` más lento es donde optimizar. Filtrar por servicio con
  `deploy.service:<servicio>`. Comparar solo deploys de tamaño parecido (`@deploy.steps.count`).

### Q2. Pasos con más `step.wait_ms`

- Búsqueda: `recovery.step @step.wait_ms:>0` (CI) | `resource_name:recovery.step @step.wait_ms:>0` (APM)
- Medida: `@step.wait_ms` (suma o p95) | Group by: `step.function` y `step.kind` | Visualize como Top list
- Se usa: cuánto del tiempo fue esperar a que Lambda termine de actualizar. Si `step.wait_ms` es casi la duración del
  paso, el cuello es AWS, no draft-deploy. Ver también `@step.wait.polls`.

### Q3. Top `error.class` por servicio

- Búsqueda: `recovery.step error.class:*` (CI) | `resource_name:recovery.step @error.class:*` (APM)
- Group by (dos niveles): `deploy.service` y `error.class` | Visualize como Top list o Table, medida: count
- Se usa: qué tipo de error domina en cada servicio. `throttle` alto = bajar `--parallel`; `permission` = rol; `unknown`
  alto = clasificación incompleta.
- Para ver errores de otros spans (lease, package, validate...) sacá `recovery.step` / `resource_name:recovery.step` de la búsqueda, pero entonces **no agrupes por `deploy.service`**: ese atributo solo está en `deploy` y `recovery.step`. Agrupá por `deploy.op.id` o por nombre de span, y buscá el servicio en el `deploy` de esa operación.

### Q4. Deploys retomados (`deploy.resumed:true`)

- Búsqueda: `deploy deploy.resumed:true` (CI) | `resource_name:deploy @deploy.resumed:true` (APM)
- Se usa: lista de runs que continúan una operación cortada. Agrupar por `deploy.service` para ver qué servicio se
  corta más. Para la operación completa: `deploy.op.id:<id>` sin filtro de `resumed`. Variante: `@deploy.run.attempt:>1`.

### Q5. Validaciones que terminaron en rollback

- Búsqueda: `recovery.validate validation.decision:rollback` (CI) | `resource_name:recovery.validate @validation.decision:rollback` (APM)
- Group by: `deploy.service` (si el atributo no está en `recovery.validate`, usar `deploy.op.id` y abrir el `deploy`)
- Se usa: cada fila es una validación que decidió revertir. Ojo: **los rollbacks por un paso `FAILED` no pasan por `recovery.validate`**; para todos los rollbacks usá `deploy deploy.outcome:rolled_back` (o `deploy.op.direction:ROLLBACK`). **[T3: confirmar si el rollback automático es el mismo `deploy` o uno nuevo con `deploy.command:rollback`.]** Ver `validation.error_rate` contra `validation.threshold`,
  `validation.healthcheck.status` y `validation.cloudwatch_error:true` (si es `true`, la decisión se tomó sin poder leer
  CloudWatch). Los runs correspondientes: `deploy deploy.outcome:rolled_back`.

### Q6. Reintentos y throttling por servicio

- Búsqueda: `recovery.step @step.retry.count:>0` (CI) | `resource_name:recovery.step @step.retry.count:>0` (APM)
- Medidas: suma de `@step.retry.count`, suma de `@step.throttled.count`, suma de `@step.retry.backoff_ms`
- Group by: `deploy.service` (y luego `step.kind`) | Visualize como Timeseries o Table
- Se usa: tendencia de reintentos. Subida repentina = AWS limitando o degradado. `@step.retry.backoff_ms` es el tiempo
  total perdido esperando.

### Q7. Bloqueos por motivo

- Búsqueda: `deploy deploy.outcome:blocked` (CI) | `resource_name:deploy @deploy.outcome:blocked` (APM)
- Group by: `deploy.block.reason` | Visualize como Top list
- Se usa: por qué se bloquean los deploys. Un motivo concreto: `deploy.block.reason:DRIFT`. El paso que bloqueó está en
  `deploy.block.step`.

### Q8. Pérdidas de reserva

- CI Visibility: `recovery.lease.renew lease.outcome:lost`, o `deploy deploy.block.reason:LEASE_LOST`
- APM: `resource_name:recovery.lease.renew @lease.outcome:lost`. Para ver el evento: abrir el span y buscar `lease.lost`
  en eventos (los eventos no se filtran en la búsqueda **[T3: ¿hay filtro por nombre de evento?]**).
- `deploy.service` no está en `recovery.lease.renew`: para agrupar por servicio consultá `deploy deploy.block.reason:LEASE_LOST` (`@deploy.block.reason` en APM) y agrupá ahí; en el span de lease, agrupá por `deploy.op.id`.
- Se usa: contar pérdidas de reserva. Cada una es un runner que se quedó sin renovar: mirar
  `lease.renew_failed` anteriores y su `error.class` (escenario 4).

### Q9. Takeovers

- Búsqueda: `recovery.takeover` (CI) | `resource_name:recovery.takeover` (APM)
- Alternativa, y la forma de agrupar por servicio: `deploy deploy.command:takeover` (`@deploy.command:takeover` en APM), o los runs con `@deploy.run.attempt:>1`. `deploy.service` no está en `recovery.takeover`: ahí agrupá por `deploy.op.id`.
- Se usa: ver takeovers hechos; cada uno es un servicio que quedó ocupado. `deploy.lease.epoch` sube con cada uno.
- **Ojo**: esta query sirve para auditar, no para decidir un takeover. Ver el escenario 12 antes de hacer uno.

### Q10. Deploys cancelados

- Búsqueda: `recovery.cancel` (CI) | `resource_name:recovery.cancel` (APM) (el comando `cancel`)
- Cortes por SIGTERM o timeout del job: `recovery.step error.class:canceled` (CI) | `resource_name:recovery.step @error.class:canceled` (APM)
- Se usa: separar lo que alguien canceló a propósito (`recovery.cancel`) de lo que se cortó solo (`error.class:canceled`
  en un paso, sin span `recovery.cancel`).

### Q11. Tiempo hasta cerrar

- Búsqueda: `recovery.close` (CI) | `resource_name:recovery.close` (APM)
- Medida: duración p50/p95, Group by `deploy.service` (si no está en `recovery.close`, usar `deploy` filtrado por
  `deploy.outcome:succeeded` y medir su duración)
- Se usa: cuánto tarda la transacción de cierre (debería ser decenas de ms). Un valor alto es DynamoDB lento o
  throttling: ver `db.transaction.items` y `error.class`. El tiempo total del deploy es la duración de
  `deploy deploy.outcome:succeeded`.

Todas estas queries son **[T3]** en su sintaxis exacta. Los nombres de span, atributo y valor están verificados contra
`internal/recovery/telemetry` (ver "Validación" en el PR).

## 5. Síntoma, dónde mirar

Para cada escenario: filtro, y qué leer en la traza.

**1. Deploy lento.**
Filtro: Q1 para el `step.kind` más lento, Q2 para ver si es espera. Abrir el `deploy` lento.
Lectura: ordená los hijos por duración. Si domina `recovery.step.wait` (`step.wait_ms` alto): Lambda tarda en actualizar,
no es nuestro. Si dominan reintentos (`step.retry.backoff_ms`, `step.throttled.count`): throttling (escenario 8). Si el
tiempo está en `recovery.step.intent`/`confirm` o `recovery.close`: DynamoDB lento (mirar `error.class:throttle`). Si
es `recovery.validate`: depende de `validation.window_s`, es una espera configurada.

**2. Deploy bloqueado.**
Filtro: `deploy deploy.outcome:blocked` y `deploy.service:<servicio>` (Q7).
Lectura: `deploy.block.reason` dice por qué y `deploy.block.step` en qué paso. Con APM, el evento `blocked` está en el run.
Siguiente: `DRIFT` -> escenario 6; `AWS_RESULT_UNKNOWN` -> escenario 3; `LEASE_LOST` -> escenario 4;
`ARTIFACT_UNAVAILABLE` -> escenario 9; `CHECK_FAILED`/`INCOMPATIBLE_EXECUTOR`/`CODE_STORAGE_QUOTA`/`UNSUPPORTED_CHANGE`/`AWS_ERROR`
-> abrir el paso bloqueado y leer `error.class` y `error.message` (este último solo en APM; en CI Visibility, `error.type`).

**3. Paso en UNKNOWN.**
Filtro: `recovery.step step.status:UNKNOWN` (CI) | `resource_name:recovery.step @step.status:UNKNOWN` (APM).
Lectura: el paso no tiene `recovery.step.confirm`; `error.class` suele ser `timeout` o `lost_response`. Mirá el run
siguiente de la misma `deploy.op.id` (Q4): si hay un `recovery.step.verify` con `verify.already_applied` o
`step.already_applied:true`, ya se resolvió solo. Si no hay re-run, hay que lanzarlo. Si el re-run también termina en
`AWS_RESULT_UNKNOWN`, es de una persona (el runbook de emergencia).
Limitación: `step.status:UNKNOWN` solo ve pasos cuyo span se cerró y se exportó. Si el runner murió o lo mató el OOM, el span nunca sale: no habrá traza del run cortado. En ese caso mirá `status` y el run 2 (`step.already_applied:true` o el `recovery.step.verify`).

**4. Reserva perdida.**
Filtro: Q8.
Lectura: en `recovery.lease.renew`, `lease.outcome=lost` (y evento `lease.lost` con `deploy.lease.epoch`, en APM). Los
`lease.renew_failed` previos tienen `error.class`: `timeout`/`server_5xx` es DynamoDB o red; `conditional_failed` es que
otro tomó la reserva (mirar si hay un `recovery.takeover` con `lease.holder.run_id`). El run termina con
`deploy.block.reason=LEASE_LOST`.

**5. Takeover.**
Filtro: Q9 y `deploy.command:takeover`.
Lectura: `recovery.takeover` con evento `takeover` (`lease.holder.run_id` = el run anterior, `deploy.lease.epoch` nuevo).
El run viejo, si sigue vivo, pierde la reserva (escenario 4). El `deploy` del takeover tiene `deploy.resumed=true`
y link al primer run.

**6. Drift.**
Filtro: `recovery.plan plan.drift.detected:true` (CI) | `resource_name:recovery.plan @plan.drift.detected:true` (APM).
Lectura: `plan.drift.functions` lista las funciones (ordenadas, máx. 20, después `…+N`); evento `drift.detected` en APM.
Alguien cambió Lambda fuera del deploy. Comparar `lambda.revision_id.before`/`after` en los pasos y el
`recovery.observe.function` de esa función. El run queda `blocked` con `DRIFT`. Un paso fallado con `lambda.revision_id.before` distinto del esperado indica el mismo cambio externo detectado al escribir **[T3: confirmar qué `error.class` lleva]**. En CI Visibility `plan.drift.functions` es un único tag con los nombres unidos por coma.
Qué hacer: decidir si el cambio externo se acepta; si sí, `deploy --adopt-drift --reason "<motivo>"` o `adopt` (ver SPEC); si no, revertirlo en AWS y re-run.

**7. Validación fallida con rollback.**
Filtro: Q5.
Lectura: en `recovery.validate`: `validation.decision=rollback`. Mirar `validation.traffic_class`: con `with_traffic`
se compara `validation.error_rate` contra `validation.threshold`; con `low` se decide por el healthcheck
(`validation.healthcheck.status`, `.latency_ms`). Si `validation.cloudwatch_error=true`, no se pudo leer CloudWatch y la
decisión es la de respaldo. Después de la validación, los pasos con `deploy.op.direction=ROLLBACK` son el rollback; el
run termina `deploy.outcome=rolled_back`. **[T3: confirmar si el rollback automático es el mismo `deploy` o uno nuevo con `deploy.command=rollback`.]**

**8. Throttling.**
Filtro: Q6, y `recovery.step @step.throttled.count:>0`.
Lectura: en el paso, `step.throttled.count`, `step.retry.count` y `step.retry.backoff_ms` dicen cuánto costó; en APM cada
reintento es un evento `retry` (`attempt`, `backoff_ms`) y `throttled`. Si el paso cerró `CONFIRMED`, solo es lentitud.
Si falló con `error.class=throttle`, se agotaron los reintentos: bajar `--parallel` y re-run.

**9. Paquete no disponible.**
Filtro: `recovery.package.fetch error.class:*` (CI) | `resource_name:recovery.package.fetch @error.class:*` (APM), y
`deploy.block.reason:ARTIFACT_UNAVAILABLE`.
Lectura: `package.hash` esperado y el span falló; leé `error.class` (`not_found` si el objeto no está) y `error.message` (solo en APM; en CI Visibility, `error.type`). Si el hash no coincide, no hay evento `package.verified` en APM. Sin paquete no se puede continuar; sí revertir (el rollback no lo necesita).

**10. Resume que repite un paso ya aplicado.**
Filtro: `recovery.step step.already_applied:true` (CI) | `resource_name:recovery.step @step.already_applied:true` (APM).
Lectura: es lo esperado tras un corte: `recovery.step.verify` con `verify.already_applied` y **sin** llamada de `otelaws`
bajo el paso. Lo preocupante es lo contrario: un paso `deploy.resumed=true` y `step.already_applied=false` con una
llamada de `otelaws` repetida sobre un paso que ya estaba `CONFIRMED` en el run anterior (mismo `deploy.op.id` y
`step.seq`). Eso sería un bug del motor: reportarlo con los dos trace ids.

**11. Deploy cancelado o cortado.**
Filtro: Q10.
Lectura: `recovery.cancel` es una cancelación deliberada. `error.class=canceled` en un paso sin `recovery.cancel` es un
corte (SIGTERM, timeout del job): el paso queda `INTENT`/`UNKNOWN` y se retoma con un re-run (escenario 3).

**12. Servicio ocupado ("ocupado por el deploy X").**
Filtro: `recovery.lease.acquire lease.outcome:busy` | `deploy deploy.outcome:busy`.
Lectura: `lease.holder.run_id` es quién la tiene. Si el run dueño sigue renovando (`recovery.lease.renew` cada minuto),
esperar. Si dejó de renovar: `lease.outcome=stale_takeover_required` en un intento posterior. **Que la reserva venza no prueba que el proceso murió.** Antes de un takeover verificá que el job de GitHub terminó (el "Re-run failed jobs" lo hace solo; a mano, lo confirma un operador). Si la API de GitHub no responde, **NO hagas takeover**: re-run cuando vuelva. Sobre un runner congelado que despierta tarde queda el hueco de X7 (ver SPEC, "Pruebas de caos"). Qué se ve después: escenario 5.

**13. Choque con otro deploy (generación).**
Filtro: `recovery.lease.acquire error.class:*` y `deploy.generation.base`.
Lectura (**[T3: confirmar la clase y el span exactos]**): `deploy.generation.base` del run contra `deploy.generation.closed` del que cerró en el medio. Se rechazó sin
tocar AWS; si se quiere ese paquete, `reauthorize` (`deploy.command:reauthorize`).

## 6. Lo que NUNCA hay en las trazas

Nunca: valores de variables de entorno, valores de SSM, secretos, payloads, cuerpos de respuestas de Lambda, ni texto de
errores de AWS en atributos. El único lugar del texto de un error es `error.message`, que escribe `SetError`.

Cómo se garantiza:

- No existe una API genérica para poner atributos (`SetAttributes(map[string]any)`): solo constructores tipados de
  `internal/recovery/telemetry` (`Attr` e `*Info`). Los nombres de span y evento son tipos cerrados (`SpanName`,
  `EventName`): no se puede llamar a un helper con un string libre.
- `telemetrytest.AssertNoValue(t, rec, "sentinela", ...)` falla el test si un valor prohibido aparece en cualquier
  nombre, clave, valor, evento, estado o link de las trazas grabadas. G2/O2 lo usan con secretos centinela puestos en
  env y SSM. Busca por substring: los centinelas deben ser largos.
- Los lugares con texto libre están acotados: strings a 256 bytes; `error.message` a 1 KiB; `error.stack` a 4 KiB.

Si encontrás un valor sensible en una traza real, es un bug de prioridad alta: no lo copies a un ticket; avisá a quien
mantiene `internal/recovery/telemetry` y ajustá el test con `AssertNoValue`.

### Cómo pedir un atributo, evento o span nuevo

El catálogo es cerrado: los nombres son una API pública de la que dependen dashboards y queries. Agregar o cambiar uno es
un cambio de O0, no una decisión local: rama `rd/o0-*`, se agrega en `names.go`/`attrs.go`, se documenta en la sección
"Telemetry" de [CONTRACTS.md](CONTRACTS.md) y en esta guía. Un test de contrato impide nombres con datos variables.
Pedido: abrir un ticket con el nombre propuesto, el tipo, en qué span va, cuándo está y qué pregunta de diagnóstico
responde. Lo mismo para una `error.class` nueva (enum cerrado, se agrega en `errors.go`).

## 7. Límites conocidos

- **Los ceros se omiten** en los atributos comunes del run: `deploy.generation.base`, `deploy.generation.closed`,
  `deploy.lease.epoch`, `deploy.run.attempt`, `deploy.functions.count`, `deploy.steps.count`. Un atributo que falta
  significa "todavía no se conoce", no cero. Siempre están, aunque valgan 0: `deploy.resumed`, `step.status`,
  `step.attempts`, `step.retry.count`, `step.retry.backoff_ms`, `step.throttled.count`, `step.already_applied`, los
  contadores de `plan.*`, y `db.condition_failed`/`db.own_write`. `step.wait_ms` y `step.wait.polls` solo si el paso esperó.
- **Strings a 256 bytes** (cortados sin partir caracteres, terminan en `…[truncated]`). `plan.drift.functions` muestra
  máximo 20 nombres y después `…+N`.
- **Mensajes de error truncados**: `error.message` a 1 KiB y `error.stack` a 4 KiB. El stack es del goroutine que
  detectó el error. El primer error de un span gana: uno posterior no reemplaza mensaje, tipo ni stack.
- **`context.Canceled` marca error** (status Error, `error.class=canceled`, con mensaje y stack), para que un corte por
  SIGTERM o timeout del job aparezca en la pestaña Errors. Ruido esperado en cancelaciones. El resultado del deploy no
  sale del span sino de `deploy.outcome`.
- **`end(nil)` deja el span sin error**: un paso que falló pero cerró con `end(nil)` se vería sano. Por eso el patrón
  recomendado es `EndWith`. Además `end(err)` no escribe `step.status=FAILED`; lo anota el motor aparte.
- **`step.status`** vale `CONFIRMED`, `FAILED` o `UNKNOWN` al cerrar; el valor `INTENT` del modelo puede verse en un paso
  que nunca cerró.
- **`lost_response` casi no aparece**: queda `unknown` salvo que alguien registre el error centinela con
  `RegisterLostResponse` (trabajo pendiente de S1). Un `timeout` en un paso puede ser en realidad un `lost_response`.
- **`own_write_recognized`, `db.own_write` y `db.transaction.items`** dependen de que S1 exponga la información de la
  escritura (pedido de contrato en CONTRACTS.md); hasta entonces pueden faltar.
- **Telemetría opt-in**: sin `DRAFT_DEPLOY_OTEL_ENABLED` (draft-deploy #23) no hay spans de ningún tipo.
  Una traza ausente no implica que el deploy no corrió. La telemetría nunca cambia el resultado de un deploy.
- **Sampling del backend**: si Datadog muestrea las trazas, un run puede no estar. **[T3: confirmar la política de
  sampling y retención de APM para el servicio]**. En CI Visibility no hay sampling pero sí el tope de 200 spans por run
  (sección 0).
- **Eventos y span links no llegan a CI Visibility** (sección 0). Los datos de los eventos están resumidos en atributos
  contadores justamente por eso.
- **Un trace id sin provider es vacío**: `TraceID(ctx)` devuelve `""` si no hay span (sin provider o muestreado).
