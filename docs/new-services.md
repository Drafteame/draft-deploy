# Servicios nuevos con draft-deploy

El servicio se declara en `service.pkl`. Los campos existentes de Lambda y
HTTP se conservan. Los recursos propios usan `managedBy = "draft-deploy"` y
se nombran como `<servicio>-<ambiente>-<recurso>`; una coincidencia de nombre
no adopta un recurso automáticamente.

Los recursos compartidos se declaran con `ref`. En particular, las colas y
DLQ siguen siendo responsabilidad de Terraform. draft-deploy sólo consume el
ARN referenciado para configurar el evento SQS y sus permisos; declarar el
evento no crea la cola.

IAM propio puede declarar confianza y policies explícitas. No se agregan
permisos automáticamente. Roles, APIs o colas ajenos producen conflicto; las
referencias externas no producen operaciones de creación. Los reemplazos no
soportados se rechazan durante el parseo.

`draft-deploy plan` muestra CREATE/UPDATE/CONFLICT y advertencias de recursos
externos. El flujo de deploy es idempotente y conserva lo creado si falla un
paso posterior; repetirlo completa lo pendiente. La migración/adopción de
recursos existentes desde CloudFormation es una tarea separada.
