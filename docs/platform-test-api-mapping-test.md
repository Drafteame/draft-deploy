# Prueba de API mapping de `platform-test`

Preparación para `platform-test` en `dev`. No ejecutar los comandos de deploy,
creación ni limpieza sin autorización explícita en la conversación.

## Configuración

Agregar al `httpApi` de la configuración PKL del servicio, sin declarar el
dominio, certificado ni DNS:

```pkl
httpApi {
  apiId = "esjwqzhx47"
  domainName = "api-origin.dev.draftea.com"
  mappingKey = "platform-test"
  stage = "$default"
}
```

El dominio origin es el candidato de prueba. La lectura autorizada del
2026-09-10 observó el dominio existente y no encontró la key `platform-test`;
confirmar nuevamente con el preflight antes de escribir. La key debe quedar
libre; cualquier resultado distinto detiene la prueba.

## Preflight read-only

```bash
rtk aws sts get-caller-identity --profile draftea-dev --region us-east-2 --query Account --output text
rtk aws apigatewayv2 get-domain-name --profile draftea-dev --region us-east-2 --domain-name api-origin.dev.draftea.com --query '{domain:DomainName,endpoint:DomainNameConfigurations[].ApiGatewayDomainName}' --output json
rtk aws apigatewayv2 get-api-mappings --profile draftea-dev --region us-east-2 --domain-name api-origin.dev.draftea.com --query 'Items[?ApiMappingKey==`platform-test`].{id:ApiMappingId,api:ApiId,stage:Stage,key:ApiMappingKey}' --output json
```

Esperado: cuenta `776658659836`, dominio encontrado y lista vacía para la
key. Permisos mínimos: `sts:GetCallerIdentity`,
`apigateway:GetDomainName` y `apigateway:GetApiMappings`.

## Secuencia autorizada

```bash
rtk draft-deploy plan --service-dir <API_REPO>/services/platform-test --stage dev --profile draftea-dev
rtk draft-deploy deploy --service-dir <API_REPO>/services/platform-test --stage dev --profile draftea-dev
rtk curl -fsS https://api-origin.dev.draftea.com/platform-test/trace
rtk draft-deploy plan --service-dir <API_REPO>/services/platform-test --stage dev --profile draftea-dev
rtk draft-deploy deploy --service-dir <API_REPO>/services/platform-test --stage dev --profile draftea-dev
```

Resultados esperados: el primer plan termina con código `2` y `CREATE`; el
deploy promueve la API y crea un mapping; la consulta HTTP responde; el plan
y deploy repetidos no escriben el mapping. El deploy necesita además los
permisos existentes para actualizar Lambdas/API Gateway y
`apigateway:CreateApiMapping` para el dominio existente.

Para probar conflicto, usar una copia de configuración con la misma key y
otro `apiId`: el plan debe mostrar `CONFLICT` y el deploy debe fallar antes de
modificar Lambdas. Nunca se actualiza ni elimina la key ocupada.

## Limpieza

La decisión de esta prueba es conservar el mapping para que el endpoint y la
repetición idempotente sigan verificables. Retirarlo es opcional y requiere
una autorización separada, el `ApiMappingId` observado y el permiso
`apigateway:DeleteApiMapping`; no se modifica el dominio, certificado ni DNS.
