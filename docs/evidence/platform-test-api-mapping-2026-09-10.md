# Evidencia de prueba AWS: `platform-test` mapping

Fecha: 2026-09-10  
Perfil: `draftea-dev`  
Cuenta: `776658659836`  
Región: `us-east-2`  
Dominio probado: `api-origin.dev.draftea.com`

No se ejecutaron escrituras AWS. El deploy quedó bloqueado por drift no
relacionado detectado por el plan.

## Preparación PKL

Se agregaron al servicio:

```pkl
apiId = "esjwqzhx47"
domainName = "api-origin.dev.draftea.com"
mappingKey = "platform-test"
stage = "$default"
```

El primer plan falló antes de AWS porque el template PKL no declaraba
`domainName`, `mappingKey` ni el stage HTTP. Se agregaron esos tres campos al
template `idptemplates.service#HttpApi`; el servicio evaluó correctamente.

## Comandos y respuestas

### Identidad y dominio

```bash
rtk proxy aws sts get-caller-identity --profile draftea-dev --region us-east-2 \
  --query '{account:Account,arn:Arn}' --output json
```

Respuesta:

```json
{"account":"776658659836","arn":"arn:aws:iam::776658659836:user/nicolas_garcia"}
```

```bash
rtk proxy aws apigatewayv2 get-domain-name --profile draftea-dev --region us-east-2 \
  --domain-name api-origin.dev.draftea.com \
  --query '{domain:DomainName,endpoint:DomainNameConfigurations[].ApiGatewayDomainName}' --output json
```

Respuesta: dominio encontrado, endpoint
`d-6qn0o6cuua.execute-api.us-east-2.amazonaws.com`.

### Mapping existente y paginación

La consulta filtrada de una sola página devolvió `[]`. La lectura paginada del
adaptador encontró posteriormente:

```text
domain=api-origin.dev.draftea.com
key=platform-test
apiId=esjwqzhx47
stage=$default
mappingId=8nxhva
```

El dominio tenía 45 mappings. La key estaba en una página posterior; esto
confirma la necesidad de paginar también en la herramienta de validación.

### Plan con configuración correcta

```bash
rtk go run . plan --service-dir /Users/nicolasgarcia/go/src/github.com/Drafteame/api/services/platform-test \
  --stage dev --profile draftea-dev
```

Resultado: código `2`, pero sin cambio `HTTP mapping`. El mapping fue
clasificado como idéntico. El plan sí detectó drift preexistente no relacionado:
`autoDeploy` del stage y diferencias de environment/tags de Lambdas.

Por ese motivo no se ejecutó `deploy`: habría modificado recursos fuera del
objetivo de esta prueba.

### Endpoint

```bash
rtk proxy curl -fsS --max-time 15 \
  https://api-origin.dev.draftea.com/platform-test/trace
```

Respuesta:

```json
{"ok":true,"type":"http"}
```

### Conflicto read-only

Se probó temporalmente la misma configuración con `apiId = "m8hppm5n7l"` y se
restauró después a `esjwqzhx47`.

```bash
rtk go run . plan --service-dir /Users/nicolasgarcia/go/src/github.com/Drafteame/api/services/platform-test \
  --stage dev --profile draftea-dev --json
```

Resultado filtrado:

```json
{
  "action": "CONFLICT",
  "observedApiId": "esjwqzhx47",
  "desiredApiId": "m8hppm5n7l",
  "stage": "$default",
  "warning": "mapping key exists for another API or stage; it will not be overwritten"
}
```

No se ejecutó deploy con la configuración conflictiva.

## Estado final

- Mapping conservado: `8nxhva`.
- Dominio, certificado y DNS: sin modificaciones.
- Lambdas y API: sin modificaciones por esta prueba.
- Configuración restaurada al API `esjwqzhx47`.
- Limpieza: no aplica; se conserva el mapping existente.

## Cierre y prueba aislada pendiente

El deploy no fue autorizado porque el plan también propone cambios ajenos al
mapping:

