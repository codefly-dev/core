# CLI-agent compatibility

`codefly.services.agent.v1.AgentInformation.contract` is the CLI-agent wire
contract. Its protocol generation is independent of Core's Go module version,
the agent release, and the `v1` protobuf package namespace. Implementations can
compile the schema under `proto/codefly/services/agent/v1` in any language;
sharing Core's Go implementation is not a compatibility requirement.

## No static agent compatibility knowledge

Core and the CLI know their own supported protocols, not which named agent
releases are compatible. Compatibility is a runtime verdict on the actual
process's authenticated advertisement. There must be no agent-name exception,
minimum agent-release table, linked-Core comparison, or compiled fleet roster
in that decision. A binary built independently, in another language, or against
an older Core is accepted when it implements the required protocol. A newer
binary with an unsupported or missing declaration is rejected before work.

Artifact selection and compatibility are different. A user may select an
immutable artifact for reproducibility; that selection is never proof of
compatibility and is never rewritten merely because the host upgraded. Do not
replace a rejected selection with another release behind the user's back.
Automatic selection must use agent-owned declarations, not a host-maintained
list of named agents and approved versions. Ambiguity requires an explicit
selection, not a guessed default.

Changing Core or the CLI without changing the wire contract must not require
rebuilding, republishing, or repinning agents. Do not bump the protocol just
because a library release was cut. Real incompatible protocol changes require
explicit adoption, checked at runtime; optional capabilities are required only
by operations that use them. Generic runtime checks remain mandatory even for
artifacts that passed release qualification.

Review every compatibility change with an unknown agent identity, independently
versioned builds, missing and unsupported protocol declarations, absent required
capabilities, and unknown extra capabilities. Tests must show that identity and
release metadata cannot change the verdict. Framework build paths, native
product cleanup and source-to-agent mappings belong to their owning plugins,
not to compatibility enforcement in Core or the CLI.

Shared language/framework tooling can live in Core when consumers explicitly
invoke it. That does not authorize host-side agent selection, compatibility
rules, framework-specific runtime paths or product-specific recovery policy.

`startup_protocol_version` names the stdout handshake used to discover the gRPC
endpoint. It must match the host before lifecycle compatibility can be checked.
The manifest records both versions; the startup parser and contract checker
share one startup-version constant, tested against the release manifest.

Protocol **1** uses the existing authenticated agent discovery and
Builder/Runtime lifecycle RPCs. The host calls `GetAgentInformation` before
dispatching lifecycle operations. It accepts only its supported protocol
generation, then checks that the agent advertises every capability required by
the selected operation. Extra capabilities are ignored. A missing declaration
or version zero is undeclared, never evidence inferred from a Core version or
an acknowledgement header. Existing operation-specific advertisements such as
validation and build-cache support remain authoritative for those operations.

