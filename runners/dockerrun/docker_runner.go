package dockerrun

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"

	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/runners/base"
	"github.com/codefly-dev/core/runners/recoveryscope"
	"github.com/codefly-dev/core/shared"
	"github.com/codefly-dev/gortk"
	"github.com/google/uuid"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/codefly-dev/core/wool"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

type DockerEnvironment struct {
	client *client.Client
	image  *resources.DockerImage
	name   string

	// platform pins the OS/arch a foreign-architecture image is pulled and run
	// as. It is nil for the common case (host-native image); it is set only
	// when the image is not published for the host architecture but can run
	// under emulation — see resolveImagePlatform.
	platform *ocispec.Platform

	localDir   string
	workingDir string

	cmd        []string
	entrypoint []string
	pause      bool
	// user, when set, runs the container (and its execs) as this UID[:GID].
	// Used to make files a container writes to a bind mount owned by the
	// invoking host user rather than root — see WithUser.
	user string

	// mu guards envs / portMappings / mounts which may be mutated via
	// WithEnvironmentVariables / WithPortMapping / WithMount while another
	// goroutine is reading them during container creation. The leak review
	// flagged the append-without-lock pattern.
	mu           sync.Mutex
	mounts       []mount.Mount
	envs         []*resources.EnvironmentVariable
	portMappings []*DockerPortMapping
	peerGateways map[uint16]netip.Addr
	dockerSocket bool
	publicPorts  bool
	// deployedPosture runs the container the way a rendered deployment runs a
	// service image: a read-only root filesystem with a writable /tmp, every
	// capability dropped and no privilege escalation. It is for a container
	// that IS the service (NewServiceImageEnvironment); toolchain and
	// companion containers write to their own filesystem by design. CPU and
	// memory limits are not part of it: those are each agent's rendered
	// values, overridden per environment, and core does not know them.
	deployedPosture bool

	instance *DockerContainerInstance
	out      io.Writer
	logMu    sync.Mutex
	reader   io.ReadCloser
	// logSince is set immediately before a container start so the first
	// follower includes startup output without replaying logs from an older
	// incarnation of a reused container.
	logSince      time.Time
	logGeneration uint64
	logAttaching  bool
	logResetting  bool
	logClosing    bool
	// forwarderWG tracks the follow-mode log-forwarding goroutine spawned by
	// GetLogs. Shutdown waits on it before closing the reader so the goroutine
	// can't race a concurrent Close (and so we don't leak it + the hijacked
	// ContainerLogs connection on every GetLogs re-invocation).
	forwarderWG sync.WaitGroup

	running bool

	// ephemeral marks this single environment's container for sweep-reaping
	// even while running (like the process-global EphemeralContainers, but
	// per-env). Used by stateless infra (e.g. vault dev-mode) that gains
	// nothing from keep-alive reuse and should not be preserved as an orphan.
	ephemeral bool
	// invocation binds every container this environment creates to one
	// session-ledger invocation, so a later recovery pass can prove ownership
	// from Docker's own state rather than from a name or an owner PID.
	invocation string
	// Recovery ownership is fixed on first use. A later flow changing the
	// process marker must not redirect this environment's lookup or shutdown.
	recoveryScope *ContainerRecoveryScope
	// serviceIdentity is a module/service snapshot, frozen with recoveryScope.
	serviceIdentity string
	// carriers are the container's file-delivered configuration values,
	// copied into it between create and start (copyCarriers).
	carriers []resources.FileCarrier
}

var _ base.RunnerEnvironment = &DockerEnvironment{}

// WithEphemeral marks this environment's container as ephemeral, so the startup
// sweep reaps it even when still running with a dead owner (no keep-alive reuse).
// For infra with no persistent state to preserve across runs.
func (docker *DockerEnvironment) WithEphemeral() *DockerEnvironment {
	docker.ephemeral = true
	return docker
}

// WithInvocation binds containers created by this environment to a
// session-ledger invocation id. Recovery claims a container only when this
// label matches the invocation recorded in the ledger, so neither a reused
// container name nor a recycled owner PID can pass as ownership.
func (docker *DockerEnvironment) WithInvocation(invocation string) *DockerEnvironment {
	docker.invocation = invocation
	return docker
}

// NewDockerEnvironment creates a new docker environment.
//
// If GetImageIfNotPresent fails, the docker client is closed before
// returning the error so the caller doesn't have to know about the
// half-constructed env (and isn't expected to call Shutdown on a
// nil return). Same defensive close in NewDockerHeadlessEnvironment.
func NewDockerEnvironment(ctx context.Context, image *resources.DockerImage, dir, name string) (*DockerEnvironment, error) {
	w := wool.Get(ctx).In("NewDockerEnvironment")
	cli, host, err := newDockerClient()
	if err != nil {
		return nil, w.Wrapf(err, "cannot create docker client")
	}
	// Preflight: client.New succeeds even when the daemon is
	// down — failures surface later as cryptic "EOF" or "connect:
	// connection refused" buried inside an unrelated wrap. Ping now
	// so the message is loud and actionable.
	if pingErr := pingDockerClient(ctx, cli); pingErr != nil {
		_ = cli.Close()
		return nil, w.NewError("docker daemon at %s (from %s) not reachable (%v) — is Docker Desktop / dockerd running? Try `docker info` to confirm", host.Host, host.Source, pingErr)
	}

	env := &DockerEnvironment{
		client:     cli,
		out:        w,
		image:      image,
		name:       ContainerName(name),
		workingDir: dir,
	}

	env.WithDir(dir)
	if err := env.GetImageIfNotPresent(ctx, image); err != nil {
		_ = cli.Close()
		return nil, w.Wrapf(err, "cannot get image")
	}

	return env, nil
}

// NewDockerHeadlessEnvironment creates a new docker runner
func NewDockerHeadlessEnvironment(ctx context.Context, image *resources.DockerImage, name string) (*DockerEnvironment, error) {
	w := wool.Get(ctx).In("NewDockerRunner")
	cli, host, err := newDockerClient()
	if err != nil {
		return nil, w.Wrapf(err, "cannot create docker client")
	}
	// Preflight: client.New succeeds even when the daemon is
	// down — failures surface later as cryptic "EOF" or "connect:
	// connection refused" buried inside an unrelated wrap. Ping now
	// so the message is loud and actionable.
	if pingErr := pingDockerClient(ctx, cli); pingErr != nil {
		_ = cli.Close()
		return nil, w.NewError("docker daemon at %s (from %s) not reachable (%v) — is Docker Desktop / dockerd running? Try `docker info` to confirm", host.Host, host.Source, pingErr)
	}
	env := &DockerEnvironment{
		client: cli,
		out:    w,
		image:  image,
		name:   ContainerName(name),
	}
	// Pull the image if needed
	if err = env.GetImageIfNotPresent(ctx, image); err != nil {
		_ = cli.Close()
		return nil, w.Wrapf(err, "cannot get image")
	}
	return env, nil
}

func (docker *DockerEnvironment) Init(ctx context.Context) error {
	return docker.GetContainer(ctx)
}

func (docker *DockerEnvironment) GetContainer(ctx context.Context) error {
	w := wool.Get(ctx).In("Docker.GetContainer")

	containerConfig, hostConfig, err := docker.desiredContainerConfigs(ctx)
	if err != nil {
		return w.Wrapf(err, "cannot prepare container configuration")
	}

	exists, err := docker.IsContainerPresent(ctx)
	if err != nil {
		return w.Wrapf(err, "cannot check if container is present")
	}
	owned := !exists
	defer func() {
		if !owned {
			return
		}
		logContext := context.Background()
		err := docker.GetLogs(logContext)
		if err != nil {
			w.Error("cannot get logs", wool.ErrField(err))
		}
	}()

	if exists {
		// Finding a container by name is not acquiring it. Until the checks
		// below admit it, this environment holds nothing: a refusal must leave
		// Stop and Shutdown with no ID to act on, or declining to adopt
		// another owner's container would end with removing it.
		discovered := docker.instance.ID
		docker.instance = nil
		inspect, inspectErr := inspectContainer(ctx, docker.client, discovered)
		if inspectErr != nil {
			return w.Wrapf(inspectErr, "cannot inspect existing container")
		}
		if ownershipErr := validateContainerRecoveryReuse(inspect.Config, containerConfig); ownershipErr != nil {
			return w.Wrapf(ownershipErr, "cannot reuse container %s; recover its owner explicitly before retrying", discovered)
		}
		if ownershipErr := validateContainerServiceReuse(inspect.Config.Labels, containerConfig.Labels[LabelCodeflyService]); ownershipErr != nil {
			return w.Wrapf(ownershipErr, "cannot reuse container %s", discovered)
		}
		docker.instance = &DockerContainerInstance{ID: discovered}
		owned = true
		actualFingerprint := ""
		if inspect.Config != nil && inspect.Config.Labels != nil {
			actualFingerprint = inspect.Config.Labels[LabelCodeflyConfig]
		}
		expectedFingerprint := containerConfig.Labels[LabelCodeflyConfig]
		if actualFingerprint != expectedFingerprint {
			w.Info("recreating container because runtime configuration changed",
				wool.Field("container", docker.name))
			if _, removeErr := docker.client.ContainerRemove(ctx, docker.instance.ID, client.ContainerRemoveOptions{Force: true}); removeErr != nil {
				return w.Wrapf(removeErr, "cannot remove container with stale runtime configuration")
			}
			docker.instance = nil
			return docker.createAndStartContainer(ctx, containerConfig, hostConfig)
		}
		return docker.ensureContainerRunning(ctx)
	}

	return docker.createAndStartContainer(ctx, containerConfig, hostConfig)
}

func (docker *DockerEnvironment) ensureContainerRunning(ctx context.Context) error {
	w := wool.Get(ctx).In("Docker.ensureContainerRunning")

	inspect, err := inspectContainer(ctx, docker.client, docker.instance.ID)
	if err != nil {
		return w.Wrapf(err, "cannot inspect container")
	}

	if inspect.State.Running {
		docker.logMu.Lock()
		if docker.logSince.IsZero() {
			docker.logSince = time.Now().UTC()
		}
		docker.logMu.Unlock()
		docker.running = true
		return nil
	}

	w.Debug("container found but not running: starting it again")
	if err := docker.startContainer(ctx, docker.instance.ID); err != nil {
		return w.Wrapf(err, "cannot start container")
	}

	docker.running = true
	return nil
}

