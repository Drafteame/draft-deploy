# Handler source directory

draft-deploy finds a function's source in `cmd/**/<function key>/main.go`. A
handler that lives somewhere else declares `sourceDir` in its
`lambda-config.pkl`:

```pkl
["createidentityvalidation"] = new fn.FunctionConfig {
  sourceDir = "http/createidentityvalidation"
  events {}
}
```

`sourceDir` is `String?` in `jumpship.FunctionConfig`: the directory that holds
the function's `main.go`, relative to the service directory. Leaving it unset
keeps the lookup under `cmd/`.

## Rules

| `sourceDir` | Result |
| --- | --- |
| unset | `cmd/**/<function key>/main.go`, as before |
| `http/createidentityvalidation` | that directory, which may be inside or outside `cmd/` and may be named differently from the function key |
| absolute, with a `..` segment, blank, or ending with `/` | the config is refused when it is read |
| a directory that does not exist or has no `main.go` | the function fails before anything is built |
| a symlink that resolves outside the service directory | the function fails before anything is built |

The directory is checked twice: by the PKL constraint of the package and again
by draft-deploy, so a `service.pkl` written by hand or built against an older
package gets the same refusal.

## What uses it

The directory feeds the build (`go build .` runs inside it) and the
healthcheck detection (the handler's imports, framev2 engine or health
decorators). The function's identity (`<service>-<stage>-<function key>`), the
plan and the ledger do not depend on it.

## Discovery of `lambda-config.pkl`

`service.pkl` imports the function configs with
`import* "cmd/**/lambda-config.pkl"`. A function outside `cmd/` needs one more
`import*` glob for its source root (for example `http/**/lambda-config.pkl`),
merged into the same `functions` mapping. The globs are explicit per root, not
`**/lambda-config.pkl`, which would also walk `node_modules`.

## Older binaries

A draft-deploy that predates `sourceDir` ignores the field and fails for such a
function with `source directory for function "<key>" not found`. The message
points at `sourceDir` and at the version of draft-deploy and the jumpship
package.