Core's `services.LoadAgent` rejects undeclared or incompatible protocol versions
before caching a connection, including for callers that bypass `services.Load`.
Connection and instance caches retain the admitted selection. A request for a
different agent or version under an occupied service key fails without stopping
the active process; its owner must call `services.ClearAgent` before replacing
it. Mutating the caller's resource does not relabel an already-running agent.
The direct SDK launcher performs the same live protocol check and requires its
Builder and Runtime capabilities before creating a service. Agent updates inspect
the candidate before changing a saved selection; a rejected candidate or failed
configuration write leaves the previous in-memory selection intact.
Callers use `Instance.RequireAgentCapabilities`
before dispatching operations that require optional features. Core does not
choose a CLI run's requirements. The CLI adoption, including replacing its
existing recovery check and publishing CLI compatibility notes, is tracked in
[codefly-dev/cli#747](https://github.com/codefly-dev/cli/issues/747). Until that
lands, this is a Core contract implementation, not a completed CLI rollout.

## Saving agent settings

Core writes and reads typed service settings through YAML semantics, including
inline fields and custom marshalers. Updates merge top-level keys into the
existing spec: explicit values replace old values, while omitted and extension
keys remain. A conversion failure leaves the spec unchanged. This does not
repair already-malformed saved declarations; their owner must correct them.

## Container recovery

`container-recovery-scope/v1` promises validation of the inherited process
marker, discovery's `codefly-container-recovery-scope` response header, and
ownership labels on containers created through Core's Docker runner. See
`runners/recoveryscope` and `runners/dockerrun` for the marker and label formats.
An implementation must provide all three behaviors before advertising it.

`agents.Serve` supplies its implementation's contract only when a handler
leaves the contract absent. An explicit declaration is authoritative, including
its protocol version and omitted capabilities. Plugins extending the shared
contract can start from `contract.Current()` and add their own capabilities.
The shared implementation advertises support even when this particular process
received no valid scope. Handwritten servers must declare their own contract
and implement the behavior; importing the generated types alone promises
nothing.

Before an operation that creates recoverable containers, the host calls
`Instance.RequireContainerRecoveryScope(expected)`, where `expected` is the
identity captured by that flow when it projected the scope. This first checks
capability support, then requires an exact acknowledgement of this run's
identity. Missing capability and wrong/missing acknowledgement are distinct
errors. Native operations that do not need recovery should not require this
capability. Advertising support never bypasses the ownership check.

## Native run state

An agent that runs a store as a host process keeps its state (a cluster, a data
file, a configuration) in a directory it owns under `runstate.Root()`,
`<user cache dir>/codefly/<store>/...`. No agent may infer the right to delete
that directory: a stop, a destroy, or having started the process is not one.

The right is stated by the run's caller. `Environment.disposable` is set by the
invocation that generated the run's naming scope (a disposable invocation: a
scope nothing can run again); an unscoped run, and a scope a caller named, is a
developer's data and is never disposable. `runners/runstate` is the one
mechanism every native store uses for it:

- **On Init**, `runstate.Claim(dir, runstate.For(workspacePath, environment))`
  records the run on the directory and the calling agent as its user, and
  `Hold.Track(pid)` adds every process the agent starts there that can outlive
  it (a detached server). A persistent claim on a directory is final. A server
  started through a native or nix `Proc` is identified from that handle
  (`proc.(runners.HostProcess).Process()`, the PID with its start identity),
  not by asking the server; only a server that forks away from the process the
  agent started needs its own report.
- **On Stop**, nothing: a service restarts inside a run, and finds its data.
  An agent that stops its server on Stop stops it through its own handle.
- **A server several agents of a run share** (one postmaster for every
  Postgres service of a run) is found and stopped through the same records,
  not through a list the store keeps beside them: `runstate.Tracked(dir)`
  returns the tracked processes still running, so a later agent attaches to
  the server an earlier one started and tracks it too; on Stop each agent
  calls `Hold.StopTracked(ctx, options)`, which stops the server only when no
  other live claim still tracks it, and keeps the claim. An agent that died
  uses nothing. The birth is checked before every signal, as below.
- **On Destroy**, `Hold.Release()` then `runstate.Collect(dir)`, which removes
  the directory only when it is disposable and nothing uses it any more.

A run that only stops its agents, or is killed, never reaches Destroy. The
caller covers both with `runstate.Sweep`: the CLI sweeps its own scope when a
disposable run ends, and `codefly clear` sweeps every ended disposable run in
its scope. A directory no agent claimed is never removed.

A persistent run's directory is removed by nobody but a person: every scope a
developer ran and stopped keeps one. `runstate.List` reports each recorded
directory with its run, whether anything still uses it and when a run last
claimed it, and `runstate.Discard` removes the one a person named, refusing a
directory in use or one no run is recorded on. `codefly clear` is their caller;
no run, agent or sweep is.

### Containers of a disposable run

