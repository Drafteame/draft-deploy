# Salida de Serverless y CloudFormation

Fecha: 2026-09-10  
Alcance: investigación local; no se borraron stacks ni se ejecutaron mutaciones AWS.

## Conclusión

La salida no es un reemplazo uno-a-uno de `sls deploy`. Hay que separar tres
responsabilidades:

1. `infra-draftea` prepara infraestructura compartida y recursos con ciclo de
   vida independiente del código.
2. `draft-deploy` publica y reconcilia el workload Lambda y sus enlaces
   operativos (alias, concurrencia, eventos y API HTTP sobre APIs existentes).
3. PKL queda como fuente declarativa del servicio; CI deja de renderizar una
   plantilla Serverless y de consultar outputs de CloudFormation.

La condición de diseño es que un dev declare el servicio y sus recursos en PKL
y ejecute el mismo flujo de CI. No debe abrir otro PR en infraestructura ni
ejecutar Terraform para recursos que hoy crea Serverless.

Los faltantes para cumplir esa condición son concretos: creación de una HTTP
API nueva, creación del rol IAM propio y creación/adopción idempotente de las
colas propias. Son capacidades faltantes de `draft-deploy` (y de su contrato
PKL), no prerequisitos que deban trasladarse al deployer del servicio.

VPC, dominios, certificados, DNS y otros recursos compartidos siguen siendo
infraestructura externa administrada por Terraform. La migración de recursos
existentes fuera de CloudFormation puede requerir una intervención única de
plataforma, pero no debe convertirse en un paso habitual para altas o deploys.

## 1. Dependencias reales

### Inventario comprobado

En `api` se encontraron 42 `serverless.yml`, cuatro `service.pkl` y 42
`config/sls/resources.yml`. Los `resources.yml` contienen:

| Capacidad | Evidencia | Servicios afectados |
|---|---|---|
| Rol IAM de ejecución y policy inline | 42 `AWS::IAM::Role` | Todos los 42 servicios Serverless |
| Cola SQS creada por el servicio | 1 `AWS::SQS::Queue` | `platform-test` |
| Lambda, versiones, aliases y configuración | `functions` + plugin de deployments | Todos |
| HTTP API, rutas, integración, stage y permisos | 35 servicios tienen `httpApi` en `lambda-config.yml` | `admins`, `agents`, `app-sync`, `bff`, `booster-promotions`, `carts`, `coupons`, `documents`, `early-cashout`, `igaming`, `igaming-bff`, `igaming-live`, `locations`, `loyalty`, `loyalty-bff`, `mcp`, `paymentmethods`, `payments`, `platform-test`, `search`, `sessions`, `softswiss`, `suggested-parlays`, `tickets-bff`, `user-financials`, `users`, `verifications` |
| SQS event source mappings | 126 archivos `lambda-config.yml` | `admins`, `app-sync`, `betradar-mts`, `betradar-uof`, `bets`, `betsettlements`, `bff`, `booster-promotions`, `cache-management`, `carts`, `early-cashout`, `gamestats`, `igaming`, `live-stats`, `loyalty`, `platform-test`, `players-v2`, `promos`, `recommendations`, `search`, `seasons`, `selections`, `sessions`, `suggested-parlays`, `tickets`, `user-financials`, `users`, `userscore`, `usertracking` |
| Schedules o reglas EventBridge | 10 archivos en 8 servicios | `admins`, `games-v2`, `gamestats`, `loyalty`, `players-v2`, `search`, `seasons`, `usertracking`; falta cerrar el tipo efectivo por archivo |
| Dominios y base paths | `serverless-domain-manager` en 24 `serverless.yml` | `admins`, `agents`, `app-sync`, `bff`, `booster-promotions`, `carts`, `coupons`, `documents`, `early-cashout`, `igaming`, `igaming-bff`, `igaming-live`, `locations`, `loyalty`, `loyalty-bff`, `mcp`, `paymentmethods`, `search`, `sessions`, `softswiss`, `suggested-parlays`, `tickets-bff`, `user-financials`, `verifications` |
| Layers | Provider/function `layers` en 34 servicios | Servicios con OTel, Lambda Insights o layers propias |
| Secrets/SSM | `serverless-plugin-sync-secrets`, referencias SSM y workflows | `admin`, `bets` y un tercer servicio con el plugin; todos los servicios que declaran referencias SSM dependen del almacén externo |
| Logs/observabilidad | logs, Lambda Insights, Datadog y OTel | 42 usan Lambda Insights; 8 Datadog; los grupos de logs son efectos de Lambda/Serverless |
| VPC | `provider.vpc` y/o configuración PKL | Servicios que declaran subnets/security groups; valores compartidos en `config/sls/vpc.yml` |