func generateDockerCreateCommand(containerConfig *container.Config, hostConfig *container.HostConfig, containerName string) string {
	var cmd []string
	cmd = append(cmd, "docker", "create")

	// Add environment variables
	for _, env := range containerConfig.Env {
		cmd = append(cmd, "--env", env)
	}

	// Add working directory
	if containerConfig.WorkingDir != "" {
		cmd = append(cmd, "--workdir", containerConfig.WorkingDir)
	}

	// Add exposed ports
	for port := range containerConfig.ExposedPorts {
		cmd = append(cmd, "--expose", port.String())
	}

	// Add mounts
	for _, mount := range hostConfig.Mounts {
		spec := fmt.Sprintf("type=%s,source=%s,target=%s", mount.Type, mount.Source, mount.Target)
		if mount.ReadOnly {
			spec += ",readonly"
		}
		cmd = append(cmd, "--mount", spec)
	}

	// Add port bindings
	for port, bindings := range hostConfig.PortBindings {
		for _, binding := range bindings {
			host := binding.HostPort
			if binding.HostIP.IsValid() {
				host = binding.HostIP.String() + ":" + host
			}
			cmd = append(cmd, "--publish", fmt.Sprintf("%s:%s", host, port.Port()))
		}
	}

	// Add command
	if len(containerConfig.Cmd) > 0 {
		cmd = append(cmd, containerConfig.Cmd...)
	}

	// Add container name
	if containerName != "" {
		cmd = append(cmd, "--name", containerName)
	}

	// Add image
	cmd = append(cmd, containerConfig.Image)

	return strings.Join(cmd, " ")
}

func redactedContainerConfig(config *container.Config) *container.Config {
	if config == nil {
		return nil
	}
	redacted := *config
	redacted.Env = make([]string, len(config.Env))
	for i, assignment := range config.Env {
		key, _, found := strings.Cut(assignment, "=")
		if found && resources.IsSensitiveKey(key) {
			redacted.Env[i] = key + "=****"
		} else {
			redacted.Env[i] = assignment
		}
	}
	if len(config.Cmd) > 0 {
		redacted.Cmd = append(config.Cmd[:0:0], config.Cmd...)
		for i := 1; i < len(redacted.Cmd); i++ {
			redacted.Cmd[i] = "<redacted>"
		}
	}
	return &redacted
}

func (docker *DockerEnvironment) createAndStartContainer(
	ctx context.Context,
	containerConfig *container.Config,
	hostConfig *container.HostConfig,
) error {
	w := wool.Get(ctx).In("Docker.createAndStartContainer")

	logConfig := redactedContainerConfig(containerConfig)

	w.Debug("create container config",
		wool.Field("CLI equivalent", generateDockerCreateCommand(logConfig, hostConfig, docker.name)),
		wool.Field("container", logConfig),
		wool.Field("host", hostConfig),
	)

	resp, err := docker.client.ContainerCreate(ctx, client.ContainerCreateOptions{Config: containerConfig, HostConfig: hostConfig, Platform: docker.platform, Name: docker.name})
	if err != nil {
		return w.Wrapf(err, "cannot create container")
	}

	docker.instance = &DockerContainerInstance{ID: resp.ID}
	w.Debug("created container", wool.Field("id", resp.ID))

	// A value delivered by file is in place before the process starts.
	err = docker.copyCarriers(ctx, resp.ID)
	if err == nil {
		err = docker.startContainer(ctx, resp.ID)
	}
	if err != nil {
		// Clean up the created-but-unstartable container — otherwise it
		// accumulates under the workspace name and blocks the next run
		// from creating its own container with the same name. Use a fresh
		// bounded ctx in case the caller's is already cancelled.
		rmCtx, rmCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer rmCancel()
		if _, rmErr := docker.client.ContainerRemove(rmCtx, resp.ID, client.ContainerRemoveOptions{Force: true}); rmErr != nil && !errdefs.IsNotFound(rmErr) {
			w.Warn("cannot remove container after failed start",
				wool.Field("id", resp.ID), wool.ErrField(rmErr))
			// Keep the acquired ID so Shutdown can retry this generation's
			// cleanup without looking up a possible successor by name.
		} else {
			docker.instance = nil
		}
		if hint := emulationFailureHint(docker.platform); hint != "" {
			return w.Wrapf(err, "cannot start container (%s)", hint)
		}
		return w.Wrapf(err, "cannot start container")
	}

	docker.running = true
	return nil
}

// desiredContainerConfigs constructs the complete Docker declaration and tags
// it with a non-reversible fingerprint. Named containers may survive an agent
// restart so they can be reused, but reusing one whose image, environment,
// mounts, command, or ports changed is incorrect. The fingerprint lets
// GetContainer distinguish a reusable container from stale runtime state
// without storing secret environment values in Docker labels.
func (docker *DockerEnvironment) desiredContainerConfigs(ctx context.Context) (*container.Config, *container.HostConfig, error) {
	scope, err := docker.containerRecoveryScope()
	if err != nil {
		return nil, nil, err
	}
	containerConfig := docker.createContainerConfig(ctx)
	scope.labelContainer(containerConfig.Labels)
	hostConfig := docker.createHostConfig(ctx)
	if err = docker.deliverCarriers(containerConfig, hostConfig); err != nil {
		return nil, nil, err
	}
	fingerprint, err := containerConfigFingerprint(containerConfig, hostConfig)
	if err != nil {
		return nil, nil, err
	}
	if containerConfig.Labels == nil {
		containerConfig.Labels = make(map[string]string)
	}
	containerConfig.Labels[LabelCodeflyConfig] = fingerprint
	return containerConfig, hostConfig, nil
}

func (docker *DockerEnvironment) containerRecoveryScope() (ContainerRecoveryScope, error) {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	if docker.recoveryScope != nil {
		return *docker.recoveryScope, nil
	}
	scope, err := inheritedContainerRecoveryScope()
	if err != nil {
		return ContainerRecoveryScope{}, err
	}
	docker.recoveryScope = &scope
	return scope, nil
}

type containerPortBindingFingerprint struct {
	Port     string `json:"port"`
	HostIP   string `json:"host_ip"`
	HostPort string `json:"host_port"`
}

type containerRuntimeFingerprint struct {
	Image        string                            `json:"image"`
	User         string                            `json:"user"`
	Environment  []string                          `json:"environment"`
	Entrypoint   []string                          `json:"entrypoint"`
	Command      []string                          `json:"command"`
	WorkingDir   string                            `json:"working_dir"`
	TTY          bool                              `json:"tty"`
	ExposedPorts []string                          `json:"exposed_ports"`
	Mounts       []mount.Mount                     `json:"mounts"`
	PortBindings []containerPortBindingFingerprint `json:"port_bindings"`
	Ephemeral    bool                              `json:"ephemeral"`

	ExtraHosts []string `json:"extra_hosts,omitempty"`
	// ReadOnlyRoot stands for the whole deployed posture, which is set as one.
	// omitempty keeps every existing container's fingerprint unchanged.
	ReadOnlyRoot      bool `json:"read_only_root,omitempty"`
	DisposableStorage bool `json:"disposableStorage,omitempty"`
}