The same fact decides the container runtime, and no agent decides it. A stop
keeps a container: the next run of the same scope reuses it by name, and the
data directory core mounts into it (`WithPersistentCacheMount`,
`<codefly home>/runtime-cache/<container name>/<key>`) is a developer's
database. A disposable run's scope is never run again, so the party that ended
the run removes what it left, once its agents have exited:
`dockerrun.RemoveDisposableRun(ctx, scope, run)`, with `run` as
`runstate.For` reads it and `scope` the run's own recovery scope. It removes
every container labelled with exactly that scope, running or stopped, the
anonymous volumes those containers created, and the runtime-cache directory of
each container that mounts from it. For a run that is not disposable it removes
nothing. A container bound to a session ledger, one another host labelled, and a
named volume are left.

When a run exits before normal teardown, the exact-scope and cross-scope
sweeps remove storage from an orphan carrying `codefly.disposable-storage=true`.
Core stamps this label when the CLI declares storage disposable for the
container's validated recovery scope. Older containers keep their storage under
recovery. Docker removes anonymous volumes, and Core checks the bind mount
against its own runtime-cache directory before removing it.

An agent needs no code for this: its `Stop` and `Destroy` stay as they are. It
needs its containers created through `dockerrun` (which labels them with the
scope the run projects), on a Core that has the label, and its data kept either
in a `WithPersistentCacheMount` directory or in an anonymous volume. Data an
agent keeps for a container anywhere else is not found.

A run belongs to the process that started it and ends with it, on both hops,
by the same birth identity as everything else here (`runstate.Birth`, watched
with `Birth.Gone`, which never signals anything):

- **The caller that starts a run for itself** (the SDK starting a dependency
  stack for a test) declares itself in the run's environment
  (`runstate.OwnedBy`, `CODEFLY_RUN_OWNER`). The CLI reads it
  (`runstate.Owner`) and stops the run in order once the owner is
  gone, as if it had been asked to: a test binary that timed out or was killed
  calls nothing. A stack kept running has no owner.