No se encontraron recursos S3, SNS, Kinesis, DynamoDB o Cognito creados en
los `resources.yml` de servicios durante esta pasada. Sí hay dependencias de
SQS/Kinesis/EventBridge en configuraciones de eventos y esos recursos pueden
existir fuera del repositorio `api`.

### Plugins y qué hacen

| Plugin presente | Conteo | Reemplazo previsto |
|---|---:|---|
| `serverless-plugin-go` | 42 | build de Go de `draft-deploy` |
| `serverless-plugin-pkl` | 42 | evaluación PKL de `draft-deploy` |
| `serverless-plugin-lambda-insights` | 42 | layer/observabilidad declarada por Terraform o PKL; falta decidir owner de la layer |
| `serverless-plugin-lambda-deployments` | 42 | aliases, versiones y rollout de `draft-deploy` |
| `serverless-prune-plugin` | 42 | retención/prune de `draft-deploy` (`--keep-versions`) |
| `serverless-plugin-s3-remover` | 42 | lifecycle explícito de Terraform; no debe borrar datos durante deploy |
| `serverless-plugin-stage-reserved-concurrency` | 31 | concurrencia de `draft-deploy` |
| `serverless-plugin-sync-secrets` | 3 | workflow/SSM o Secrets Manager; `draft-deploy` sólo resuelve referencias, no crea secretos |
| `serverless-plugin-datadog` | 8 | observabilidad externa y configuración explícita de layer/env |
| `serverless-domain-manager` | 24 | dominio/certificado/DNS en Terraform; mapping en `draft-deploy` |

`locations` es la referencia concreta de dominio: declara `customDomains`,
usa `serverless-domain-manager` y ejecuta `sls create_domain`. El dominio
regional está en Terraform; el mapping no aparece como recurso CloudFormation.

## 2. Responsabilidad futura

| Recurso/capacidad | Responsable actual | Responsable futuro | Trabajo faltante |
|---|---|---|---|
| Lambda, versiones, alias, env, VPC, layers referenciadas, timeout/memoria | Stack Serverless/CloudFormation | `draft-deploy` | Completar paridad de PKL y adopción por servicio |
| Rollout, concurrencia y prune | Plugins Serverless | `draft-deploy` | Validar rollback y retención en cada servicio |
| Rol IAM de ejecución | CloudFormation generado desde `resources.yml` | `draft-deploy` para recursos propios; Terraform para roles compartidos | Añadir declaración PKL de trust/policies, creación idempotente y adopción segura de roles existentes |
| SQS/SNS, DLQ y policies | Serverless sólo para la cola explícita de `platform-test`; otros recursos externos o infra | `draft-deploy` para colas/DLQ/policies propias; Terraform para recursos compartidos | Añadir recursos de mensajería al contrato PKL y reconciliación sin borrar datos; resolver adopción de colas existentes |
| Kinesis | Externo/pendiente según ARN declarado | Terraform kinesis | Cruzar cada ARN de eventos con estado Terraform |
| Event bus compartido | Infra/externo | Terraform events | Confirmar buses y permisos; dejar reglas de workload a `draft-deploy` sólo si se acepta ese ownership |
| EventBridge rules/schedules y permisos Lambda | Serverless/CloudFormation o plugin | `draft-deploy` para reglas de función | Confirmar ownership de reglas compartidas y soportar adopción sin borrar reglas ajenas |
| HTTP API, rutas, integraciones, stage, deployments | Serverless/CloudFormation | `draft-deploy` para API propia o adoptada | Crear API nueva; validar ownership y rollback |
| API mappings | Domain Manager/external | `draft-deploy` | Ya implementado para create/no-op/conflict; actualización y delete quedan fuera |
| Custom domains | Terraform `aws/apigateway` | Terraform | No mover a `draft-deploy` |
| ACM y DNS/Route53/CloudFront | Terraform y/o módulos externos | Terraform | Confirmar módulo exacto y referencias cruzadas |
| Logs y retención | Efectos de Lambda/Serverless; observabilidad externa | Terraform/observabilidad | Declarar retención y alarmas; no asumir que el grupo existente es propiedad de Lambda |
| Layers compartidas | ARN fijo/plugin | Terraform/catálogo externo; `draft-deploy` consume referencias | Resolver owner, versionado y permisos de `GetLayerVersion`; no convertirlo en PR por servicio |
| Secrets/SSM | SSM/Secrets Manager + plugin/workflow | Terraform/secret-management; `draft-deploy` sólo lectura | Eliminar sincronización implícita y documentar permisos |
| Outputs/configuración compartida | Outputs CFN, archivos `config/sls` | Terraform outputs/SSM + PKL | Reemplazar consultas y separar datos de infra de defaults Serverless |

