# SDK Reference

CLI dependency sessions are available from the leaf package
`github.com/codefly-dev/core/sdk/dependencies` (usually imported as `sdk`).
It launches the CLI through the existing control protocol and does not link
agent management or container engines into its caller. The original root
`sdk.WithDependencies` API remains compatible through aliases to the same
implementation, including its shared environment ownership registry. Root
`sdk.New` / `Env` retains deprecated direct-agent management.

**No container engine, from either entry point.** Neither `sdk` nor `agents`
reaches a container runtime client. The CLI owns every daemon call; a consumer
links the SDK to boot dependencies and gets no such client in its build graph.
This is a dependency-surface promise, not only a layering preference — a client
in the graph lands in the consumer's `go.mod` together with its advisories, and
an advisory whose newest published release carries no fix leaves that consumer
with a permanently red `govulncheck` and no version to bump to.
`TestSDKDoesNotLinkAContainerRuntimeClient` fails in core at the change that
would reintroduce the edge.


The SDK provides language-agnostic dependency management for development and testing. It starts real infrastructure via codefly agents and injects connection strings as environment variables.

## Two Entry Points

### 1. `sdk.WithDependencies()` — CLI-based (recommended)

Reads `service.codefly.yaml` from the current directory, resolves the full dependency graph, and starts everything via the `codefly` CLI binary.

```go
import sdk "github.com/codefly-dev/core/sdk/dependencies"

func TestMyService(t *testing.T) {
    ctx := context.Background()

    env, err := sdk.WithDependencies(ctx)
    require.NoError(t, err)
    defer env.Stop(ctx)

    pgURL := env.Connection("postgres", "connection")
    // pgURL = "postgresql://localhost:23450/postgres"
}
```

**How it works internally:**

1. Mints an invocation identity for the session and creates a private `0700`
   directory to hold its control socket
2. Runs `codefly run service --exclude-root --cli-server` as a subprocess, with
   the socket path and the session credentials in the child's environment
3. Waits for the child to bind the socket, then makes it prove it owns the
   session (`SessionHandshake`)