- **An agent's owner is the run that launched it.** `agents.Serve` watches the
  birth of its launcher (`runstate.Launcher`) and, once it is gone, does what
  it does on SIGTERM (the Runtime's `Stop`, then exit), because a killed run
  signals nobody. It then calls `runstate.AbandonClaimed`, which ends what is
  left of that run in the directories the agent claimed exactly as
  `StopAbandoned` and `Collect` below decide it: a disposable directory's
  tracked servers are stopped and the directory removed; a persistent
  directory, and whatever the agent's own `Stop` left running in it, is left
  as it is for the same run to come back to. An agent needs no code for this
  beyond `Claim` and `Track`; it needs to be built on a Core that has it.

An agent built on an older Core does not notice, and a killed run then leaves
its servers running: `kill -9` of the CLI reparents
its agents and what they started, and a directory is in use for as long as a
tracked server runs. Stopping those is the same mechanism, and the caller opts
in: `runstate.StopAbandoned(ctx, dir, runstate.StopOptions{})` for one
directory (then `Collect`), or `SweepOptions.StopAbandoned` for a sweep, which
stops and then collects. An agent does it on Init for its own store, so the
next run cleans up after a killed one; `codefly clear` does it for its scope.
No agent keeps records of its own for this.

It acts only on a directory every claiming run declared disposable and whose
agents' runs are all gone (an agent that died inside a run that goes on left
that run's server, not an abandoned one), and only on the processes recorded with
`Hold.Track`: each is sent `StopOptions.Signal` (SIGTERM unless the store's
orderly shutdown is another signal), given `StopOptions.Grace` (ten seconds by
default), then killed. The recorded birth is checked before every signal (boot
and start identity, `runners/base.InspectProcess` and `SignalProcess`), so a
PID that was reused is never signalled. A persistent directory's server, a
directory with a live claim or an unreadable record, and a process nobody
tracked are left as they are. A `DryRun` sweep stops nothing and names what it
would stop (`Swept.Stopped`). An agent that serializes its directories with a
lock of its own takes that lock around `StopAbandoned` and `Collect`, as it
does around `Collect` today.

## Evolution and releases

### Local runtime image handoff

`InitRequest.runtime_image` (field 10) carries one container image reference,
supplied by the CLI after it builds the agent's recipe for a local run needing
a container runtime. The reference is a name with an explicit non-`latest` tag
or a `sha256` digest. It is invocation data, not image bytes, a recipe, registry
credentials or a deployed artifact selection. A scalar string is sufficient;
omitted and empty both mean no supplied image. The agent emits the recipe and
the CLI executes buildx; Init does not acquire a build responsibility.

An adopting agent may use the supplied image when the local manifest names
none. A nonempty manifest image retains precedence and must validate; a valid
request must not hide an invalid manifest. Image validation remains the agent's
responsibility: refuse malformed references, implicit `latest` (a name with
neither tag nor digest), explicit `latest` even beside a digest, and any
non-`sha256` digest. If neither source supplies an image, the existing local
missing-image refusal remains. Core's shared server transports the value
without parsing or selecting images; an agent that adopts the handoff invokes
the rules itself, and `runners/dockerrun` offers them so adopters cannot drift:
`SelectRuntimeImage` (precedence) and `ParseRuntimeImage` (refusals). They live
there and not in `resources`, which every SDK consumer links and which must
stay free of container-runtime libraries. Every deployed path leaves this field empty and retains the agent's
existing image resolution; absence is not permission to guess or build an image.

An agent that starts the service itself from that image, rather than running
tools inside it, creates the container with `dockerrun.NewServiceImageEnvironment`:

- **Local only for the run's own build.** The supplied image must already be in
  the engine and is never pulled; a manifest image is the author's registry
  choice and is pulled when absent.
- **Named and bound.** The container is named in an image role
  (`codefly-image.<name>`) and labelled with its `module/service`. Adoption and
  `ShutdownServiceImageContainer` both check that label and the caller's
  recovery scope, so another service's container, or another checkout's, is
  refused and left alone.
- **Deployed posture.** Read-only root filesystem, writable `/tmp`, every
  capability dropped, no privilege escalation, as a rendered deployment runs the
  same image. CPU and memory limits are each agent's rendered values and are not
  applied.
- **Supervised as a process.** `Wait` and `IsRunning` speak for the container's
  own process, so its exit revokes the agent's started status.

A container an environment only found by name and was refused is never held by
it: `Stop` and `Shutdown` after a failed `Init` remove nothing.

`runtime-init-image/v1` names this optional behavior. The CLI requires it on
the live `AgentContract` through the existing capability check when relying on
the handoff. An agent advertises it only after implementing selection and
refusals; linking generated bindings or Core's shared server does not advertise
adoption. The release manifest records the operation contract while wire
protocol 1, startup protocol 1 and shared server capabilities remain unchanged.

This is the Core transport for
[core#748](https://github.com/codefly-dev/core/issues/748), not a completed local
run: the build-to-Init producer is
[cli#932](https://github.com/codefly-dev/cli/issues/932), and consumer selection
and refusal tests belong to the consuming agents.
Those implementations and a combined boot must qualify the downstream rollout.

### Deployment composition provenance

`DeploymentRequest.composition_provenance` carries every member of the CLI's
one loaded, resolved composition, including transitive imports under their
**composed names**. Each member carries its declared role (`module` or
`solution`) and the name of its owning workspace, preserved through imports.
The CLI fills this from the same composition its own dependency judge uses.

The shared builder converts supplied membership to `resources.Provenance` and
passes it to `ResolveDependencyNetworkMappings`, which already takes that
interface. It uses the existing edge and endpoint verdicts. Request provenance
wins whenever present: the agent neither loads nor merges a repository's dev
workspace into it. An empty supplied composition still has presence; missing
edge members, duplicate names, empty names or owners, and unspecified or unknown
roles refuse as `ErrUnjudgedProvenance`, never trigger another source.

Only an absent field falls back to `FindWorkspaceUpFrom` at the service's
physical location. That older-CLI behavior is correct **only for a checkout
inside the rendering composition**. It does not fix pinned module caches,
composed renames or imports for an older CLI. No discovered workspace still
means unjudged dependency addresses.

This is stricter as well as correct: a solution's direct route to a module
endpoint returns `ErrSolutionReachesThroughHost`, even when its repo's dev
workspace treats it as a module and would admit the edge. The request preserves
the role needed for that refusal and the owning workspaces in its diagnostic.

`deployment-composition-provenance/v1` names this optional operation contract.
The CLI requires the live `AgentContract` capability when relying on the
handoff. Agents advertise it only when their deployment path implements these
semantics; the shared server does not automatically advertise adoption.
Wire protocol 1 and startup protocol 1 are unchanged. No version roster or
fleet repin substitutes for live adoption.

A design proposal preceded the proto edit for
[core#751](https://github.com/codefly-dev/core/issues/751).
The CLI producer is sequenced after Core in
[cli#937](https://github.com/codefly-dev/cli/issues/937). Core tests do
not qualify that handoff, downstream agent adoption, or a staging render.

### The artifact a runtime started

`StartStatus.started_artifact` (field 5) names what the agent actually ran:
`executable`, the absolute path of the program it started, and `sources`, the
absolute paths of the files that program was handed. A compiled runtime starts
the service's own build, so the executable alone identifies it and `sources` is
empty. An interpreted runtime starts an interpreter or a launcher, which
identifies nothing about the service: there the entrypoint, the modules it
loads and the lock file pinning its dependencies are the build, and the agent
names them. Every entry is a regular file — a consumer never decides for the
agent what a directory's closure contains.

A runtime reports it with `RuntimeWrapper.ReportStartedArtifact` before
`StartResponse`, which stamps it on the StartStatus that Start and every later
Information carry — and **consumes** it, the way it clears the health report
beside it. A report describes one process, so it applies to one start: an
agent that reports at its first start and not at its restart reports nothing
for the restart, rather than having the previous process's answer approved for
the one now running. Consumers read it through `services.StartedArtifact`,
which separates "the agent reported one" from "the agent reports none" — an
artifact naming no executable is the latter.

This exists because a consumer that pins the build a running process is at
otherwise has to guess one: the CLI's native run derived every workload's
build from the Go agents' `.cache/native/main`, so a service on any other
agent was never delivered ([cli#989](https://github.com/codefly-dev/cli/issues/989)).
The answer is the agent's to give. A consumer that needs an artifact and is
reported none MUST refuse, naming the agent; there is no path it may derive
instead.

A Go runtime does not reconstruct that path. `GoRunnerEnvironment.HostExecutable`
returns the executable of the last successful `BuildBinary` as the host sees it,
which is the file `Runner()` runs, and reports `false` where there is no such
file to name: before a build succeeds — the state `Runner()` itself refuses from
— and for a Docker companion, whose executable exists only inside that
container. It is absolute, because `BuildBinary` records the target absolute
when it writes it, resolved against the directory the build process ran in; a
relative runner directory or cache location would otherwise leave a path that
this contract forbids and that `exec.LookPath` resolves somewhere else again.
The runner owns that answer because it owns the name and the backend's layout;
an agent deriving them again drifts into reporting a file that is not there,
which a consumer digests rather than refuses.

`runtime-started-artifact/v1` names this optional operation contract. It is
host support here: a runtime advertises it in its own capabilities only once
it calls `ReportStartedArtifact`, and the shared contract never advertises it
for every agent built on this Core — that would be the false promise a
consumer then trusts. Wire protocol 1 and startup protocol 1 are unchanged.
Core tests do not qualify any agent's adoption.

A Go runtime built on `runners/golang` names its executable with
`GoRunnerEnvironment.Executable()`: the absolute path of the last successful
`BuildBinary`, the one `Runner` starts, empty with an error before a build and
again after a failed one. It reports `StartedArtifact{Executable: path}` with
no sources, since the executable is the build; it never derives the path from
the cache directory's layout.

### The runtime contexts a plugin can run in

`AgentInformation.supported_backends` is the plugin's own answer to "how can I
run on this host": `LOCAL`, `NIX` and `DOCKER`, in the plugin's preference
order, already filtered to what the machine has (`runners/base.BackendSupport`).
`services.PlanRuntimeContexts` reconciles a run's requested runtime context
against it, for every service, **before anything boots**.

A requested context is a preference, not an assertion every service of a graph
can honour. A plugin that *is* its runtime image — a LibreOffice engine, not a
compiled binary the host can run — declares `DOCKER` alone, and under
`--runtime-context native` it runs as a container. The alternative, which this replaces, was the plugin refusing at
its own Init with an error about an image field the user never set, and taking
the whole run down with it ([core#820](https://github.com/codefly-dev/core/issues/820)).

Not every substitution costs the same, so the decision says which one happened.
Moving *into* a container is safe — the image brings its own engine. Giving one
*up* is not: a stateful service then pairs on-disk state with whatever engine
version the host-native backend brings, and a data directory written by a
postgres 16 image, read by a nix postgres 17, fails later and opaquely.
`RuntimeContextDecision.LeavesContainerImage` marks exactly that hop, so a run
reports it apart from the substitutions that cost nothing but isolation. It
marks what is visible here and no more: a plugin whose `supported_backends`
omits `DOCKER` because the docker CLI is absent is indistinguishable from one
that ships no image, so a `free` run on such a host is not flagged.

`RuntimeContextDecision.Cause` separates whose fact caused a substitution. The
plugin's declaration is one input; the host's own state — a Docker engine that
is installed but not running — is another, and it arrives as
`RuntimeContextRequest.Unavailable`, never subtracted from `Backends`. Core
reconciles a declaration and probes nothing, so a host fact that is folded into
the declaration becomes indistinguishable from it, and every diagnostic
downstream then tells the user to fix the plugin when the remedy was to start a
daemon. `SubstitutionUnavailable` and `SubstitutionUndeclared` are that
distinction.

A non-empty declaration is read as complete whether or not the plugin advertises
anything: a list naming only `DOCKER` is already evidence that there is no
native path. An **empty** one is the ambiguous case — an older plugin that never
filled the field and a plugin that can run nowhere on this host are the same
empty repeated field on the wire. `runtime-backend-declaration/v1` names which:
a plugin advertising it owns the completeness of `supported_backends`, so an
empty declaration is the plugin's own verdict that nothing here can run it.
Without it, an empty declaration is unjudged and the request passes through,
which is what it did before plugins declared backends at all. A plugin whose
`BackendSupport` is only partly declared must not advertise it;
`services.Advertisement.BackendsComplete` is the agent-side opt-in, and the
shared contract never advertises it for every plugin built on this Core.

Every service left with no usable backend is refused together, in one
`services.NoRuntimeBackendError`, before anything boots. It carries the refusals
as data rather than only as prose, because the remedy belongs to whoever owns
the fact that caused each one: a refusal whose `Unavailable` is empty is the
plugin's own verdict and nothing a user can act on, while one naming backends is
the host's report, and the host reaches these through `errors.As` to print what
it alone knows — which endpoint was unreachable, and how to start it — beside
them. `errors.Is` against `services.ErrNoRuntimeBackend` is the cheap check for
a caller that needs none of that.

This is the Core half: the host contract and its reconciliation. The CLI's run
resolves only the `free` hint today and honours an explicit context untouched,
so the substitution and the up-front refusal reach a user only once
`pkg/orchestration` plans through this. Core tests do not qualify that adoption
or any plugin's.

### Compatibility reporting

- Incompatible lifecycle semantics increment `protocol_version`. Both peers
  must explicitly adopt that generation; there is no implicit downgrade.
- Additive optional behavior gets a stable, versioned capability identifier.
  Changing its meaning requires a new identifier. Require it only for the
  operation that needs it.
- Core changes outside this contract leave its generation and capabilities
  unchanged. An unchanged contract requires no agent rebuild solely because
  Core changed.

`agents/contract/contract.json` is the JSON release manifest. Its
`protocolVersion`, `startupProtocolVersion` and `capabilities` fields supply
the shared server's `AgentContract` advertisement. `operationContracts` records
host-supported optional operation contracts, not capabilities automatically
advertised by executors. `artifact-execution/v1` must be truthfully advertised
on the live Builder `BuildCapabilities` or Solution `GetSolutionInformation`
probe before selection-bound operations. A successful response must acknowledge
the exact request identity and every named output digest and relative file path.
Embedding a newer Core server does not implement or advertise this behavior.
`codefly.dev/docker-build-recipe/v1` is the one recipe contract, and every plan
states it. Its digest always covers the inventory scope, each recipe's explicit
context root (see
[build recipe context selection](build-cache.md#cli-executor-selection)), its
declared Go module downloads (`DockerBuildRecipe.go_module_downloads`) and its
declared git source downloads (`DockerBuildRecipe.git_source_downloads`),
declared or not. A host fetches each declared module graph before any image
build and supplies it as the named proxy build context, fetches each declared
commit into a bare mirror at `services.GitSourceMirrorPath(repository)`, under
`services.GitSourceMirrorRef(commit)`, and supplies the mirrors as the named
build context, and refuses a declaration it did not fetch. A plan stating any
other contract is refused by name. A plan in an earlier format is refused for
what it carries, whatever contract it states: one declaring no inventory
scope, or one whose digest is the one an earlier format computed, which is
reported as that rather than as a digest mismatch. The plan, not the agent
identity or Core pin, prevents a host from silently building the wrong tree.

A build or local runtime can prepare these mirrors with `runners/gitsource`.
Create one prefetch for consumers with the same source access. Fetch the
locked Git revisions on the host, expose the resulting directory read-only to
the consumer, and close the prefetch after the last reader exits. Each Git
process inherits the host's credential helper. The consumer receives the
verified Git objects and refs.

`runtime-backend-declaration/v1` is explicitly advertised by plugins that own
the completeness of their `supported_backends`, as above.
`runtime-init-dependency-mappings/v1` is explicitly advertised by runtimes that
consume `InitRequest.dependencies_network_mappings` before executing a test
whose target is never started. These are the dependencies' accepted addresses,
not a fresh deterministic allocation. Hosts send them after dependency Init;
runtimes must reject a dependency-backed test with missing addresses rather than
reconstructing another invocation's endpoints. Ordinary Start still carries
dependency mappings. Merely linking this schema does not advertise adoption.
See [composition selections](composition-selections.md#artifact-execution).
The version-tag workflow attaches it to the GitHub release and compares it
with the latest reachable stable release tag. Release notes explicitly report
introduction, unchanged compatibility, protocol changes, or capability changes.
Startup changes also require compatible agents and are reported separately.
Publication resumes an existing draft after interruption and verifies the
uploaded manifest before publishing. Retrying a published release verifies its
manifest without replacing it; a missing or different artifact is an error.
Keep the manifest, schema, implementation, and this document together when
changing the contract. CLI releases must additionally state their required
capabilities; a Core server advertisement cannot determine CLI run policy.

The first rollout requires agents to declare protocol 1. Previously published
agents without a declaration are rejected during discovery, including native
agents. They need a one-time adoption, not ongoing rebuilds for every Core
release. Source adoption and official artifact publication are separate from
qualification of the published agent in a consuming workflow.

For release qualification, use `codefly agent install` to populate an isolated
`CODEFLY_HOME` with the official selections in the rollout inventory, then run:

```sh
GOWORK=off CODEFLY_HOME=/path/to/qualification-cache go test ./services \
  -tags=published_agents_required -run TestPublishedAgentsDeclareRuntimeContract -count=1 -v
```

This checks every selected executable in that cache through authenticated live
admission. Record download failures separately: an absent artifact is not a
passing qualification. The inventory is release evidence, never a runtime roster.

## Artifact identities and installation

Publisher, name and version are individual path components. Each starts with an
ASCII letter or digit and contains only letters, digits, `.`, `_`, `+` or `-`.
This is a syntax constraint, not an identity or compatibility roster. Explicit
release labels and semantic versions with prerelease/build metadata are valid;
empty versions and path/URL delimiters are rejected. Parsing, protobuf conversion,
cache path construction and GitHub release lookup enforce the same rule,
including for directly constructed resource values.
Names and versions cannot contain `__`, the cache filename separator. This
rejects both interpretations of previously colliding cache entries rather than
trusting their contents. Single underscores remain valid in names and release
labels. Existing unambiguous cache paths are unchanged.

GitHub agent downloads take their credential from the host's
`manager.ReleaseTokenSource`, installed with `manager.UseReleaseTokenSource`
(`manager.ReleaseToken` answers what the loader would use now).
The default is `GITHUB_TOKEN`, then `GH_TOKEN` — the credential a CI runner or
hosted build has — and `manager.GitHubReleaseToken` exposes exactly that
selection to consumers verifying installability on such hosts. A host with
credentials of its own (the CLI reads a developer's `gh` login) installs a
source that keeps the environment first; core itself never runs `gh`. A source
answers the sources it tried when it finds none, and the refusal of a 404 names
them; with a token it answers where the token came from, and a 401, 403 or 404
on that token names the source (`GITHUB_TOKEN`, `GH_TOKEN`, or the host
source's own name, stripped of control characters and with the token redacted),
never the token. Both anonymous and
authenticated acquisition resolve the exact published tag and asset through the
GitHub API. The credential is sent over https to exactly `api.github.com` and
nowhere else: a release lookup that follows a redirect to plain http or any
other host sends it without, and a refusal from such a host is reported as that
host's, not the credential's. The bounded download client follows asset
redirects without API credentials.
Draft releases, duplicate assets and an asset URL that disagrees with the loader
selection are refused. An unauthenticated 404 can mean a missing
release/platform asset or a private release; supply a token with repository
access for the latter. Services do not need that download credential.

Before extraction, downloads compare the archive's SHA-256 with its producer's
published `*checksums.txt` entry, or GitHub's asset digest when no checksum file
exists. Missing entries, malformed or duplicate checksum entries, lookup/read
failures and digest mismatches are errors. A release confirmed to offer neither
digest remains installable with an explicit unverified warning for historical
releases. Checksums provide an integrity comparison, not signed provenance.
`manager.FetchReleaseAsset` exposes the same archive and expected digest to
consumers; `OpenReleaseAsset` retains its reader/size API. Existing local and OCI
cache selection and live admission rules are unchanged.

Agent downloads finish extraction before publishing a binary. Publication copies
into a temporary file beside the destination, sets permissions, flushes and closes
the file, then renames it atomically. Concurrent readers retain the old complete
binary or open the new complete binary. An interrupted transfer or failed staging
copy does not truncate an active installation. Installation does not establish
protocol compatibility: authenticated live admission remains required before
lifecycle operations.

Running service connections bind both the explicit selection and the SHA-256
digest of the executable admitted at startup. Reusing Agent, Builder, Runtime,
Code, or Instance clients rechecks current executable content, including local
symlink targets. Installing different bytes at the same version returns an
error without killing the running agent. The flow owner must explicitly clear
that service before admitting the replacement. Identical bytes remain reusable
after atomic reinstallation. Startup also rejects a concurrently replaced
executable before publishing the connection. These checks do not establish
publisher authority or qualify a rebuilt runtime output.

## Environment image selection

`base-image-bindings/v1` is an optional builder operation: the running agent
advertises its loaded service's image roles and recipe variants, validates
selected immutable bindings and renders them into its recipe. See
[environment image bindings](build-image-bindings.md). Callers selecting this
policy require the live advertisement; unconfigured builds remain unchanged.