La asignación de EventBridge rules debe cerrarse por servicio: si una regla es
compartida o creada por Terraform, `draft-deploy` debe tratarla como externa;
si es exclusiva de una función, puede reconciliarla.

### Faltantes de implementación para conservar la experiencia de alta

1. Extender PKL con recursos propios de servicio: role/policies, cola/DLQ y
   API HTTP propia, además de sus referencias y nombres físicos.
2. Implementar en `draft-deploy` create/read/no-op para IAM role y policies,
   SQS/DLQ/policies y HTTP API/stage base.
3. Añadir detección de ownership y conflicto: un recurso existente con otro
   role policy, API, stage o cola no se sobrescribe.
4. Definir actualización segura. Inicialmente puede soportar sólo creación,
   coincidencia y conflicto; los cambios destructivos quedan fuera hasta tener
   una política de datos.
5. Sustituir referencias a ARNs creados por Serverless por outputs de la misma
   ejecución, sin introducir una lectura de CloudFormation.

## 3. Transferencia fuera de CloudFormation

Esto es un procedimiento propuesto, no ejecutado ni comprobado en una cuenta
real para todos los recursos.

### Inventario previo, sólo lectura

Para cada servicio y ambiente guardar:

1. `describe-stacks`, `describe-stack-resources` y `get-template` del stack.
2. Outputs, parámetros, tags, `DeletionPolicy`, `UpdateReplacePolicy` y
   eventos de stack.
3. Relaciones: Lambda → role/layer/log group; API → routes/integrations/stage;
   Lambda → event source mapping; regla → target/permission; queue → DLQ y
   productores/consumidores.
4. Referencias entre stacks (`Fn::ImportValue`), SSM, Secrets Manager, ARN y
   nombres físicos. Los datos que se conservan son ARN, nombre, ID, policy,
   configuración, tags, retención, mensajes pendientes y estado de cada
   consumidor.

No usar el nombre del recurso como prueba de ownership. La prueba mínima es
`StackResources` más las relaciones AWS y el código que lo referencia.

### Transferencia por tipo

| Tipo | Conservación y transferencia |
|---|---|
| Lambda/alias/versiones | Congelar despliegues; exportar configuración y alias; hacer que `draft-deploy` reconcilie el mismo nombre/ARN; retirar la función del template con `DeletionPolicy: Retain`; comprobar alias, permisos y triggers antes de volver a desplegar |
| IAM role/policies propios | Preparar adopción en `draft-deploy` con el mismo nombre/policy; retirar el recurso CFN con Retain; comprobar ARN y policy antes de desplegar. No reemplazar el role |
| SQS/DLQ propios | Pausar cambios, registrar atributos, DLQ, policy y mensajes; hacer que `draft-deploy` adopte el ARN/nombre; retirar del template con Retain y comprobar consumidores |
| SNS/Kinesis compartidos | Mantener el owner externo/Terraform; importar o conservar allí; no convertirlos en requisito de alta si el servicio sólo los referencia |
| API, stage, routes, integrations | Exportar definición y relaciones; hacer que `draft-deploy` adopte el API ID; retirar recursos CFN sólo después de comprobar una reconciliación sin cambios. La API no debe recrearse |
| Event source mappings/rules | Registrar UUID/ARN, estado, batch/concurrency, targets y permissions; transferir de a una integración; no borrar mappings compartidos |
| Domain, ACM, DNS, CloudFront | Mantener Terraform como owner; no mover a `draft-deploy`; validar certificados, aliases, origin y health antes de tocar mappings |
| Logs, layers, secrets | Conservar datos y versiones; importar grupos/layers/secrets en su owner correspondiente; nunca usar un deploy de aplicación como limpieza |

