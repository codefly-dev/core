# Run profiles and runtime selection

A run decides, per service, which runtime context it starts in: `native`, `nix`,
`container`, or `free` (the agent's own preference among what the host offers).
Core owns the model and its validation; the CLI owns the flags.

## Where a selection comes from

Most specific first:

| Source | Scope | Declared in |
| --- | --- | --- |
| The run's own selection | this invocation | CLI (`--runtime-context-for`) |
| A named run profile | shared by the workspace | `run-profiles.<name>.runtime` in `workspace.codefly.yaml` |
| User preferences | one developer, one checkout | `preferences.codefly.yaml` (not committed) |
| The launch context | the whole run | CLI (`--runtime-context`) |

Each source is one `RuntimePreferences`: an optional `default`, `by-agent`, and
`by-service`. Within a source, by service wins over by agent, which wins over the
default.

```yaml
run-profiles:
  built:
    runtime:
      default: native
      by-agent:
        python-fastapi: container
      by-service:
        users/accounts: container
    exclude-dependencies:
      - coordination/work-coordinator
```

## Rules

- **Contexts are checked where the file is read.** An unknown context in a
  profile refuses the workspace load; one in `preferences.codefly.yaml` refuses
  `LoadUserPreferences`. Neither becomes a silently ignored line.
- **Services and agents are checked against the composition**, when the profile
  is resolved (`Workspace.ResolveRunProfile`), like exclusions: an unknown
  service, an ambiguous bare name, and an agent no service uses are refused by
  name.
- **A service has one key.** Profile and run selections are canonicalized to
  `module/service` before they are merged, so `accounts` in a profile and
  `users/accounts` on the command line are one service and the run wins. Two
  references to one service that disagree inside one source are refused.
- **Preferences accept both names.** `by-service` is read by `module/service`
  first and by bare name second (`UserPreferences.RuntimeContextForService`).

`container` means what the service's agent makes of it. An agent that adopts
`runtime-init-image/v1` starts the service from the image its recipe builds; see
[the agent contract](agent-contract.md#local-runtime-image-handoff).
