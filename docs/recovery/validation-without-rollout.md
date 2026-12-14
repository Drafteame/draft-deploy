# Deploy recuperable: borrar o cambiar solo campos de runtime

## El caso

Un deploy en modo recuperable (`--state-table` y `--package-bucket`) donde NINGUNA función se despliega con una versión nueva, y algo posterior necesita que el servicio esté validado:

- el plan solo borra funciones (`DELETE_FUNCTION`), o
- el plan solo cambia campos fuera de versión (concurrencia, tags, async) y hay triggers viejos para quitar (`RemoveStale`).

## Por qué

X5 solo borra, y X8 solo quita triggers viejos, detrás de un `VALIDATE_SERVICE` CONFIRMED cuyo resultado sea `{"healthcheck":"passed"}`. Ese resultado solo lo produce un healthcheck real. Nadie lo sintetiza: ni G1, ni R3, ni R4. X6 cierra con `{"healthcheck":"skipped"}` cuando el healthcheck está apagado, y X5/X8 lo tratan como "no validado".

## Qué hace el deploy

1. Si algo necesita la validación y nada se desplegó, valida con un healthcheck REAL el alias de las funciones que quedan (las que tienen healthcheck habilitado).
2. Si no hay ninguna validable:
   - un plan que borra se rechaza ANTES de tocar AWS: el servicio se bloquea con `UNSUPPORTED_CHANGE`, sin pasos en el ledger;
   - la limpieza de triggers viejos se omite con un aviso (`Result.Warnings`, y el log): nunca se fuerza.
3. Sin nada que borrar ni limpiar, un servicio sin cambios no escribe ningún `VALIDATE_SERVICE`.

## Workaround

El mensaje del error y el aviso lo dicen (`run.Workaround`, sin nombres de función ni valores):

- desplegar el servicio sin `--state-table` y `--package-bucket` (camino clásico), o
- sumar un cambio de código o configuración que se pueda validar (una función que se despliegue con healthcheck habilitado).

Tests: `TestExecuteDeleteWithoutAHealthcheckIsRefusedBeforeAnyEffect`, `TestUnsupportedPlanMessageNamesTheWorkaround`, `TestRemoveStaleIsSkippedWithoutAPassedValidation`.