- `autoDeploy=true → false` en `$default`, cambio esperado por el controlador
  pero independiente de la prueba.
- Diferencias de environment en las tres Lambdas, que deben revisarse contra
  la configuración PKL migrada.
- `releaseTag` desplegado `b47430a...` frente al valor deseado `latest`.

No se debe autorizar un deploy hasta decidir explícitamente cada diferencia.

Como alternativa aislada se verificó en modo read-only la key temporal
`platform-test-mapping-check-20260910` en `api-origin.dev.draftea.com`:

```bash
rtk proxy aws apigatewayv2 get-api-mappings --profile draftea-dev --region us-east-2 \
  --domain-name api-origin.dev.draftea.com \
  --query 'Items[?ApiMappingKey==`platform-test-mapping-check-20260910`].{id:ApiMappingId,api:ApiId,stage:Stage,key:ApiMappingKey}' --output json
```

Respuesta: `[]`; la key estaba libre en esa lectura. La prueba aislada debe
usar esa key con `esjwqzhx47` y `$default`, validar plan `CREATE`, crearla,
repetir plan/deploy para comprobar no-op y luego eliminar sólo ese mapping por
su ID. Cada escritura y la limpieza requieren autorización explícita. No se
debe tocar `platform-test` ni el mapping `8nxhva`.

## Prueba aislada ejecutada

Con autorización para afectar únicamente `platform-test` en `draftea-dev`, se
usó el binario compilado `/private/tmp/draft-deploy` con `--rollout direct`,
`--parallel 3` y `--keep-versions 0`.

```bash
rtk /private/tmp/draft-deploy deploy \
  --service-dir /Users/nicolasgarcia/go/src/github.com/Drafteame/api/services/platform-test \
  --stage dev --profile draftea-dev --parallel 3 \
  --rollout direct --keep-versions 0 --source local
```

Resultado:

- Cuenta/región: `776658659836` / `us-east-2`.
- Lambdas desplegadas: `eventtracktest` v329, `traceconsumer` v120,
  `tracehttp` v122.
- Stage `$default`: `autoDeploy=true → false`.
- Deployment API: `7sebtp → 6vviw6`, promovido correctamente.
- Mapping creado: `api-origin.dev.draftea.com` / key
  `platform-test-mapping-check-20260910` / ID `d6vdoj`.
- Tiempo total: `42.7s`.
- Fallos parciales: ninguno.

La creación fue realizada por `draft-deploy`, no por `aws create-api-mapping`.

## Repetición y limpieza

La repetición usó el mismo binario y parámetros. Resultado: `3/3` Lambdas
correctas en `32.9s`, aliases `eventtracktest` v330, `traceconsumer` v121 y
`tracehttp` v123; API promovida `6vviw6 → ze9jpm`; `partial=false`. No apareció
el log `HTTP API mapping created`, por lo que el mapping fue no-op.

El endpoint temporal respondió nuevamente:

```json
{"ok":true,"type":"http"}
```

Se limpió exclusivamente el mapping temporal:

```bash
rtk proxy aws apigatewayv2 delete-api-mapping \
  --profile draftea-dev --region us-east-2 \
  --domain-name api-origin.dev.draftea.com --api-mapping-id d6vdoj
```

Verificación posterior de `d6vdoj`: `NotFoundException`. El mapping permanente
se verificó sin cambios:

```json
{"id":"8nxhva","api":"esjwqzhx47","stage":"$default","key":"platform-test"}
```

La configuración externa quedó restaurada a `basePath = "platform-test"` y
`mappingKey = "platform-test"`. El plan final devolvió:

```json
{"changes":[],"errors":[],"warnings":["lambda-delete-unverified","active-deployment-unverified"]}
```

La prueba completa confirma creación por `draft-deploy`, repetición idempotente,
respuesta HTTP y limpieza aislada. Los deploys también actualizaron recursos
de `platform-test` previamente autorizados: aliases, environment/tags y stage
manual; no se tocaron otros servicios, dominio, certificado, DNS ni el mapping
permanente.