4. Waits for all services to be ready (`GetFlowStatus`), tracking which
   dependency is still starting (see [Readiness Attribution](#readiness-attribution))
5. Extracts network mappings and configurations from the CLI
6. Resolves them into the session's environment, and injects it into the calling
   process unless the session is command-scoped (see below)

**Why it uses the CLI binary:** This creates a universal integration testing pattern. The same `codefly` binary can be called from Go, Python, Rust, TypeScript, or any language. No language-specific dependency management code needed.

### 2. `sdk.New()` — Direct agent management

For simpler cases, agent development, or when you do not have a `service.codefly.yaml`:

```go
import "github.com/codefly-dev/core/sdk"

func TestWithInfra(t *testing.T) {
    ctx := context.Background()

    env := sdk.New()
    env.Add("postgres")
    env.Add("external-temporal")
    require.NoError(t, env.Start(ctx))
    defer env.Stop(ctx)

    pgURL := env.Connection("postgres", "connection")
    temporalAddr := env.Connection("external-temporal", "connection")
}
```

**How it works internally:**

1. For each agent: parse agent identity, find latest local binary
2. Spawn agent process, connect via gRPC
3. Call `Builder.Load() → Builder.Create()` (scaffolds temp service dir)
4. Call `Runtime.Load() → Runtime.Init() → Runtime.Start()`
5. Extract configuration from `InitResponse`
6. Store connection strings in the `Env.configs` map

You can also load dependencies from a service file:

```go
env := sdk.New()
env.Load("./path/to/service/dir")  // reads service.codefly.yaml
env.Start(ctx)
```

## Options

### WithDependencies Options

```go
// Enable debug logging
env, _ := sdk.WithDependencies(ctx, sdk.Debug())

// Custom timeout (default: 10s)
env, _ := sdk.WithDependencies(ctx, sdk.Timeout(30*time.Second))

// Keep a stable local stack warm across test runs.
env, _ := sdk.WithDependencies(ctx, sdk.WithKeepRunning(), sdk.WithNamingScope("dev"))

// Omit optional dependencies for this run.
env, _ := sdk.WithDependencies(ctx, sdk.WithExcludedDependencies("infra/temporal"))
```

`WithKeepRunning` is for local development loops. It first tries to attach to an
already-running CLI server started from the same plan. If none is available, it
starts one and releases it instead of destroying it during `Stop` / `Destroy`.
Use a stable naming scope, then clean test data explicitly between runs. See
[Session Isolation](#session-isolation) for what "the same plan" means.

`WithExcludedDependencies` removes optional services from the dependency graph
for the run. For example, tests that only need Postgres and Neo4j can exclude
`infra/temporal` while the Temporal teardown leak is being fixed.

Set `CODEFLY_BINARY=/path/to/codefly` when dogfooding a local CLI build before
installing it onto `PATH`.

The underlying CLI also supports:

```go
import "github.com/codefly-dev/core/cli"

deps, _ := cli.WithDependencies(ctx,
    cli.WithDebug(),
    cli.WithTimeout(30*time.Second),
    cli.WithNamingScope("test-1"),    // port namespace isolation
    cli.WithSilence("store/redis"),   // suppress logs for specific services
)
```

## Readiness Attribution

`GetFlowStatus` reports a per-service view alongside the flow-wide verdict, so a
caller that overruns its readiness budget can name the dependency it waited on
instead of reporting an aggregate. Each entry carries the service unique, the
stage it reached (`ServiceLifecycle`), when it entered that stage, and its last
`HealthReport` — the failing predicate included, as described in
[Declared Readiness](readiness.md).

Acquiring an image is a stage of its own. A cold registry pull and a slow boot
overrun for unrelated reasons, and a suite that records setup timing has to tell
them apart.

```go
env, err := sdk.WithDependencies(ctx, sdk.WithTimeout(2*time.Minute))

var overrun *sdk.ReadinessTimeout
if errors.As(err, &overrun) {
    for _, service := range overrun.Pending() {
        // An absent entered_at is not an absent time: GetEnteredAt() returns
        // nil and AsTime() renders it as the Unix epoch, so check before use.
        since := "an unreported time"
        if at := service.GetEnteredAt(); at != nil {
            since = at.AsTime().String()
        }
        t.Logf("%s stalled in %s since %s", service.GetService(), service.GetLifecycle(), since)
    }
}
```

An explicit positive `WithTimeout` also sets the readiness deadline for a newly
launched `codefly run service`. Omitting the option preserves the CLI's default.
Attaching to a running stack leaves its original startup deadline in place.

A dependency the flow declares it cannot start is not a timeout, and waiting
out the budget cannot change that verdict. `WaitForReady` returns a
`*sdk.ReadinessFailure` as soon as one is reported, so a suite fails in seconds
on a broken dependency instead of spending its whole readiness budget first.

Stage durations on both errors are measured as of the moment the wait ended, so
an error logged after teardown still reports the elapsed time that actually
belonged to the wait.

`env.Readiness()` returns the same view for a live session, as of its last poll.

An orchestrator that reports no per-service entries leaves both empty and the
flow-wide verdict unchanged, so an older CLI keeps working — it just cannot be
asked which dependency stalled.

## Session Isolation

Every default `WithDependencies` call is a **disposable session**. It mints an
invocation identity from `crypto/rand`, so nothing about the session is derived
from the workspace name:

| | control channel | naming scope |
|---|---|---|
| disposable (default) | Unix socket in a private `0700` directory owned by this process | `<your label>-s<invocation>` |
| reusable (`WithKeepRunning`) | Unix socket in a directory keyed by the reuse fingerprint | your label, unchanged |
| shared (`WithSharedControlChannel`) | TCP port hashed from the workspace name | your label, unchanged |

Two test packages in one workspace, or two worktrees checked out under the same
workspace name, therefore get separate control channels, state directories and
containers with no naming flags at all. Stopping one session does not touch the
other.

**Ownership.** The SDK creates the socket's directory, so only the SDK process
can put a socket there — the child cannot lose a bind race, and there is no
deterministic port for an unrelated server to occupy. On top of that, the child
must answer `SessionHandshake` by signing a fresh nonce with the per-invocation
secret it received through its private environment. The SDK verifies the proof
before it reads any environment, polls readiness, or sends `StopFlow` /
`DestroyFlow`. A server that cannot produce the proof is refused.

**Platform support.** Unix domain sockets, and therefore isolated sessions, are
available on Linux and macOS. Windows callers must pass
`WithSharedControlChannel()`.

**Contract for CLI implementers.** A control server started by the SDK reads:

| Variable | Meaning |
|---|---|
| `CODEFLY_CLI_SERVER_SOCKET` | absolute path the control server must bind instead of any TCP port |
| `CODEFLY_SESSION_ID` | invocation identity to echo in the handshake, and to carry into state paths, container labels and log roots |
| `CODEFLY_SESSION_SECRET` | HMAC key for the handshake proof — never log it, and never write it into workspace state, fixtures or anything a later reader may publish |

`CODEFLY_CLI_SERVER_PORT` is removed from the child environment for isolated
sessions. Use `github.com/codefly-dev/core/sdk/session` to read the session and
compute the proof rather than reimplementing it.

**Bind the socket; never unlink an existing one.** If the path is already in
use, fail — do not remove it and retry. This differs from `agents.Serve`'s
handling of `CODEFLY_AGENT_UDS_PATH`, and the difference matters: an agent
socket lives in a fresh per-spawn directory where nothing else can be present,
while a reusable session's path is stable and shared. Unlinking a live socket
there does not stop the server holding it, it just frees the path, so a second
child binds it and a second stack comes up over the first one's containers and
state with no error on either side. The SDK owns the directory and clears stale
sockets itself, refusing when a server still answers; a bind failure reaching
the CLI means a genuine conflict the caller must see. Removing the socket on
your own clean shutdown is fine.

The SDK stores a reuse receipt beside the socket (`receipt.json`, mode `0600`
inside the `0700` directory) so a later invocation can recognise a warm stack.
It holds the session secret, which is why it lives only there; it is dropped
before a replacement session is started.

### Running against an older CLI

A CLI that ignores `CODEFLY_CLI_SERVER_SOCKET`, or that does not implement
`SessionHandshake`, is reported as an explicit error naming the missing
capability. The SDK never silently falls back to the shared workspace port
while claiming isolation. To drive such a CLI, opt out deliberately:

```go
env, _ := sdk.WithDependencies(ctx, sdk.WithSharedControlChannel())
```

That restores the pre-isolation behaviour — a workspace-hashed control port,
shared by every invocation of that workspace name, with no proof that the
server answering it is the child that was started.

**Which CLI honors the socket.** The contract shipped in core **v0.3.31**, so a
CLI honors it exactly when the core it pins is v0.3.31 or newer — read that from
its `go.mod` rather than from its own version number, which tracks the CLI's
release line and not this contract. CLI **v0.1.155** pins core v0.3.35 and is the
version this was verified against; CLI v0.1.145 pins core v0.3.20 and predates
the contract, which is what the missing-socket error reports.

A separate gate can block moving to such a CLI: it refuses to provision when a
service agent does not acknowledge the run's container recovery scope. That
acknowledgement is the `v2` marker layout, unchanged since core v0.3.29, so an
agent built against any core from v0.3.29 onward satisfies a newer CLI — an
agent published before it does not, and the fix is a rebuilt agent, never a
downgraded CLI. Both halves have to move together: pinning an old CLI to satisfy
an old agent pins away the socket contract with it.

### Reusable sessions

`WithKeepRunning` is explicit reuse mode, so its naming scope stays stable and
its containers survive between runs. Its control directory lives under the
user's cache root rather than the temporary root: the name is derived from the
plan, so it is predictable, and a predictable name in a world-writable
directory could be pre-created by another local user. Attaching to a warm stack
requires more than a matching workspace name: the SDK records a receipt next to
the control socket and reuses the stack only when the **reuse fingerprint**
matches —
workspace, service and its declared dependencies, naming scope, fixture, run
profile, exclusions, silenced services, dependency home and CLI binary. A run
with a different fixture or profile starts its own stack instead of inheriting
one built from another plan.

Several processes can be keyed to one warm stack — parallel test packages that
share a naming scope, for instance. The attach-or-spawn decision is serialized
across them by an advisory lock on the control directory, so exactly one process
spawns the stack and the rest attach to the receipt it publishes. Without it the
window between "no receipt yet" and "receipt written" is open: a second process
either refuses because the first child has since bound the socket, or spawns a
second CLI over the first one's containers, which the SDK then sees as an `EOF`
on the first RPC it makes. Only the decision is held, never the session, so the
packages still run concurrently once the stack is up. The wait is bounded — five
minutes, or the caller's own timeout when that is longer — so a process that
wedges mid-start fails the waiters with an error naming what they waited for,
rather than hanging them until the test binary's own panic timeout. A holder
that dies releases the lock along with its file descriptors.

### Borrowed sessions

When a parent Codefly runtime already injected live dependency endpoints, the
SDK reuses them instead of nesting a second flow. That session is *borrowed*:
`Stop` and `Destroy` leave the parent's stack running, and invocation-scoped
configuration overrides are rejected rather than silently ignored.

### Session directory

By default a session is anchored to the working directory at the moment it
starts: the module and service owning that directory become its identity, and
the Codefly process runs there. `WithDirectory` pins an absolute directory
instead, so one process can drive several stacks, each on its own service:

```go
alpha, _ := sdk.WithDependencies(ctx, sdk.WithDirectory("/abs/path/shop/web"))
beta, _ := sdk.WithDependencies(ctx, sdk.WithDirectory("/abs/path/office/portal"))
```

`WithService` names the identity instead of the path, the way
`codefly run service <module>/<service>` does, and resolves it through the
workspace found up from the working directory:

```go
deps, _ := sdk.WithDependencies(ctx, sdk.WithService("greeter-go/backend"))
```

It is the option for a caller that owns no `service.codefly.yaml` of its own — a
solution-level test package sits outside every service, and would otherwise have
to compute the on-disk path of the service it drives. Only the workspace is
found by walking up, so the name resolves the same from anywhere inside it. The
CLI starts from that composing workspace with the explicit service selector,
even when a local override or imported module places the service in another
checkout. The session retains the module and service resolved by that
composition; it does not adopt a workspace found above the source checkout.
Reusable stacks include the composing workspace path and service in their
fingerprint, so two compositions sharing a checkout do not share a stack. The
module half is required: a bare service name is refused rather than guessed at
across modules. `WithService` and `WithDirectory` both anchor the session, so
passing both is rejected rather than resolved by precedence. A session that
borrows its dependencies from a parent Codefly runtime spawns nothing, so a name
that does not resolve where that runtime placed the test falls back to the
working directory instead of failing.

Isolated sessions already get their own control socket, so concurrent sessions
need no naming flags. On the two channels that are not per-invocation —
`WithSharedControlChannel`, whose port is hashed from the workspace name (and
is taken verbatim from `CODEFLY_CLI_SERVER_PORT` when the caller's environment
sets one), and a `WithKeepRunning` directory keyed by the reuse fingerprint —
two sessions in one process can still select the same control endpoint. The
second is refused with an explicit error rather than silently driving the first
session's Codefly server.

A session's identity is resolved once from that directory and never follows a
later `os.Chdir`. Use `deps.Service(ctx)` / `deps.Module(ctx)` to read it; the
package-level `sdk.Service()` / `sdk.Module()` resolve from the current working
directory instead and are deprecated.

### Environment: command-scoped or process-global

A session resolves everything it projects — identity, endpoints, its own
configuration and its dependencies' — before touching anything.

**Command-scoped (recommended, and the only option for parallel sessions).**
`WithCommandScopedEnvironment` keeps the session out of `os.Environ`. Hand the
resolved values to the child processes that need them:

```go
deps, _ := sdk.WithDependencies(ctx, sdk.WithCommandScopedEnvironment())
cmd := exec.Command("./my-service")
cmd.Env = deps.Environ()               // process environment + this session
address := deps.EnvironmentVariables()["CODEFLY__ENDPOINT__SHOP__STORE__TCP__TCP"]
url := deps.Connection("configuration/shop/store", "connection")
```

`Connection` takes the producer's configuration coordinates, not a bare agent
name — the key patterns it matches are the two listed under *Retrieving
Connection Strings* below, so the first argument is the configuration origin
(`configuration/<module>/<service>`) and the second the information name.

`Environ` starts from the process environment and applies the session on top,
with one exception: a value another SDK session injected into `os.Environ` is
**dropped**, because it belongs to a different workspace and points at
dependencies this session never declared. Values the SDK never wrote — the
caller's own environment — are passed through unchanged. That is what keeps
borrowed values distinguishable from SDK-owned ones, and what lets independent
sessions drive their own children safely.

**Process-global injection (compatibility).** Without that option — and through
`deps.SetEnvironment(ctx)` — the session writes its values into `os.Environ` so
`os.Getenv` and the package-level `sdk.Connection` keep working. `os.Environ` is
one process-wide resource, so:

- Exactly one session owns it at a time. A second session is **rejected before
  it provisions anything** — `WithDependencies` claims the process environment
  before it spawns Codefly, so a competing session fails in milliseconds rather
  than starting a dependency stack it would immediately tear down. The error
  names the session holding the environment. Run the second one command-scoped
  instead.
- A session whose Codefly process has exited can no longer release what it
  injected, so the next session restores its values and takes over rather than
  being locked out by a caller that forgot to `Stop`.
- Values are resolved first, then written. A resolution failure leaves the
  environment untouched, and a failed write rolls its round back.
- `Stop`, `Destroy`, and `ReleaseEnvironment` give ownership back: every
  variable the session still owns returns to what it was before the session
  first injected it, and one the caller has since changed is left alone.
- Calling `SetEnvironment` again on the same session re-resolves and re-applies;
  release still restores the values captured before the first injection.

### Orchestrator-supplied process variables

Everything above reaches the process under a key the SDK derives — endpoints as
`CODEFLY__ENDPOINT__…`, configuration as
`CODEFLY__SERVICE_CONFIGURATION__<UNIQUE>__<INFO>__<KEY>`. Some values cannot be
projected that way: a runtime that reads a wire contract by its own fixed name
needs that exact name, not a prefixed rendering of it.

`GetConfigurationResponse.process_variables` is the channel for those. The CLI
returns key/value pairs and the session installs them verbatim, so a service run
under `--exclude-root` can receive an input the CLI derived for the root:

```go
env, _ := sdk.WithDependencies(ctx)
consumed, _ := manifest.ParseConsumedAPIs(
    env.ProcessVariable(manifest.APIConsumesEnvironmentVariable))
```

Read them with `ProcessVariable`, not out of `EnvironmentVariables()`. A session
that borrowed its dependencies from a parent Codefly runtime resolves no values
of its own, so the map is empty for it; `ProcessVariable` reads the process
environment that runtime installed them into instead of reporting a variable
that is present as absent.

**Names must be in the `CODEFLY__` namespace.** These values are installed
verbatim, so an unnamespaced name would let the orchestrator replace a variable
the caller itself runs on — `PATH`, `HOME` — in a session that injects globally,
and would *delete* that variable from a concurrent session's children, because
`Environ` drops every key another session owns. Both failures are invisible where
they surface. Widening the namespace later stays backwards compatible; narrowing
it would not.

They are resolved last, so a name the orchestrator chose is the one the process
sees. A key outside the namespace or containing `=`, the same key sent twice, or
a value containing a NUL byte fails the resolution rather than being dropped
silently. An orchestrator that returns none leaves the environment exactly as it
was.

### NamingScope

`WithNamingScope` is a human label, not an isolation primitive — disposable
sessions are already unique without it. Use it to make a scope readable in
container names and logs, or to name a reusable stack:

```go
// Test A
cli.WithDependencies(ctx, cli.WithNamingScope("test-a"))
// Test B
cli.WithDependencies(ctx, cli.WithNamingScope("test-b"))
// Different naming scopes → different deterministic ports → no collisions
```

Under `sdk.WithDependencies` the effective scope is `test-a-s<invocation>`, so
two concurrent runs that both pass `test-a` still stay apart.

The scope is appended to the endpoint name before hashing, so `ToNamedPort(ws, mod, svc, "grpc-test-a", "grpc")` produces a different port than `ToNamedPort(ws, mod, svc, "grpc-test-b", "grpc")`.

## Retrieving Connection Strings

### From the SDK

```go
// WithDependencies pattern — reads the session's own resolved values
env, _ := sdk.WithDependencies(ctx)
url := env.Connection("postgres", "connection")

// Direct pattern
env := sdk.New()
env.Add("postgres")
env.Start(ctx)
url := env.Connection("postgres", "connection")
```

### From Environment Variables

All connection strings are also available as environment variables:

```go
url := os.Getenv("CODEFLY__SERVICE_CONFIGURATION__STORE__POSTGRES__CONNECTION__URL")
```

Pattern:
```
CODEFLY__SERVICE_CONFIGURATION__{MODULE}__{SERVICE}__{INFO_NAME}__{KEY}
CODEFLY__SERVICE_SECRET_CONFIGURATION__{MODULE}__{SERVICE}__{INFO_NAME}__{KEY}
```

The `Connection()` helper tries both patterns:
```
CODEFLY__SERVICE_{SERVICE}__{NAME}__CONNECTION
CODEFLY__{SERVICE}__{NAME}__CONNECTION
```

## Cleanup

Always clean up in tests:

```go
// WithDependencies
env, _ := sdk.WithDependencies(ctx)
defer env.Stop(ctx)  // calls cli.Destroy → kills all agent processes

// Direct
env := sdk.New()
env.Start(ctx)
defer env.Stop(ctx)  // calls Runtime.Destroy on each agent, removes temp dirs
```

`Stop()` on the direct SDK:
1. Calls `Runtime.Destroy()` on each running agent
2. Closes gRPC connections
3. Removes temporary directories

`Stop()` on the CLI-based SDK:
1. Calls `cli.DestroyFlow()` via gRPC
2. Kills the CLI subprocess

## Full Example: Go Test with Postgres + Temporal

```go
package myservice_test

import (
    "context"
    "database/sql"
    "testing"

    "github.com/codefly-dev/core/sdk"
    "github.com/stretchr/testify/require"
    _ "github.com/lib/pq"
)

func TestServiceIntegration(t *testing.T) {
    ctx := context.Background()

    // Start all infrastructure
    env := sdk.New()
    env.Add("postgres")
    env.Add("external-temporal")
    require.NoError(t, env.Start(ctx))
    defer env.Stop(ctx)

    // Get connection strings
    pgURL := env.Connection("postgres", "connection")
    require.NotEmpty(t, pgURL)

    temporalAddr := env.Connection("external-temporal", "connection")
    require.NotEmpty(t, temporalAddr)

    // Test against real postgres
    db, err := sql.Open("postgres", pgURL)
    require.NoError(t, err)
    defer db.Close()

    err = db.PingContext(ctx)
    require.NoError(t, err)

    // Create table, insert data, query — all against real postgres
    _, err = db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS test (id serial PRIMARY KEY, name text)")
    require.NoError(t, err)

    _, err = db.ExecContext(ctx, "INSERT INTO test (name) VALUES ($1)", "codefly")
    require.NoError(t, err)

    var name string
    err = db.QueryRowContext(ctx, "SELECT name FROM test WHERE id = 1").Scan(&name)
    require.NoError(t, err)
    require.Equal(t, "codefly", name)
}
```

## Runtime Context

The SDK respects `CODEFLY__RUNTIME_CONTEXT` environment variable:

| Value | Network access | Description |
|---|---|---|
| `native` (default) | `localhost:PORT` | Process on host |
| `nix` | `localhost:PORT` | Process in Nix shell |
| `container` | `host.docker.internal:PORT` | Process in Docker |
| `free` | varies | No assumptions |

The correct network instance is selected automatically based on this context. You do not need to handle this in your test code.