El orden seguro es: inventario → backup/export → preparar import/adopción en el
owner futuro (`draft-deploy` para recursos propios, Terraform para compartidos)
→ prueba de lectura/no-op → retirada del recurso del template con Retain →
plan de drift → cambio de deploy → validación funcional. No se debe eliminar el
stack como primer paso.

### Detención y recuperación

- Si el inventario está incompleto, detenerse antes de editar el template.
- Si Terraform plan propone reemplazo de un recurso con datos o un ARN
  distinto, abortar y corregir el import/configuración.
- Si el update CloudFormation falla, esperar/leer el estado; usar rollback
  normal y `continue-update-rollback` sólo con el recurso causante identificado.
- Si el stack queda `UPDATE_ROLLBACK_FAILED`, restaurar el template previo y
  resolver/importar el recurso antes de continuar. No hacer `delete-stack`.
- Si el recurso quedó retenido pero Terraform no pudo importarlo, dejarlo
  estable y documentar el ARN; no recrearlo con otro nombre ni borrar el
  original.
- Antes de cada lote debe existir un punto de retorno: template, parámetros,
  outputs, estado Terraform y evidencia de salud de mensajes/HTTP.

### Puntos no comprobados

No se comprobó todavía, recurso por recurso, qué stacks productivos importan
roles, queues, APIs o layers entre sí; tampoco se probó en dev una retirada de
un recurso Serverless con Retain seguida de import Terraform. Esa es una tarea
de migración posterior, con un servicio aislado y aprobación explícita.

## 4. Alta desde cero sin Serverless

### Secuencia propuesta

1. El dev agrega el servicio y sus recursos propios a PKL: funciones, role/policy
   de ejecución, HTTP API si es propia, cola/DLQ si corresponde, eventos,
   environment, VPC, layers y mappings.
2. CI ejecuta `draft-deploy plan`. El plan distingue recursos propios que debe
   crear/adoptar de infraestructura compartida que sólo debe leer. No invoca
   Terraform ni consulta outputs de CloudFormation.
3. `draft-deploy deploy` crea o adopta de forma idempotente el role, la API y
   las colas propias; después compila/publica Lambdas, configura aliases,
   mappings de eventos, reglas exclusivas, permissions, rutas, deployments y
   API mappings.
4. Terraform sigue siendo el owner de VPC, dominios, certificados, DNS,
   layers compartidas, secretos compartidos y otros recursos externos. El
   deploy sólo consume sus ARNs/IDs mediante la configuración acordada, sin
   requerir un cambio de infraestructura para cada servicio.
5. Las actualizaciones destructivas de recursos propios requieren una política
   explícita: conservar datos, no cambiar un recurso ajeno por nombre y
   rechazar conflictos. La primera versión puede limitarse a create/no-op y
   dejar updates destructivos fuera.
6. Probar HTTP, SQS/Kinesis/EventBridge, logs, permisos y repetición. El
   segundo plan/deploy debe ser no-op y no debe crear un stack CloudFormation.

El trabajo de migrar recursos históricos fuera de CloudFormation queda como
actividad excepcional de plataforma. No forma parte del alta normal.

### Prueba propuesta en dev

Crear un servicio temporal `serverless-exit-smoke` en `draftea-dev` desde el
repositorio de aplicación y el mismo workflow de CI, con:

- role y policy propios declarados en PKL;
- cola y DLQ propios declarados en PKL;
- una Lambda HTTP y una Lambda consumidora SQS;
- una HTTP API nueva declarada en PKL;
- PKL con ruta `/serverless-exit-smoke`, evento SQS y referencias SSM;
- `draft-deploy plan`, deploy, request HTTP, envío de un mensaje SQS, lectura de
  logs y repetición de plan/deploy.

Criterios: cero stacks de CloudFormation, cero comandos `sls`, cero paso manual
en `infra-draftea`, role/cola/API creados por el flujo de aplicación, mismos
ARN/nombres después de repetir, mensajes consumidos, mapping HTTP estable y
plan vacío. La limpieza debe usar el mismo owner del recurso y sólo después de
conservar los logs/evidencias acordados.

## 5. Retiro de Serverless del repositorio y CI

Orden recomendado:

1. **Contrato y cobertura.** Completar PKL para los campos que hoy sólo viven
   en `serverless.yml`: role, VPC, layers, observabilidad, concurrency,
   destinos, eventos y HTTP. Rechazar servicios con dependencia no cubierta.
