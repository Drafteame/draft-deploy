# Contrato de API mappings

`draft-deploy` puede asociar una API existente a un dominio custom existente.
El dominio, su certificado y DNS siguen siendo responsabilidad externa; este
contrato sólo declara y verifica el mapping.

## PKL

Se reutiliza `httpApi.basePath` como mapping key. `mappingKey` es el nombre
explícito equivalente y puede usarse en configuraciones nuevas; si ambos
aparecen deben coincidir.

```yaml
httpApi:
  apiId: esjwqzhx47
  domainName: api-origin.dev.draftea.com
  mappingKey: platform-test
  stage: '$default'
```

Los cuatro valores (`apiId`, `domainName`, mapping key y `stage`) son
obligatorios cuando se declara `domainName`. No se acepta resolver la API por
nombre.

## Reglas

- Mapping ausente: planifica `CREATE` si el dominio, API y stage existen.
- Mapping idéntico (key, API ID y stage): `NOOP`.
- Mapping existente distinto: `CONFLICT`; no se sobrescribe.
- Dominio o stage inexistente, o acceso denegado: error de lectura; no se crea.
- Actualización, adopción implícita y eliminación automática quedan fuera de
  este PR.

Errores esperados: `httpApi domain mapping requires ...` para configuración
incompleta; `CONFLICT` para una key ocupada por otro destino; y el error AWS
original clasificado por el lector para dominio inexistente o acceso denegado.
