# Local solution apps

`manifest.LoadApps(root)` checks source files for apps under one solution
installation. An app owns no store and receives no general browser credentials.
These files grant no runtime authority and have no effect on solution v1 delivery.

At the solution root, list the operations approved for each app in
`solution.apps.codefly.yaml`.

```yaml
schema: codefly/solution-apps/v1
solution: sample
apps:
  reader: [item.read, item.list]
```

Each entry needs a matching `apps/<name>/app.codefly.yaml`. Request only
the operations this app needs, all from its own approved list.

```yaml
kind: app
name: reader
solution: sample
operations: [item.read]
ui: ./ui
```

Place `view.json` in the UI directory, here `apps/reader/ui/view.json`.

```json
{"title":"Items","actions":[{"label":"Read","operation":"item.read"}]}
```

- All fields shown are required. Use one document per file, at most 256 KiB.
  Unknown or duplicate keys, YAML aliases, merges and nulls are rejected.
  Quote identifiers that YAML would otherwise read as booleans or numbers.
- Solution names, app names and operation segments are 1–63 ASCII bytes.
  Start with a lowercase letter, then use lowercase letters and digits with
  single hyphens between words. Operations have at least two dot-separated
  segments. Each list contains 1–256 distinct IDs. Wildcards are invalid.
- The index must list at least one app. The reader checks both directions
  against `apps/*/app.codefly.yaml`. Without either declaration it returns
  `(nil, nil)`. Otherwise it returns apps sorted by name, keeping each app's
  requested operation order, or an error with no partial result.
- Use a relative UI directory below the app, with forward slashes and an
  optional leading `./`. No traversal or symlinks. All three files must be
  regular files.
- Titles and labels need at least one character outside Unicode White_Space
  and U+FEFF (byte order mark). Each action references
  a distinct operation in the app's own list. An approved operation omitted
  from that list cannot appear in the view.

See the [two-app fixture](testdata/apps/) for a complete example.

## Opt in to one local read-only app

The operator selects one app with `SOLUTION_APP=sample/reader`. The caller
passes those two names to `manifest.LoadAppRuntime(root, "sample", "reader")`.
The loader validates the same sources as `LoadApps` and retains the selected
view from that read. With no selection, callers continue to use the existing
composition. `LoadApps` ignores runtime bindings.

The solution owner approves calls separately in
`solution.app-bindings.codefly.yaml` at the solution root. The same file
size, strict YAML and regular-file rules apply.

```yaml
schema: codefly/solution-app-bindings/v1
solution: sample
bindings:
  item.read:
    audience: inventory
    binding: items
    procedure: /example.v1.InventoryService/GetItem
    input: organization
    scopes: [thing.item:read]
  item.list:
    audience: inventory
    binding: items
    procedure: /example.v1.InventoryService/ListItems
    input: empty
    scopes: [thing.item:list]
```

Every mapping must name an operation approved for at least one app in the
index. The loader checks **all** mappings, including those outside the selected
view. Audience and binding use the app slug grammar. A procedure names a
package, service and a `List` or `Get` method with a capitalized suffix.
Each call needs at least one distinct `kind:read` or `kind:list` scope.
Resource kinds use lowercase identifiers with single dot, underscore or
hyphen separators.

Only the selected app's visible actions appear in the result, in view order.
An unmapped action has no JSON `call` field and stays unavailable. At least
one visible action must be callable. Other apps can have no mappings.
The app cannot supply a call in its view or request another app's operations.

The CLI must check calls against actual module contracts and routes before
emitting the optional `app` field in edge routes. A method name alone cannot
prove unary read semantics. The trusted edge supplies the entire input,
either `{"organizationId": "<verified session organization>"}` for
`organization` or `{}` for `empty`. The browser cannot select an app,
supply arguments, override a binding or choose a procedure or scopes.