2. **Pipeline paralelo.** Ejecutar `draft-deploy plan` contra un servicio sin
   modificar AWS y comparar Lambda/API/eventos con la salida actual.
3. **Cambio de deploy.** Reemplazar `sls deploy` por `draft-deploy deploy`, y
   `sls deploy function` por un comando equivalente de draft-deploy. Mantener
   rollback manual hasta completar la prueba de repetición.
4. **Infraestructura.** Migrar roles y colas propias al owner de
   `draft-deploy`; mantener recursos compartidos en Terraform; importar o
   conservar primero y retirar luego del template Serverless.
5. **Eliminación por servicio.** Cuando el servicio pase la prueba, retirar
   `serverless.yml`, `resources.yml`, plugins, lockfile/dependencias y scripts
   exclusivos. No borrar `config/sls` compartido hasta eliminar todos sus
   consumidores.
6. **Cierre global.** Retirar el instalador de Serverless, validaciones de
   `serverless.yml`, generación de `serverless.json`, consultas de outputs CFN
   y workflows/scripts de rollback que dependan de stacks.

### Usos encontrados y reemplazo

| Uso actual | Evidencia | Reemplazo | Retiro |
|---|---|---|---|
| `sls deploy` | `deploy/deploy.sh`, `services/*/package.json` | `draft-deploy deploy` | Cuando el servicio tenga paridad y rollback verificado |
| `sls deploy function` | `dev/sls-deploy-lambda-function.sh`, scripts de servicio | comando de función de `draft-deploy` o deploy normal selectivo | Cuando CI/dev use el flujo nuevo |
| `sls print` | `services/*/package.json` | `draft-deploy plan` / evaluación PKL directa | Después de comparar salida y errores |
| `sls package` | `dev/sls-deploy-lambda-function.sh` | build/package de `draft-deploy` | Con el último servicio migrado |
| `pkl eval > serverless.json` | `dev/sls-deploy-service.sh` | evaluación interna de `draft-deploy` | Cuando no exista consumidor Serverless |
| `serverless-plugin-*` | `package.json`, `serverless.yml` | tabla de plugins de este documento | Uno por uno, al cerrar su capacidad |
| `serverless-domain-manager` / `create_domain` | 24 servicios y hooks | Terraform para domain/cert/DNS + mapping de `draft-deploy` | Sólo después de validar mappings y ownership |
| `serverless.yml` como gate CI | `code_quality.yml`, `python/src/sls`, `python/src/otel` | validadores PKL/draft-deploy | Tras migrar todos los servicios |
| templates y outputs CloudFormation | Serverless generado y scripts/deploy auxiliares | outputs Terraform/SSM y lecturas directas de AWS | Cuando ningún job consuma stack outputs |
| `deploy.yml: type: serverless-go` | archivos `services/*/deploy.yml` | tipo/runner de draft-deploy | Último paso del servicio |

`code_quality.yml` aún inspecciona cambios en `serverless.yml` y
`lambda-config.yml`; durante la transición debe conservarse como guard de
compatibilidad, no como mecanismo de deploy. El workflow `pkl_completeness.yml`
es reutilizable, pero debe dejar de evaluar PKL sólo para generar un documento
Serverless.

## Comandos de auditoría ejecutados

Todos fueron lecturas locales:

```text
rg --files api/services | rg '(serverless\.yml|service\.pkl|lambda-config\.yml|resources\.yml|package\.json)'
rg -n --glob 'resources.yml' 'Type:' api/services
rg -n -i 'serverless|sls|cloudformation|pkl eval|outputs' api/.github api/scripts api/deploy api/dev api/services
rg -n --glob '*.tf' 'aws_(sqs_queue|sns_topic|s3_bucket|iam_role|lambda_permission|api_gateway_domain_name|...)' infra-draftea/aws
rg -n 'SQS|Kinesis|EventBridge|Schedule|ApiMapping|Role|Environment|Layers|VPC' draft-deploy/internal
```

Resultado resumido: 42 servicios Serverless, 4 servicios PKL, 42 roles IAM
explícitos, una cola SQS explícita, 35 servicios HTTP, 24 con Domain Manager,
42 plugins Go/PKL/Insights/Deployments/Prune/S3-remover, y cobertura de
`draft-deploy` para Lambda/eventos/API adoptada, con faltantes concretos para
IAM propio, colas propias y creación de API; Terraform sigue cubriendo
dominios, certificados, DNS, VPC y recursos compartidos.