func containerConfigFingerprint(containerConfig *container.Config, hostConfig *container.HostConfig) (string, error) {
	if containerConfig == nil || hostConfig == nil {
		return "", fmt.Errorf("container and host configurations are required")
	}

	exposedPorts := make([]string, 0, len(containerConfig.ExposedPorts))
	for port := range containerConfig.ExposedPorts {
		exposedPorts = append(exposedPorts, port.String())
	}
	sort.Strings(exposedPorts)

	portBindings := make([]containerPortBindingFingerprint, 0, len(hostConfig.PortBindings))
	for port, bindings := range hostConfig.PortBindings {
		for _, binding := range bindings {
			portBindings = append(portBindings, containerPortBindingFingerprint{
				Port:     port.String(),
				HostIP:   hostIPString(binding.HostIP),
				HostPort: binding.HostPort,
			})
		}
	}
	sort.Slice(portBindings, func(i, j int) bool {
		if portBindings[i].Port != portBindings[j].Port {
			return portBindings[i].Port < portBindings[j].Port
		}
		if portBindings[i].HostIP != portBindings[j].HostIP {
			return portBindings[i].HostIP < portBindings[j].HostIP
		}
		return portBindings[i].HostPort < portBindings[j].HostPort
	})

	spec := containerRuntimeFingerprint{
		Image:        containerConfig.Image,
		User:         containerConfig.User,
		Environment:  append([]string(nil), containerConfig.Env...),
		Entrypoint:   slices.Clone(containerConfig.Entrypoint),
		Command:      append([]string(nil), containerConfig.Cmd...),
		WorkingDir:   containerConfig.WorkingDir,
		TTY:          containerConfig.Tty,
		ExposedPorts: exposedPorts,
		Mounts:       append([]mount.Mount(nil), hostConfig.Mounts...),
		PortBindings: portBindings,
		ExtraHosts:   slices.Clone(hostConfig.ExtraHosts),
		ReadOnlyRoot: hostConfig.ReadonlyRootfs,
		Ephemeral:    containerConfig.Labels[LabelCodeflyEphemeral] == "true",

		DisposableStorage: containerConfig.Labels[labelDisposableStorage] == labelTrue,
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("encode container runtime fingerprint: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return fmt.Sprintf("%x", sum[:]), nil
}

func (docker *DockerEnvironment) createContainerConfig(ctx context.Context) *container.Config {
	w := wool.Get(ctx).In("Docker.createContainerConfig")
	docker.mu.Lock()
	envCopy := append([]*resources.EnvironmentVariable(nil), docker.envs...)
	entrypointCopy := slices.Clone(docker.entrypoint)
	docker.mu.Unlock()
	config := &container.Config{
		Image:      docker.image.FullName(),
		User:       docker.user,
		Env:        resources.EnvironmentVariableAsStrings(envCopy),
		Entrypoint: entrypointCopy,
		// Service containers are background processes, not interactive terminal
		// sessions. A pseudo-TTY merges stdout/stderr, changes application
		// buffering/color behavior, and makes Docker's log stream incompatible
		// with stdcopy framing used by diagnostics and log followers.
		Tty:          false,
		WorkingDir:   docker.workingDir,
		ExposedPorts: docker.exposedPortSet(),
		// Ryuk-style session labels. Every codefly-created container is
		// tagged with the CLI's PID; on the next `codefly run` startup, a
		// sweep removes containers whose owning CLI has died. Mirrors the
		// pgid file mechanism for native processes. Cheaper than running
		// a ryuk sidecar and matches codefly's "startup cleanup, not
		// runtime reaper" existing posture.
		Labels: containerOwnerLabels(docker.name),
	}
	// Ephemeral (SDK / `codefly run --cli-server`) containers are per-test
	// throwaways with unique naming scopes — they are NEVER reused by name, so
	// the "preserve running-dead-owner for reuse" rule does not apply. Mark
	// them so the startup sweep reaps them even while running; otherwise a
	// killed test (timeout/SIGKILL) leaks its Neo4j/Postgres forever and they
	// pile up (28 orphans observed → OrbStack memory blowup).
	if EphemeralContainers() || docker.ephemeral {
		config.Labels[LabelCodeflyEphemeral] = "true"
	}
	if docker.invocation != "" {
		config.Labels[LabelCodeflyInvocation] = docker.invocation
	}
	docker.mu.Lock()
	if docker.serviceIdentity != "" {
		config.Labels[LabelCodeflyService] = docker.serviceIdentity
	}
	docker.mu.Unlock()

	if len(docker.cmd) > 0 {
		w.Debug("overriding command", wool.Field("cmd", base.CommandSummary(docker.cmd)))
		config.Cmd = docker.cmd
	} else if docker.pause {
		config.Cmd = []string{"sleep", "infinity"}
	}

	return config
}

// Container labels used by the startup sweep to identify codefly-owned
// containers and their spawning CLI. These are set on every container
// created via DockerEnvironment and consumed by ReapStaleContainers.
const (
	labelTrue             = "true"
	LabelCodeflyOwner     = "codefly.owner"     // always "true"
	LabelCodeflySession   = "codefly.session"   // PID of the spawning CLI
	LabelCodeflyName      = "codefly.name"      // container's logical name
	LabelCodeflyEphemeral = "codefly.ephemeral" // "true" for SDK/test (--cli-server) containers
	LabelCodeflyConfig    = "codefly.config"    // hash of reusable runtime configuration
	// LabelCodeflyInvocation binds a container to one session-ledger
	// invocation. Unlike LabelCodeflySession it is not a PID, so it cannot be
	// recycled and cannot be claimed by a later run that happens to inherit
	// the number.
	LabelCodeflyInvocation = "codefly.invocation"
	// EphemeralContainersEnvironment carries ephemeral lifecycle intent across
	// the CLI → agent process boundary: the CLI owns orchestration, but service
	// agents create the containers. The CLI plants this marker before spawning
	// agents, which inherit it via os.Environ() (see agents/manager loader).
	//
	// Its value is the PID of the process that enabled ephemeral mode, not a
	// bare flag. EphemeralContainers honors an inherited marker only when it
	// names the reader's launch-time parent — scoping propagation to a genuine spawn
	// (one hop, CLI → agent) and ignoring a stale value left in an interactive
	// shell or CI environment. That matters because the marker decides whether
	// running containers are reaped mid-run: a stale ambient value must never
	// silently mark real containers for reaping.
	EphemeralContainersEnvironment = "CODEFLY_EPHEMERAL_CONTAINERS"
)

// ephemeralContainers marks this CLI process as running in SDK/test
// (`--cli-server`) mode, where spawned dependency containers are per-run
// throwaways. Set once at startup (service.go), read at container creation.
// The atomic flag serves in-process callers. The environment marker carries
// the same lifecycle intent into separately spawned service-agent processes.
var ephemeralContainers atomic.Bool

// SetEphemeralContainers marks dependency containers spawned by this process as
// ephemeral so the startup sweep reaps them even while running. The CLI calls
// this before spawning agents, which inherit the environment marker.
//
// This is owned by the process that establishes the run (the CLI). Enabling
// records this process's PID in the environment so freshly spawned children
// inherit the scoped marker; disabling clears both the in-process flag and the
// marker for this process and its future children. Agents query state via
// EphemeralContainers and must not call this.
func SetEphemeralContainers(v bool) {
	ephemeralContainers.Store(v)
	if v {
		_ = os.Setenv(EphemeralContainersEnvironment, strconv.Itoa(os.Getpid()))
		return
	}
	_ = os.Unsetenv(EphemeralContainersEnvironment)
}

// EphemeralContainers reports whether this process spawns ephemeral containers.
// It is true when this process enabled the mode in-process, or when it inherited
// the marker from its launching parent. Reparenting after a CLI crash must not
// turn a disposable container into a retained stateful container.
func EphemeralContainers() bool {
	if ephemeralContainers.Load() {
		return true
	}
	marker := os.Getenv(EphemeralContainersEnvironment)
	parent := recoveryscope.LaunchingParentPID()
	return parent > 0 && marker == strconv.Itoa(parent)
}

func (docker *DockerEnvironment) createHostConfig(_ context.Context) *container.HostConfig {
	docker.mu.Lock()
	userMounts := append([]mount.Mount(nil), docker.mounts...)
	dockerSocket := docker.dockerSocket
	docker.mu.Unlock()
	mounts := userMounts
	if dockerSocket {
		mounts = append([]mount.Mount{{
			Type:   mount.TypeBind,
			Source: "/var/run/docker.sock",
			Target: "/var/run/docker.sock",
		}}, mounts...)
	}

	hostConfig := &container.HostConfig{
		Mounts:       mounts,
		AutoRemove:   false,
		PortBindings: docker.portBindings(),
	}

	if runtime.GOOS == "linux" {
		hostConfig.ExtraHosts = []string{"host.docker.internal:host-gateway"}
	}
	if docker.deployedPosture {
		hostConfig.ReadonlyRootfs = true
		hostConfig.CapDrop = []string{"ALL"}
		hostConfig.SecurityOpt = []string{"no-new-privileges"}
		hostConfig.Tmpfs = map[string]string{"/tmp": ""}
	}

	return hostConfig
}

func (docker *DockerEnvironment) startContainer(ctx context.Context, containerID string) error {
	w := wool.Get(ctx).In("Docker.startContainer")
	docker.prepareLogFollowerForStart()

	if _, err := docker.client.ContainerStart(ctx, containerID, client.ContainerStartOptions{}); err != nil {
		return w.Wrapf(err, "cannot start container")
	}

	return docker.waitForContainerToRun(ctx, containerID)
}

// prepareLogFollowerForStart stops any follower from an earlier container
// incarnation and records the cursor before ContainerStart. GetLogs can then
// include startup messages while excluding retained logs from previous runs.
func (docker *DockerEnvironment) prepareLogFollowerForStart() {
	docker.logMu.Lock()
	docker.logResetting = true
	docker.logGeneration++
	reader := docker.reader
	docker.reader = nil
	docker.logMu.Unlock()

	if reader != nil {
		_ = reader.Close()
	}
	docker.forwarderWG.Wait()

	docker.logMu.Lock()
	docker.logSince = time.Now().UTC()
	docker.logResetting = false
	docker.logMu.Unlock()
}

func (docker *DockerEnvironment) waitForContainerToRun(ctx context.Context, containerID string) error {
	w := wool.Get(ctx).In("Docker.waitForContainerToRun")

	deadline := time.Now().Add(30 * time.Second)
	for {
		inspect, err := inspectContainer(ctx, docker.client, containerID)
		if err != nil {
			return w.Wrapf(err, "cannot inspect container")
		}

		if inspect.State.Running {
			return nil
		}

		if time.Now().After(deadline) {
			return w.NewError("container did not start in time")
		}

		// If status exited: error
		if inspect.State.Status == "exited" {
			return w.NewError("container exited with status %s", inspect.State.Status)
		}

		w.Debug("container not running yet", wool.Field("status", inspect.State.Status))
		time.Sleep(time.Second)
	}
}

func (docker *DockerEnvironment) WithEnvironmentVariables(ctx context.Context, envs ...*resources.EnvironmentVariable) {
	w := wool.Get(ctx).In("WithEnvironmentVariables")
	w.Trace("adding environment variables", wool.Field("count", len(envs)))
	docker.mu.Lock()
	defer docker.mu.Unlock()
	docker.envs = append(docker.envs, envs...)
}

func (docker *DockerEnvironment) ContainerID() (string, error) {
	if docker.instance == nil {
		return "", fmt.Errorf("no running container")
	}
	return docker.instance.ID, nil
}

func (docker *DockerEnvironment) WithMount(sourceDir string, targetDir string) {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	docker.mounts = append(docker.mounts, mount.Mount{
		Type:   mount.TypeBind,
		Source: sourceDir,
		Target: targetDir,
	})
}

// WithReadOnlyMount binds a host directory the container may read and must
// not change: source a composition resolved from outside its workspace (a
// sibling checkout, the module cache) belongs to its owner, and a build inside
// the container has no business writing there.
func (docker *DockerEnvironment) WithReadOnlyMount(sourceDir string, targetDir string) {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	docker.mounts = append(docker.mounts, mount.Mount{
		Type:     mount.TypeBind,
		Source:   sourceDir,
		Target:   targetDir,
		ReadOnly: true,
	})
}

// WithPersistentCacheMount layers a Codefly-owned, persistent host directory
// over a mutable path inside the container.
//
// Service source is normally bind-mounted so editors and hot reload keep
// working. Some tools also write runtime state below that source tree (for
// example Next.js writes .next/dev/lock). Two independently namespaced
// Codefly runs must not share that mutable state even though they intentionally
// share the same source checkout.
//
// The caller supplies only a stable logical key and the container target. Core
// owns the host path and scopes it by the Docker environment name, which already
// includes workspace, service, and Codefly naming scope. Caches survive normal
// container teardown; a disposable run's go with its containers when it ends
// (RemoveDisposableRun).
func (docker *DockerEnvironment) WithPersistentCacheMount(ctx context.Context, key, targetDir string) (string, error) {
	if err := validateCacheMountKey(key); err != nil {
		return "", err
	}
	if targetDir == "" || !filepath.IsAbs(targetDir) {
		return "", fmt.Errorf("cache mount target must be an absolute path: %q", targetDir)
	}

	cacheDir := filepath.Join(resources.CodeflyHomeDir(), runtimeCacheDir, docker.name, key)
	if _, err := shared.CheckDirectoryOrCreate(ctx, cacheDir); err != nil {
		return "", fmt.Errorf("create persistent runtime cache %q: %w", key, err)
	}
	docker.WithMount(cacheDir, targetDir)
	return cacheDir, nil
}

func validateCacheMountKey(key string) error {
	if key == "" || key == "." || key == ".." {
		return fmt.Errorf("cache mount key must not be empty or relative traversal: %q", key)
	}
	for _, character := range key {
		if (character >= 'a' && character <= 'z') ||
			(character >= 'A' && character <= 'Z') ||
			(character >= '0' && character <= '9') ||
			character == '-' || character == '_' || character == '.' {
			continue
		}
		return fmt.Errorf("cache mount key contains unsupported character %q: %q", character, key)
	}
	return nil
}

// WithDockerSocket explicitly grants the container control of the host Docker
// daemon. The socket is root-equivalent host access, so ordinary service and
// database containers never receive it by default.
func (docker *DockerEnvironment) WithDockerSocket() *DockerEnvironment {
	docker.mu.Lock()
	docker.dockerSocket = true
	docker.mu.Unlock()
	return docker
}

// WithPublicPorts explicitly publishes subsequent Docker port mappings on all
// host interfaces. The secure default is loopback-only because Codefly's
// service and companion ports are consumed by the local CLI and workspace.
func (docker *DockerEnvironment) WithPublicPorts() *DockerEnvironment {
	docker.mu.Lock()
	docker.publicPorts = true
	docker.mu.Unlock()
	return docker
}

func (docker *DockerEnvironment) WithPause() {
	docker.pause = true
}

// WithEntrypoint replaces the image-declared entrypoint. Passing no arguments
// explicitly clears it, which is required when a one-shot tool image is reused
// as a companion environment whose processes are launched through Docker exec.
func (docker *DockerEnvironment) WithEntrypoint(command ...string) {
	docker.mu.Lock()
	if command == nil {
		docker.entrypoint = []string{}
	} else {
		docker.entrypoint = slices.Clone(command)
	}
	docker.mu.Unlock()
}

// WithUser runs the container as the given user, in Docker's "UID[:GID]"
// form. Bind-mounted output is then owned by that user instead of root,
// so a non-root host process can read (and clean up) what the container
// wrote. Empty string keeps the image's default user.
func (docker *DockerEnvironment) WithUser(user string) {
	docker.user = user
}

func ContainerName(name string) string {
	return fmt.Sprintf("codefly-%s", strings.ReplaceAll(name, "/", "-"))
}

func (docker *DockerEnvironment) WithDir(dir string) {
	docker.localDir = dir
	docker.WithMount(dir, docker.workingDir)
}

func (docker *DockerEnvironment) IsContainerPresent(ctx context.Context) (bool, error) {
	w := wool.Get(ctx).In("Docker.IsContainerPresent")
	scope, err := docker.containerRecoveryScope()
	if err != nil {
		return false, err
	}
	// List all containers
	containers, err := docker.client.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return false, err
	}
	w.Debug("checking if container is running", wool.Field("name", docker.name))

	// Check if a container with the given name is running
	for i := range containers.Items {
		c := containers.Items[i]
		for _, name := range c.Names {
			if name == "/"+docker.name {
				if err := validateContainerServiceReuse(c.Labels, docker.serviceIdentity); err != nil {
					return false, err
				}
				if c.Labels[LabelCodeflyRecoveryScope] != scope.id ||
					(scope.id != "" && c.Labels[LabelCodeflyOwner] != labelTrue) {
					return false, fmt.Errorf("container %s belongs to a different or unresolved recovery scope; refusing adoption or replacement", docker.name)
				}
				docker.instance = &DockerContainerInstance{
					ID: c.ID,
				}
				w.Debug("container found", wool.Field("id", c.ID))
				return true, nil
			}
		}
	}
	return false, nil
}

// TailLogs returns the last `lines` lines of combined stdout+stderr
// for the container. Used by agent runtimes to enrich startup-failure
// errors with the actual container output (otherwise the user only
// sees a generic "not ready" timeout). Returns "" on any error so
// callers can safely append without conditional logic.
func (docker *DockerEnvironment) TailLogs(ctx context.Context, lines int) string {
	// Successful rollback after failed startup clears the instance. If
	// rollback failed, keep using the retained ID to enrich the startup error.
	if docker.instance == nil || docker.instance.ID == "" {
		return ""
	}
	options := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     false,
		Tail:       strconv.Itoa(lines),
		Timestamps: false,
	}
	r, err := docker.client.ContainerLogs(ctx, docker.instance.ID, options)
	if err != nil {
		return ""
	}
	defer r.Close()
	inspect, err := inspectContainer(ctx, docker.client, docker.instance.ID)
	if err != nil {
		return ""
	}
	tty := inspect.Config != nil && inspect.Config.Tty
	var combined bytes.Buffer
	if err := copyContainerOutput(&combined, r, tty); err != nil {
		return ""
	}
	output := strings.TrimSpace(gortk.StripControl(combined.String()))
	if output == "" {
		return ""
	}
	return output
}

func (docker *DockerEnvironment) GetLogs(ctx context.Context) error {
	w := wool.Get(ctx).In("Docker.GetLogs")
	w.Debug("getting logs")
	if !docker.running {
		return nil
	}

	docker.logMu.Lock()
	if docker.logClosing || docker.logResetting || docker.logAttaching || docker.reader != nil {
		docker.logMu.Unlock()
		return nil
	}
	docker.logAttaching = true
	docker.logGeneration++
	generation := docker.logGeneration
	since := docker.logSince
	// Reserve a WaitGroup slot while holding logMu. Shutdown sets logClosing
	// under the same lock, which prevents Add from racing its Wait.
	docker.forwarderWG.Add(1)
	docker.logMu.Unlock()

	inspect, err := inspectContainer(ctx, docker.client, docker.instance.ID)
	if err != nil {
		docker.finishLogAttachFailure()
		return w.Wrapf(err, "cannot inspect container log stream")
	}
	tty := inspect.Config != nil && inspect.Config.Tty
	options := client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
		Follow:     true,
		Timestamps: false,
	}
	if !since.IsZero() {
		options.Since = since.Format(time.RFC3339Nano)
	}
	logReader, err := docker.client.ContainerLogs(ctx, docker.instance.ID, options)
	if err != nil {
		docker.finishLogAttachFailure()
		return w.Wrapf(err, "cannot get container logs")
	}

	docker.logMu.Lock()
	if docker.logClosing || docker.logResetting || generation != docker.logGeneration {
		docker.logAttaching = false
		docker.logMu.Unlock()
		_ = logReader.Close()
		docker.forwarderWG.Done()
		return nil
	}
	docker.reader = logReader
	docker.logAttaching = false
	docker.logMu.Unlock()

	go func() {
		defer docker.forwarderWG.Done()
		defer logReader.Close()
		forwardContainerOutput(ctx, logReader, docker.out, tty)

		docker.logMu.Lock()
		if generation == docker.logGeneration {
			docker.reader = nil
			docker.logSince = time.Now().UTC()
		}
		docker.logMu.Unlock()
	}()
	return nil
}

func (docker *DockerEnvironment) finishLogAttachFailure() {
	docker.logMu.Lock()
	docker.logAttaching = false
	docker.logMu.Unlock()
	docker.forwarderWG.Done()
}

func (docker *DockerEnvironment) exposedPortSet() network.PortSet {
	docker.mu.Lock()
	mappings := append([]*DockerPortMapping(nil), docker.portMappings...)
	docker.mu.Unlock()
	set := network.PortSet{}
	for _, portMapping := range mappings {
		containerPort, _ := network.PortFrom(portMapping.Container, network.TCP)
		set[containerPort] = struct{}{}
	}
	return set
}

// hostIPString renders a port binding's host address as the Docker API spells
// it, with the unset address as the empty string.
func hostIPString(addr netip.Addr) string {
	if !addr.IsValid() {
		return ""
	}
	return addr.String()
}

func (docker *DockerEnvironment) portBindings() network.PortMap {
	docker.mu.Lock()
	mappings := append([]*DockerPortMapping(nil), docker.portMappings...)
	peerGateways := maps.Clone(docker.peerGateways)
	hostIP := netip.AddrFrom4([4]byte{127, 0, 0, 1})
	if docker.publicPorts {
		hostIP = netip.IPv4Unspecified()
	}
	docker.mu.Unlock()
	portMap := network.PortMap{}
	for _, portMapping := range mappings {
		port, _ := network.PortFrom(portMapping.Container, network.TCP)
		portMap[port] = []network.PortBinding{
			{
				HostIP:   hostIP,
				HostPort: fmt.Sprintf("%d", portMapping.Host),
			},
		}
		if gateway := peerGateways[portMapping.Container]; gateway.IsValid() && !hostIP.IsUnspecified() {
			portMap[port] = append(portMap[port], network.PortBinding{
				HostIP:   gateway,
				HostPort: fmt.Sprint(portMapping.Host),
			})
		}
	}
	return portMap
}

func (docker *DockerEnvironment) Stop(ctx context.Context) error {
	w := wool.Get(ctx).In("Docker.Stop")
	if docker.instance == nil || docker.instance.ID == "" {
		return nil
	}
	// Reserve the remaining shutdown budget for forced removal if the
	// graceful stop stalls. Cleanup can still run after caller cancellation.
	if ctx.Err() != nil {
		ctx = context.WithoutCancel(ctx)
	}
	stopCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := docker.client.ContainerStop(stopCtx, docker.instance.ID, client.ContainerStopOptions{Timeout: shared.Pointer(3)})
	if err != nil {
		return w.Wrapf(err, "cannot stop container")
	}
	return nil
}

func (docker *DockerEnvironment) WithBinary(bin string) error {
	proc, err := docker.NewProcess("which", bin)
	if err != nil {
		return err
	}
	err = proc.Run(context.Background())
	return err
}

func (docker *DockerEnvironment) Shutdown(ctx context.Context) error {
	w := wool.Get(ctx).In("Docker.Shutdown")
	defer docker.client.Close()
	// Close the follow-mode log reader held by GetLogs. Without this, the
	// Forward goroutine streaming container logs keeps a file descriptor
	// open against the docker daemon for every agent that started logging.
	docker.logMu.Lock()
	docker.logClosing = true
	docker.logGeneration++
	reader := docker.reader
	docker.reader = nil
	docker.logMu.Unlock()
	if reader != nil {
		_ = reader.Close()
	}
	// Wait for the follow-mode forwarder goroutine to drain and exit before
	// proceeding — closing the reader above unblocks it. This must run even
	// when reader was already nil (e.g. GetLogs nil'd it but the goroutine is
	// still finishing) so we never leave a forwarder running past Shutdown.
	docker.forwarderWG.Wait()
	// Teardown owns the acquired generation, never a successor with the same name.
	if docker.instance != nil && docker.instance.ID != "" {
		// Try graceful Stop first. If it fails (docker daemon unreachable,
		// container already gone, etc.), log and continue — Remove with
		// Force=true below will finish the job, but we prefer the in-
		// container SIGTERM grace to happen first so apps get a chance
		// to flush state / close db connections before we force-kill.
		if err := docker.Stop(ctx); err != nil {
			w.Warn("stop failed; falling back to force remove", wool.ErrField(err))
		}
		if err := docker.remove(ctx); err != nil && !errdefs.IsNotFound(err) {
			return w.Wrapf(err, "cannot remove container")
		}
	}
	return nil
}

// Use the caller's remaining budget for a live, bounded shutdown. Teardown
// also runs after cancellation, so give it a bounded last chance in that case.
func containerCleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx.Err() != nil {
		ctx = context.WithoutCancel(ctx)
	}
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, 10*time.Second)
}

func (docker *DockerEnvironment) remove(ctx context.Context) error {
	if docker.instance == nil || docker.instance.ID == "" {
		return nil
	}
	id := docker.instance.ID
	rmCtx, cancel := containerCleanupContext(ctx)
	defer cancel()
	_, err := docker.client.ContainerRemove(rmCtx, id, client.ContainerRemoveOptions{Force: true})
	if !errdefs.IsConflict(err) {
		return err
	}

	// A previous removal can continue on the daemon after its client times out.
	// Confirm this exact generation is disappearing before joining that removal.
	inspection, inspectErr := docker.client.ContainerInspect(rmCtx, id, client.ContainerInspectOptions{})
	if inspectErr != nil {
		return inspectErr
	}
	if inspection.Container.State == nil || inspection.Container.State.Status != container.StateRemoving {
		return err
	}
	wait := docker.client.ContainerWait(rmCtx, id, client.ContainerWaitOptions{Condition: container.WaitConditionRemoved})
	select {
	case err := <-wait.Error:
		return err
	case result := <-wait.Result:
		if result.Error != nil {
			return fmt.Errorf("wait for removal of %s: %s", id, result.Error.Message)
		}
		return nil
	case <-rmCtx.Done():
		return rmCtx.Err()
	}
}

/*
DockerProc is a process running inside a Docker container
*/

type DockerProc struct {
	env    *DockerEnvironment
	output io.Writer

	envs []*resources.EnvironmentVariable

	cmd []string

	// optional override
	dir    string
	ID     string
	waitOn string
	// pidFile is written from inside the container immediately before the
	// exec'd command starts. Docker's ExecInspect.Pid is the daemon/host PID on
	// some engines (including Docker Desktop/OrbStack), not the PID visible to
	// an in-container kill command.
	pidFile string

	// Pipe support for interactive/bidirectional communication.
	// Set before Start() via StdinPipe()/StdoutPipe().
	stdinReader  *io.PipeReader // internal: feeds into docker exec stdin
	stdinWriter  *io.PipeWriter // returned to caller
	stdoutReader *io.PipeReader // returned to caller
	stdoutWriter *io.PipeWriter // internal: receives docker exec stdout

	// forwarderWG tracks the stdcopy demux goroutine spawned by
	// start(). Run() blocks on this before returning so callers
	// reading proc.output never race against an in-flight
	// stdcopy.StdCopy. Same race that bit NativeProc; same fix.
	forwarderWG sync.WaitGroup

	// closeExecConn closes the hijacked exec connection created by
	// start(). The connection is detached from the request ctx, so when
	// Run exits while the process may still be running it must close it
	// explicitly — otherwise the stdcopy goroutine blocks forever and
	// forwarderWG never drains.
	closeExecConn func()
}

func (proc *DockerProc) WithEnvironmentVariablesAppend(ctx context.Context, added *resources.EnvironmentVariable, sep string) {
	for _, env := range proc.envs {
		if env.Key == added.Key {
			env.Value = fmt.Sprintf("%v%s%v", env.Value, sep, added.Value)
			return
		}
	}
	proc.envs = append(proc.envs, added)
}

func (proc *DockerProc) IsRunning(ctx context.Context) (bool, error) {
	// FindPid scans /proc inside the container. There's a brief window
	// after Start where the new process hasn't populated /proc yet —
	// a blocking-fast assertion (`require.True(IsRunning)` immediately
	// after Start) flakes on CI's slower docker-in-docker scheduling.
	// Give the process a short grace period to appear before declaring
	// it dead. ctx still short-circuits the wait if the caller cancels.
	const startupGrace = 500 * time.Millisecond
	const pollInterval = 50 * time.Millisecond
	deadline := time.Now().Add(startupGrace)
	for {
		pid, err := proc.FindPid(ctx)
		if err != nil {
			return false, err
		}
		if pid > 0 {
			return true, nil
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// Wait blocks until the container exec exits or ctx is cancelled. Returns the
// exec's exit error: nil for a clean (exit code 0) exit, non-nil carrying the
// code otherwise — matching Run and the Proc.Wait contract. The exit status
// comes from ContainerExecInspect (the authoritative source Run polls too),
// which stays queryable after the exec finishes, so repeated or late Wait
// calls all observe the same result. Polling IsRunning (the previous
// approach) scanned /proc and could only ever return nil or ctx.Err(), so a
// supervisor never saw a non-zero exit.
func (proc *DockerProc) Wait(ctx context.Context) error {
	if proc.ID == "" {
		// Process never started — nothing to wait on.
		return nil
	}
	poll := newExitPoll()
	defer poll.stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.due():
			if done, err := proc.pollExit(ctx); done || err != nil {
				return err
			}
			poll.next()
		}
	}
}

// exitPoll paces the inspections that wait for an exec to finish. It asks
// soon and then backs off to once a second: a fixed one-second tick made every
// Run and Wait last at least a second, however short the command, because the
// first inspection only happened at the first tick. A long-running exec is
// still inspected once a second, as before.
type exitPoll struct {
	timer *time.Timer
	delay time.Duration
}

const (
	exitPollFirst = 10 * time.Millisecond
	exitPollMax   = time.Second
)

func newExitPoll() *exitPoll {
	return &exitPoll{timer: time.NewTimer(exitPollFirst), delay: exitPollFirst}
}

func (poll *exitPoll) due() <-chan time.Time { return poll.timer.C }

// next schedules the inspection after the one that just ran.
func (poll *exitPoll) next() {
	poll.delay = min(poll.delay*2, exitPollMax)
	poll.timer.Reset(poll.delay)
}

func (poll *exitPoll) stop() { poll.timer.Stop() }

// pollExit inspects the exec once via ContainerExecInspect. While the exec is
// still running it returns done=false, err=nil. Once it has finished, done=true
// and err carries the exit error: nil for exit code 0, non-nil otherwise. An
// inspect failure returns done=false with the wrapped error. Shared by Run and
// Wait so both surface the exit status identically.
func (proc *DockerProc) pollExit(ctx context.Context) (bool, error) {
	w := wool.Get(ctx).In("DockerProc.pollExit")
	inspect, err := proc.env.client.ExecInspect(ctx, proc.ID, client.ExecInspectOptions{})
	if err != nil {
		return false, w.Wrapf(err, "cannot inspect process")
	}
	if inspect.Running {
		return false, nil
	}
	if inspect.ExitCode == 0 {
		return true, nil
	}
	return true, fmt.Errorf("process exited with code %d", inspect.ExitCode)
}

func (proc *DockerProc) WaitOn(bin string) {
	proc.waitOn = bin
}

func (proc *DockerProc) WithDir(dir string) {
	proc.dir = dir
}

func (proc *DockerProc) WithEnvironmentVariables(ctx context.Context, envs ...*resources.EnvironmentVariable) {
	w := wool.Get(ctx).In("WithEnvironmentVariables")
	w.Trace("adding environment variables", wool.Field("count", len(envs)))
	proc.envs = append(proc.envs, envs...)
}

func (docker *DockerEnvironment) NewProcess(bin string, args ...string) (base.Proc, error) {
	cmd := append([]string{bin}, args...)
	return &DockerProc{env: docker, cmd: cmd, output: docker.out}, nil
}
func (proc *DockerProc) Run(ctx context.Context) error {
	w := wool.Get(ctx).In("DockerProc.Run")
	w.Debug("running process", wool.Field("cmd", base.CommandSummary(proc.cmd)))

	if err := proc.start(ctx); err != nil {
		return w.Wrapf(err, "cannot start process")
	}
	// Wait for the stdcopy demux to drain before Run returns.
	// Without this, the caller's read of proc.output can race the
	// in-flight StdCopy. Race detector catches it; production sees
	// it as occasional empty/partial output. Same pattern as
	// NativeProc + NixProc.
	defer proc.forwarderWG.Wait()

	// Previously this polled ContainerExecInspect AND a full /proc scan
	// (isProcessActive) every second — the /proc scan is a docker exec sh
	// invocation per tick and is redundant: ContainerExecInspect already
	// returns Running/ExitCode authoritatively. testcontainers-go uses the
	// same inspect-only pattern; see their docker.go:567-606.
	poll := newExitPoll()
	defer poll.stop()

	// abort kills the in-container process and closes the hijacked exec
	// connection so the stdcopy goroutine unblocks. Docker execs are NOT
	// tied to the request ctx: without this, cancellation leaks the
	// process, the goroutine + its FD, and the deferred forwarderWG.Wait
	// above blocks Run on the very timeout it should honor. Stop gets a
	// fresh bounded ctx because the caller's is already dead here.
	abort := func() {
		// Close the connection before the (multi-second, best-effort)
		// Stop so the demux goroutine drains immediately rather than
		// staying blocked for the duration of the kill.
		proc.closeExecConn()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if stopErr := proc.Stop(stopCtx); stopErr != nil {
			w.Warn("cannot stop in-container process", wool.ErrField(stopErr))
		}
	}

	for {
		select {
		case <-ctx.Done():
			abort()
			return ctx.Err()
		case <-poll.due():
			done, err := proc.pollExit(ctx)
			if done {
				return err
			}
			if err != nil {
				// Inspect failed with the exec possibly still running —
				// same leak hazard as cancellation.
				abort()
				return err
			}
			poll.next()
		}
	}
}

// FindPid locates the PID of the matching child process inside the
// container by scanning /proc. /proc is guaranteed on every Linux
// container; `ps` is not (debian-slim images ship without procps, Alpine
// busybox has a different flag set). Output format is one line per PID:
//
//	<pid>\t<cmdline-space-separated>
//
// where cmdline is the full argv reconstructed from /proc/<pid>/cmdline
// (NUL-separated in the kernel — we convert NUL→space for splitting).
func (proc *DockerProc) FindPid(ctx context.Context) (int, error) {
	w := wool.Get(ctx).In("DockerProc.FindPid")
	// The PID handoff is tied to this exact exec and uses the PID namespace
	// visible from inside the container. Verify the exec is still running
	// before trusting the file, so a stale PID cannot kill a later process that
	// reused the same numeric ID.
	if proc.ID != "" && proc.waitOn == "" && proc.pidFile != "" {
		inspect, err := proc.env.client.ExecInspect(ctx, proc.ID, client.ExecInspectOptions{})
		if err != nil {
			return 0, w.Wrapf(err, "cannot inspect process")
		}
		if !inspect.Running {
			return -1, nil
		}
		return proc.readContainerPID(ctx)
	}

	// Shell-based /proc scanner. Needs /bin/sh which every Linux container
	// has; no ps, no procps dependency.
	script := `self=$$
for d in /proc/[0-9]*; do
  pid=${d##*/}
  [ "$pid" = "$self" ] && continue
  if [ -r "$d/cmdline" ]; then
    cmd=$(tr '\0' ' ' < "$d/cmdline")
    if [ -z "$cmd" ]; then
      [ -r "$d/comm" ] && cmd=$(cat "$d/comm")
    fi
    printf '%s\t%s\n' "$pid" "$cmd"
  fi
done`
	execConfig := client.ExecCreateOptions{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"/bin/sh", "-c", script},
	}

	execIDResp, err := proc.env.client.ExecCreate(ctx, proc.env.instance.ID, execConfig)
	if err != nil {
		return 0, w.Wrapf(err, "cannot create exec to list processes")
	}

	execAttachResp, err := proc.env.client.ExecAttach(ctx, execIDResp.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0, w.Wrapf(err, "cannot attach to exec")
	}
	defer execAttachResp.Close()

	var outBuf, errBuf strings.Builder
	if _, err := stdcopy.StdCopy(&outBuf, &errBuf, execAttachResp.Reader); err != nil {
		return 0, w.Wrapf(err, "cannot copy output from exec")
	}
	if strings.TrimSpace(outBuf.String()) == "" {
		// Shell exec produced nothing. Could be: empty /proc (rare), or /bin/sh
		// missing (distroless images). Surface the stderr so the caller has a
		// chance at diagnosis rather than silently returning "not running".
		if errStr := strings.TrimSpace(errBuf.String()); errStr != "" {
			return 0, fmt.Errorf("proc scan produced no output: %s", errStr)
		}
		return -1, nil
	}

	for _, line := range strings.Split(outBuf.String(), "\n") {
		if line == "" {
			continue
		}
		// Split into pid + cmdline. Tab separator so cmdline can contain spaces.
		tab := strings.IndexByte(line, '\t')
		if tab < 0 {
			continue
		}
		pidStr := line[:tab]
		cmdline := strings.TrimSpace(line[tab+1:])
		if cmdline == "" {
			continue
		}

		cmd := strings.Fields(cmdline)
		if !proc.Match(cmd) {
			continue
		}
		pid, err := strconv.Atoi(pidStr)
		if err != nil {
			return 0, w.Wrapf(err, "cannot parse PID %q", pidStr)
		}
		return pid, nil
	}
	return -1, nil
}

func (proc *DockerProc) readContainerPID(ctx context.Context) (int, error) {
	w := wool.Get(ctx).In("DockerProc.readContainerPID")
	script := `if IFS= read -r pid < "$1"; then printf '%s\n' "$pid"; fi`
	execConfig := client.ExecCreateOptions{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          []string{"/bin/sh", "-c", script, "codefly-read-pid", proc.pidFile},
	}
	execIDResp, err := proc.env.client.ExecCreate(ctx, proc.env.instance.ID, execConfig)
	if err != nil {
		return 0, w.Wrapf(err, "cannot create exec to read process PID")
	}
	execResp, err := proc.env.client.ExecAttach(ctx, execIDResp.ID, client.ExecAttachOptions{})
	if err != nil {
		return 0, w.Wrapf(err, "cannot attach to PID reader")
	}
	defer execResp.Close()

	var stdout, stderr strings.Builder
	if _, err := stdcopy.StdCopy(&stdout, &stderr, execResp.Reader); err != nil {
		return 0, w.Wrapf(err, "cannot read process PID")
	}
	pidText := strings.TrimSpace(stdout.String())
	if pidText == "" {
		return -1, nil
	}
	pid, err := strconv.Atoi(pidText)
	if err != nil || pid <= 0 {
		return 0, w.NewError("invalid in-container PID %q", pidText)
	}
	return pid, nil
}

func (proc *DockerProc) Start(ctx context.Context) error {
	w := wool.Get(ctx).In("DockerProc.Start")
	w.Debug("starting process", wool.Field("cmd", base.CommandSummary(proc.cmd)))
	return proc.start(ctx)
}

func (proc *DockerProc) prepareCommand() []string {
	if proc.waitOn != "" {
		return proc.cmd
	}
	proc.pidFile = "/tmp/.codefly-exec-" + uuid.NewString() + ".pid"
	// Positional parameters preserve every argument exactly and avoid shell
	// interpolation. exec replaces the wrapper, so signals and exit status
	// remain those of the requested process.
	wrapper := []string{"/bin/sh", "-c", pidFileWrapperScript, "codefly-exec", proc.pidFile}
	return append(wrapper, proc.cmd...)
}

// pidFileWrapperScript records the wrapper shell's PID in "$1" and then execs
// the remaining arguments, so the recorded PID is the requested process's.
//
// The 077 umask protects the PID file only, so it is confined to a subshell:
// set in the wrapper shell itself it would be inherited through exec, and the
// requested process would create every file owner-only (an npm install record
// written 0600 by root is unreadable by the host user of a bind mount). "$$"
// inside the subshell still expands to the wrapper shell's PID (POSIX: "$$" in
// a subshell is the PID of the invoking shell), not the subshell's.
const pidFileWrapperScript = `(umask 077; printf '%s\n' "$$" > "$1"); shift; exec "$@"`

func (proc *DockerProc) start(ctx context.Context) error {
	w := wool.Get(ctx).In("DockerProc.start")
	w.Debug("running process", wool.Field("cmd", base.CommandSummary(proc.cmd)))

	// Ensure the container is running
	err := proc.env.GetContainer(ctx)
	if err != nil {
		return err
	}

	// Filter out PATH!
	envs := make([]*resources.EnvironmentVariable, 0)
	for _, env := range proc.envs {
		if env.Key == "PATH" {
			continue
		}
		envs = append(envs, env)
	}
	envs, err = proc.env.execCarriers(ctx, proc.env.instance.ID, envs)
	if err != nil {
		return w.Wrapf(err, "cannot prepare the process environment")
	}
	command := proc.prepareCommand()
	// Create an exec configuration
	execConfig := client.ExecCreateOptions{
		AttachStdout: true,
		AttachStderr: true,
		AttachStdin:  proc.stdinReader != nil,
		Env:          resources.EnvironmentVariableAsStrings(envs),
		Cmd:          command,
	}
	if proc.dir != "" {
		execConfig.WorkingDir = proc.dir
	}
	w.Trace("creating exec", wool.Field("cmd", base.CommandSummary(proc.cmd)))
	// Create an exec instance
	execIDResp, err := proc.env.client.ExecCreate(ctx, proc.env.instance.ID, execConfig)
	if err != nil {
		return err
	}
	// Start the exec instance
	execStartCheck := client.ExecAttachOptions{}
	execResp, err := proc.env.client.ExecAttach(ctx, execIDResp.ID, execStartCheck)
	if err != nil {
		return err
	}
	proc.ID = execIDResp.ID
	proc.closeExecConn = execResp.Close

	// Stdin goroutine: copy from the caller's pipe into the exec connection.
	if proc.stdinReader != nil {
		go func() {
			_, _ = io.Copy(execResp.Conn, proc.stdinReader)
			// When the caller closes StdinPipe, signal EOF to the process
			// by closing the write direction of the connection.
			if cw, ok := execResp.Conn.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			}
		}()
	}

	// Stdout/stderr goroutine: demultiplex the Docker stream.
	// stdcopy.StdCopy writes the raw container bytes — no line-scanning,
	// no TrimSpace, no 64KiB Scanner cap. This is the idiomatic pattern
	// from testcontainers-go (docker.go:887) and Docker's own CLI.
	//
	// Tracked in forwarderWG so Run() can wait for it to drain before
	// returning. Without that, the test's read-buf can race the
	// in-flight StdCopy write (race detector flags it on every run).
	proc.forwarderWG.Add(1)
	go func() {
		defer proc.forwarderWG.Done()
		defer execResp.Close()

		var stdoutDest, stderrDest io.Writer
		if proc.stdoutWriter != nil {
			stdoutDest = proc.stdoutWriter
			stderrDest = io.Discard
			if proc.output != nil {
				stderrDest = proc.output
			}
			defer proc.stdoutWriter.Close()
		} else if proc.output != nil {
			stdoutDest = proc.output
			stderrDest = proc.output
		} else {
			stdoutDest = io.Discard
			stderrDest = io.Discard
		}
		if _, err := stdcopy.StdCopy(stdoutDest, stderrDest, execResp.Reader); err != nil {
			// A closed connection is the normal shutdown signal when Run
			// aborts on cancellation and closes the hijacked conn itself.
			if !errors.Is(err, net.ErrClosed) {
				w.Error("cannot copy output", wool.ErrField(err))
			}
		}
	}()
	return nil
}

func (proc *DockerProc) Stop(ctx context.Context) error {
	w := wool.Get(ctx).In("DockerProc.Stop")
	w.Debug("stopping process", wool.Field("cmd", base.CommandSummary(proc.cmd)))

	pid, err := proc.FindPid(ctx)
	if err != nil {
		return err
	}
	if pid < 0 {
		return nil
	}
	w.Debug("killing process", wool.Field("pid", pid), wool.Field("cmd", base.CommandSummary(proc.cmd)))
	err = proc.stop(ctx, pid, false)

	// Stop returns only once the process is gone. The SIGKILL for a process
	// that ignores SIGTERM used to be left to a goroutine three seconds later:
	// a caller that exited first, or an environment whose client was closed
	// first, never sent it, and the process kept running in a container that
	// stays up. NativeProc.Stop waits for its escalation the same way.
	//
	// The wait runs on a bounded context detached from the caller's: ctx is
	// frequently a teardown context, cancelled the moment Stop is asked.
	settleCtx, settleCancel := context.WithTimeout(context.WithoutCancel(ctx), dockerStopTermGrace+dockerStopKillBudget)
	defer settleCancel()
	if settleErr := proc.settleStop(settleCtx); err == nil {
		err = settleErr
	}
	return err
}

// Stop budgets. dockerStopTermGrace is what a process gets to honour SIGTERM
// before it is killed; dockerStopKillBudget bounds the kill and the proof that
// it worked against a slow daemon.
const (
	dockerStopTermGrace  = 3 * time.Second
	dockerStopKillBudget = 10 * time.Second
	dockerStopPoll       = 50 * time.Millisecond
)

// settleStop waits for the process to exit after its SIGTERM, kills it when
// the grace runs out, and reports a process that survives even that.
func (proc *DockerProc) settleStop(ctx context.Context) error {
	w := wool.Get(ctx).In("DockerProc.Stop")
	gone := func(until time.Time) (bool, int, error) {
		for {
			pid, err := proc.FindPid(ctx)
			if err != nil {
				return false, 0, err
			}
			if pid < 0 {
				return true, 0, nil
			}
			if !time.Now().Before(until) {
				return false, pid, nil
			}
			select {
			case <-ctx.Done():
				return false, pid, ctx.Err()
			case <-time.After(dockerStopPoll):
			}
		}
	}
	exited, pid, err := gone(time.Now().Add(dockerStopTermGrace))
	if err != nil {
		if containerGone(err) {
			return nil
		}
		return w.Wrapf(err, "cannot confirm the process stopped")
	}
	if exited {
		return nil
	}
	w.Debug("process ignored SIGTERM, killing", wool.Field("pid", pid))
	if err := proc.stop(ctx, pid, true); err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	exited, pid, err = gone(deadline)
	if err != nil {
		if containerGone(err) {
			return nil
		}
		return w.Wrapf(err, "cannot confirm the process was killed")
	}
	if !exited {
		return w.NewError("process %d survived SIGKILL", pid)
	}
	return nil
}

// containerGone reports that the container went away with the process it ran
// (its main process exited, or a teardown raced this one): the daemon answers
// not-found for a removed container and conflict for a stopped one. Nothing is
// left to stop then. Every other failure, a spent deadline included, still
// leaves the process unaccounted for and is reported.
func containerGone(err error) bool {
	return errdefs.IsNotFound(err) || errdefs.IsConflict(err)
}

func (proc *DockerProc) stop(ctx context.Context, pid int, force bool) error {
	w := wool.Get(ctx).In("DockerProc.Stop")
	w.Debug("stopping process", wool.Field("pid", pid))

	// Use /bin/sh to send the signal rather than invoking /bin/kill
	// directly: many slim/distroless images (e.g. the astral-sh/uv image)
	// strip util-linux, so /bin/kill isn't present. sh's `kill` builtin
	// is always available as long as we have a shell.
	var killCmd []string
	if force {
		killCmd = []string{"/bin/sh", "-c", fmt.Sprintf("kill -9 %d", pid)}
	} else {
		killCmd = []string{"/bin/sh", "-c", fmt.Sprintf("kill %d", pid)}
	}
	execConfig := client.ExecCreateOptions{
		AttachStdout: true,
		AttachStderr: true,
		Cmd:          killCmd,
	}
	// Bounded context: a kill should never take more than 5 seconds. Using
	// context.Background() lets a stalled docker daemon hang the caller
	// indefinitely, which is what we saw in the leak review.
	killCtx, killCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer killCancel()

	execIDResp, err := proc.env.client.ExecCreate(killCtx, proc.env.instance.ID, execConfig)
	if err != nil {
		return w.Wrapf(err, "cannot create exec to kill")
	}

	execStartCheck := client.ExecAttachOptions{}
	execResp, err := proc.env.client.ExecAttach(killCtx, execIDResp.ID, execStartCheck)
	if err != nil {
		return w.Wrapf(err, "cannot kill process")
	}
	// Close the hijacked connection — forgetting this leaked one FD per
	// process stop (the audit caught this as a HIGH-severity issue).
	defer execResp.Close()

	// Capture and log the output from the exec command, which might include error messages from 'kill'
	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, execResp.Reader); err != nil {
		w.Error("error capturing output from kill command", wool.ErrField(err))
		// Depending on the severity, decide whether to return an error
	}

	// Log the outputs for diagnostics
	if stdout.Len() > 0 {
		w.Debug("stdout from kill command", wool.Field("output", stdout.String()))
	}
	if stderr.Len() > 0 {
		w.Debug("stderr from kill command", wool.Field("output", stderr.String()))
	}
	w.Debug("killed process")
	// Process is killed; you might want to handle output or errors
	return nil
}

func (proc *DockerProc) WithOutput(output io.Writer) {
	proc.output = output
}

func (proc *DockerProc) StdinPipe() (io.WriteCloser, error) {
	if proc.stdinWriter != nil {
		return nil, fmt.Errorf("StdinPipe already called")
	}
	proc.stdinReader, proc.stdinWriter = io.Pipe()
	return proc.stdinWriter, nil
}

func (proc *DockerProc) StdoutPipe() (io.ReadCloser, error) {
	if proc.stdoutReader != nil {
		return nil, fmt.Errorf("StdoutPipe already called")
	}
	proc.stdoutReader, proc.stdoutWriter = io.Pipe()
	return proc.stdoutReader, nil
}

func (proc *DockerProc) Match(cmd []string) bool {
	if len(cmd) == 0 || len(proc.cmd) == 0 {
		return false
	}
	target := proc.cmd[0]
	if proc.waitOn != "" {
		target = proc.waitOn
	}
	return filepath.Base(cmd[0]) == filepath.Base(target)
}

func (docker *DockerEnvironment) GetImageIfNotPresent(ctx context.Context, imag *resources.DockerImage) error {
	platform, err := getImageIfNotPresent(ctx, docker.client, imag, docker.out)
	if err != nil {
		return err
	}
	docker.platform = platform
	return nil
}

func GetImageIfNotPresent(ctx context.Context, c *client.Client, imag *resources.DockerImage, out io.Writer) error {
	_, err := getImageIfNotPresent(ctx, c, imag, out)
	return err
}

// getImageIfNotPresent pulls imag if it is not already local and reports which
// platform it was pulled for: nil means the host-native default, a concrete
// platform means the image was pulled under emulation (see resolveImagePlatform).
//
// The host-native pull is attempted first, so the common case — multi-arch and
// host-native images — costs exactly one pull and never touches the
// distribution API. Only when that pull fails specifically because the host
// architecture is not published ("no matching manifest") do we inspect the
// image's platforms and retry under emulation. If nothing emulatable is
// published, the original manifest error is returned unchanged, preserving the
// fast, clear pull-time diagnostic instead of deferring to a runtime failure.
//
// Both exported entry points delegate here so the method (which pins the
// platform for the later container create) and the package-level helper can
// never diverge in behavior.
func getImageIfNotPresent(ctx context.Context, c *client.Client, imag *resources.DockerImage, out io.Writer) (*ocispec.Platform, error) {
	w := wool.Get(ctx).In("Docker.GetImageIfNotPresent")
	exists, err := ImageExists(ctx, c, imag)
	if err != nil {
		return nil, w.Wrapf(err, "cannot check if image exists")
	}
	if exists {
		w.Trace("found Docker image locally")
		return nil, nil
	}
	err = pullImage(ctx, c, imag, nil, out)
	if err == nil {
		return nil, nil
	}
	if !isNoMatchingManifestError(err) {
		return nil, err
	}
	platform := resolveImagePlatform(ctx, c, imag)
	if platform == nil {
		// Nothing the host can run is published: surface the original,
		// actionable "no matching manifest" error rather than a vaguer retry.
		return nil, err
	}
	return platform, pullImage(ctx, c, imag, platform, out)
}

// isNoMatchingManifestError reports whether err is the registry's
// architecture-mismatch failure — the daemon returns "no matching manifest for
// <platform> in the manifest list entries" when a default pull cannot satisfy
// the host platform. It is the only pull failure that warrants an emulation
// retry; every other error (network, auth, not-found) must propagate as-is.
func isNoMatchingManifestError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "no matching manifest")
}

// resolveImagePlatform decides which platform imag must be pulled and run as.
//
// It returns nil for the common case — the host architecture can run the image
// natively — so nothing changes for multi-arch images. It returns a concrete
// platform only when the image is not published for the host architecture but
// is published for one the host can run under emulation. Some companion images
// are pinned single-arch (e.g. linux/amd64 only); a default pull of such an
// image on a foreign host (Apple Silicon pulling an amd64-only manifest list)
// fails with "no matching manifest", which would otherwise take down code
// generation even though Docker can run the image emulated. Targeting the
// available platform explicitly makes the pull resolve and the container run.
//
// Any ambiguity — the distribution can't be inspected (offline, private
// registry without auth, Docker-less probe) — falls back to the host default so
// the normal pull path still surfaces a genuine error.
func resolveImagePlatform(ctx context.Context, cli imageDistributionInspector, imag *resources.DockerImage) *ocispec.Platform {
	w := wool.Get(ctx).In("Docker.resolveImagePlatform")
	inspect, err := cli.DistributionInspect(ctx, imag.FullName(), client.DistributionInspectOptions{})
	if err != nil {
		w.Debug("cannot inspect image distribution; using host platform", wool.ErrField(err))
		return nil
	}
	var fallback *ocispec.Platform
	for i := range inspect.Platforms {
		p := inspect.Platforms[i]
		if p.OS != "linux" {
			continue
		}
		if p.Architecture == runtime.GOARCH {
			return nil
		}
		if fallback == nil || p.Architecture == "amd64" {
			fallback = &ocispec.Platform{OS: p.OS, Architecture: p.Architecture, Variant: p.Variant}
		}
	}
	if fallback != nil {
		w.Warn("image lacks host architecture; running under emulation",
			wool.Field("image", imag.FullName()),
			wool.Field("host_arch", runtime.GOARCH),
			wool.Field("platform", imagePlatformRef(fallback)))
	}
	return fallback
}

// imageDistributionInspector is the subset of the Docker client used to read an
// image's published platforms without pulling it.
type imageDistributionInspector interface {
	DistributionInspect(ctx context.Context, imageRef string, options client.DistributionInspectOptions) (client.DistributionInspectResult, error)
}

func imagePlatformRef(p *ocispec.Platform) string {
	ref := p.OS + "/" + p.Architecture
	if p.Variant != "" {
		ref += "/" + p.Variant
	}
	return ref
}

// emulationFailureHint returns guidance to attach to a container start/run
// failure when the image was pulled for a foreign platform (see
// resolveImagePlatform). resolveImagePlatform decides an image *can* run under
// emulation purely from what the registry publishes; it cannot tell whether the
// host actually has QEMU/binfmt registered. When it does not, the pinned image
// pulls and the container is created, then dies at exec ("exec format error" /
// immediate exit) — losing the clear architecture diagnostic the host-native
// pull produced up front. This hint restores that diagnostic at the point the
// failure now surfaces. It returns "" for the host-native case (platform nil),
// so nothing changes when no emulation was involved.
func emulationFailureHint(platform *ocispec.Platform) string {
	if platform == nil {
		return ""
	}
	return fmt.Sprintf(
		"image is not published for host arch %s and was pulled for %s to run under emulation; "+
			"starting it requires QEMU/binfmt emulation, which may not be registered on this host",
		runtime.GOARCH, imagePlatformRef(platform))
}

func pullImage(ctx context.Context, c *client.Client, imag *resources.DockerImage, platform *ocispec.Platform, out io.Writer) error {
	w := wool.Get(ctx).In("Docker.pullImage")
	_, _ = w.Forward([]byte(fmt.Sprintf("pulling Docker image %s. Will show progress every 5 seconds.", imag.FullName())))
	opts := client.ImagePullOptions{}
	if platform != nil {
		opts.Platforms = []ocispec.Platform{*platform}
	}
	progress, err := c.ImagePull(ctx, imag.FullName(), opts)
	if err != nil {
		return w.Wrapf(err, "cannot pull image: %s", imag.FullName())
	}

	// PrintDownloadPercentage owns the reader's lifecycle now: it drains
	// the pull-progress stream via a bufio.Scanner loop that runs until
	// EOF, and it defer-Closes on return. The previous io.Copy-to-discard
	// here was both redundant (scanner already drained) and racy after
	// the close, surfacing as "read on closed response body" once the
	// FD-leak fix landed.
	if err := PrintDownloadPercentage(progress, out); err != nil {
		return w.Wrapf(err, "cannot pull image: %s", imag.FullName())
	}
	_, _ = w.Forward([]byte("Docker image pulled."))
	w.Debug("done pulling")
	return nil
}

func (docker *DockerEnvironment) PortMappings() []*DockerPortMapping {
	return docker.portMappings
}

func (docker *DockerEnvironment) WithPort(ctx context.Context, port uint16) {
	docker.WithPortMapping(ctx, port, port)
}

func (docker *DockerEnvironment) WithPortMapping(ctx context.Context, local uint16, container uint16) {
	w := wool.Get(ctx).In("WithPort")
	w.Debug("setting port", wool.Field("local", local), wool.Field("container", container))
	docker.mu.Lock()
	defer docker.mu.Unlock()
	docker.portMappings = append(docker.portMappings, &DockerPortMapping{
		Host:      local,
		Container: container,
	})
}

// WithPeerPortMapping publishes a service with both native and container
// access. Desktop forwards the host alias to loopback. On Linux the daemon
// binds the same port to loopback and its private bridge gateway.
func (docker *DockerEnvironment) WithPeerPortMapping(ctx context.Context, local, container uint16) error {
	if runtime.GOOS != "linux" {
		docker.WithPortMapping(ctx, local, container)
		return nil
	}
	result, err := docker.client.NetworkInspect(ctx, "bridge", client.NetworkInspectOptions{})
	if err != nil {
		return fmt.Errorf("resolve Docker peer gateway: %w", err)
	}
	gateway, err := privateBridgeGateway(result.Network.IPAM.Config)
	if err != nil {
		return err
	}
	docker.mu.Lock()
	defer docker.mu.Unlock()
	if docker.peerGateways == nil {
		docker.peerGateways = make(map[uint16]netip.Addr)
	}
	docker.peerGateways[container] = gateway
	docker.portMappings = append(docker.portMappings, &DockerPortMapping{Host: local, Container: container})
	return nil
}

func privateBridgeGateway(configs []network.IPAMConfig) (netip.Addr, error) {
	for _, config := range configs {
		if gateway := config.Gateway; gateway.Is4() && gateway.IsPrivate() && config.Subnet.Contains(gateway) {
			return gateway, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("Docker's default bridge has no private IPv4 gateway for container access")
}

func Forward(ctx context.Context, reader io.Reader, writer io.Writer) {
	go forwardContainerLines(ctx, reader, writer)
}

func copyContainerOutput(writer io.Writer, reader io.Reader, tty bool) error {
	if tty {
		_, err := io.Copy(writer, reader)
		return err
	}
	_, err := stdcopy.StdCopy(writer, writer, reader)
	return err
}

const maxBufferedContainerLine = 4 << 20

type containerLineWriter struct {
	ctx     context.Context
	writer  io.Writer
	pending []byte
}

func (writer *containerLineWriter) Write(p []byte) (int, error) {
	written := len(p)
	writer.pending = append(writer.pending, p...)
	for {
		newline := bytes.IndexByte(writer.pending, '\n')
		if newline < 0 {
			if len(writer.pending) <= maxBufferedContainerLine {
				return written, nil
			}
			if err := writer.writeLine(writer.pending[:maxBufferedContainerLine]); err != nil {
				return 0, err
			}
			writer.pending = writer.pending[maxBufferedContainerLine:]
			continue
		}
		if err := writer.writeLine(writer.pending[:newline]); err != nil {
			return 0, err
		}
		writer.pending = writer.pending[newline+1:]
	}
}

func (writer *containerLineWriter) Flush() error {
	if len(writer.pending) == 0 {
		return nil
	}
	err := writer.writeLine(writer.pending)
	writer.pending = nil
	return err
}

func (writer *containerLineWriter) writeLine(line []byte) error {
	select {
	case <-writer.ctx.Done():
		return writer.ctx.Err()
	default:
	}
	line = bytes.TrimSuffix(line, []byte{'\r'})
	_, err := writer.writer.Write(append([]byte(gortk.StripControl(string(line))), '\n'))
	return err
}

func forwardContainerOutput(ctx context.Context, reader io.Reader, writer io.Writer, tty bool) {
	lineWriter := &containerLineWriter{ctx: ctx, writer: writer}
	err := copyContainerOutput(lineWriter, reader, tty)
	flushErr := lineWriter.Flush()
	if err == nil {
		err = flushErr
	}
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) ||
		strings.Contains(err.Error(), "use of closed network connection") {
		return
	}
	_, _ = writer.Write([]byte(fmt.Sprintf("Error while reading container logs: %s\n", err)))
}

// forwardContainerLines synchronously scans reader and forwards each line to
// writer, returning when the reader is exhausted/closed or ctx is cancelled.
// It's the drain body shared by the fire-and-forget Forward and GetLogs'
// WaitGroup-tracked forwarder, so callers that need to wait for the drain
// (Shutdown) can do so via the goroutine they own. Distinct from pgid.go's
// forwardLines: this one is ctx-aware and treats container-log shutdown
// errors (closed connection / EOF) as normal rather than reportable.
func forwardContainerLines(ctx context.Context, reader io.Reader, writer io.Writer) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxBufferedContainerLine)
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return
		default:
		}
		// scanner.Text() already strips the line delimiter — re-add it so
		// downstream readers (TUI, log files) see proper line breaks
		// rather than every container line concatenated end-to-end. Sanitize
		// first: containers run with a TTY, so children emit terminal control
		// (cursor moves, scroll-region/alt-screen, DSR/OSC queries) that, forwarded
		// verbatim to the user's terminal, corrupt its scroll/cursor state. Keep
		// SGR color; drop the rest.
		_, _ = writer.Write(append([]byte(gortk.StripControl(scanner.Text())), '\n'))
	}

	// "use of closed network connection" / io.EOF / context-cancelled
	// are the normal shutdown signals when the container exits or the
	// caller cancels — surfacing them as errors just adds noise to the
	// CLI output. Anything else is worth reporting.
	err := scanner.Err()
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) ||
		strings.Contains(err.Error(), "use of closed network connection") {
		return
	}
	_, _ = writer.Write([]byte(fmt.Sprintf("Error while scanning container logs: %s\n", err)))
}

func (docker *DockerEnvironment) WithOutput(w io.Writer) {
	docker.out = w
}

func (docker *DockerEnvironment) WithCommand(cmd ...string) {
	docker.cmd = cmd
}

func (docker *DockerEnvironment) WithWorkDir(dir string) {
	docker.workingDir = dir
}

// ContainerDeleted checks if the container with ID is gone
func (docker *DockerEnvironment) ContainerDeleted() (bool, error) {
	containers, err := docker.client.ContainerList(context.Background(), client.ContainerListOptions{All: true})
	if err != nil {
		return false, err
	}
	for _, c := range containers.Items {
		if c.ID == docker.instance.ID {
			return false, nil
		}
	}
	return true, nil
}

func (docker *DockerEnvironment) ImageExists(ctx context.Context, imag *resources.DockerImage) (bool, error) {
	return ImageExists(ctx, docker.client, imag)

}

// ImageExists reports whether the daemon can resolve the exact reference imag
// names — a tag (name:tag) or a digest (name@sha256:…) — the way the later
// container create will have to. It asks the daemon rather than reading the
// image list: a digest reference resolves only under the repository name the
// image carries it as, so the same bytes under another name, or an image whose
// ID merely equals the digest, are NOT this reference, and a scan that matched
// them reported an image present that the create then could not find. Before
// this it compared RepoTags alone, which read every digest reference — the form
// a local build hands back — as absent and sent the caller to pull it.
//
// Not found is an answer, false with no error; any other daemon failure is an
// error, because "cannot tell" must not become "pull it".
func ImageExists(ctx context.Context, c *client.Client, imag *resources.DockerImage) (bool, error) {
	w := wool.Get(ctx).In("Docker.ImageExists")
	reference := imag.FullName()
	if _, err := c.ImageInspect(ctx, reference); err != nil {
		if errdefs.IsNotFound(err) {
			return false, nil
		}
		return false, w.Wrapf(err, "cannot inspect image %s", reference)
	}
	return true, nil
}
