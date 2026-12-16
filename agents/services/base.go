package services

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"sync"
	"time"

	"github.com/codefly-dev/core/builders"
	"github.com/codefly-dev/core/resources"

	"github.com/codefly-dev/core/wool"

	"github.com/codefly-dev/core/agents/helpers/code"

	"github.com/codefly-dev/core/agents"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	agentv1 "github.com/codefly-dev/core/generated/go/codefly/services/agent/v1"
	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/codefly-dev/core/shared"
	"github.com/codefly-dev/core/templates"
)

type Information struct {
	Service *resources.ServiceWithCase
	Module  *resources.ModuleWithCase
	Agent   *resources.Agent
}

type Base struct {
	// Satisfies agentv1.AgentServer for all plugins that embed *Base.
	agentv1.UnimplementedAgentServer

	// Agent
	Agent *resources.Agent
	Wool  *wool.Wool

	// Service logger
	Logger *wool.Wool

	// Continuity check
	loadMu sync.Mutex
	loaded bool

	// State
	Identity *resources.ServiceIdentity

	// Location of the service
	Location string

	// codefly configuration
	ConfigurationLocation string

	Service *resources.Service

	Environment *basev1.Environment

	// Information convenience
	Information *Information

	// Endpoints
	Endpoints           []*basev1.Endpoint
	DependencyEndpoints []*basev1.Endpoint

	NetworkMappings []*basev1.NetworkMapping

	// EnvironmentVariables
	EnvironmentVariables *resources.EnvironmentVariableManager

	// Configuration
	WorkspaceConfigurations []*basev1.Configuration

	// Wrappers
	Runtime *RuntimeWrapper
	Builder *BuilderWrapper

	// Runtime
	State InformationStatus

	// Code Watcher
	Watcher *code.Watcher
	Events  chan code.Change
	// watcherCancel stops the Watcher.Start goroutine so its `defer close(Events)`
	// runs — that deferred close is the SINGLE close of Events. nil when no
	// watcher is running. See SetupWatcher / StopWatcher.
	watcherCancel context.CancelFunc

	// Command registry for agent-provided tools (exposed via ListCommands/RunPluginCommand)
	commands *CommandRegistry

	// Docker Image for simple deployment convenience
	image          *resources.DockerImage
	imageIsDefault bool
	imageMu        sync.Mutex
}

func NewServiceBase(ctx context.Context, agent *resources.Agent) *Base {
	provider := agents.NewAgentProvider(ctx, agent)
	base := &Base{
		Agent:                agent,
		Wool:                 provider.Get(ctx),
		EnvironmentVariables: resources.NewEnvironmentVariableManager(),
	}
	base.Runtime = &RuntimeWrapper{Base: base}
	base.Builder = &BuilderWrapper{Base: base}
	return base
}

func (s *Base) Unique() string {
	return s.Identity.Unique()
}

func (s *Base) UniqueWithWorkspace() string {
	s.Wool.Debug("unique with workspace", wool.Field("workspace", s.Identity.Workspace))
	if s.Environment.NamingScope == "" {
		return s.Identity.UniqueWithWorkspace(s.Identity.Workspace)
	}
	return s.Identity.UniqueWithWorkspaceAndScope(s.Identity.Workspace, s.Environment.NamingScope)
}

// resetEnvironmentVariables gives a load a fresh manager and keeps the run's
// environment on it.
//
// One Base serves a service's builder and its runtime, and a host may load
// both: a local run loads the runtime, then loads the builder for the recipe
// of the image it is about to start, then initializes the runtime. Each load
// starts from an empty manager, so without this the builder's load discarded
// the environment the runtime's load had recorded, and the process that run
// started was told nothing about which environment it runs in: a service
// asking "is this the local run?" was answered no, on a developer's machine.
// A load that names an environment sets it afterwards, as before; one that
// names none no longer erases it.
func (s *Base) resetEnvironmentVariables() {
	var environment *basev1.Environment
	if s.EnvironmentVariables != nil {
		environment = s.EnvironmentVariables.Environment()
	}
	s.EnvironmentVariables = resources.NewEnvironmentVariableManager()
	if environment != nil {
		s.EnvironmentVariables.SetEnvironment(environment)
	}
}

func (s *Base) HeadlessLoad(ctx context.Context, identity *basev1.ServiceIdentity) error {
	s.loadMu.Lock()
	defer s.loadMu.Unlock()

	// Information about what we run
	s.Identity = resources.ServiceIdentityFromProto(identity)
	s.Location = path.Join(identity.WorkspacePath, identity.RelativeToWorkspace)

	s.resetEnvironmentVariables()

	agentProvider := agents.NewServiceAgentProvider(ctx, s.Identity)
	s.Wool = agentProvider.Get(ctx)

	serviceProvider := agents.NewServiceProvider(ctx, s.Identity)
	s.Logger = serviceProvider.Get(ctx)

	s.Wool.Debug("loading", wool.ServiceField(s.Identity.Name))

	s.Wool.Debug("loading service", wool.DirField(s.Location))

	s.Information = &Information{
		Agent: s.Agent,
	}

	s.loaded = true
	return nil
}

func (s *Base) Load(ctx context.Context, identity *basev1.ServiceIdentity, settings any) error {
	s.loadMu.Lock()
	defer s.loadMu.Unlock()

	s.Identity = resources.ServiceIdentityFromProto(identity)

	s.Location = path.Join(identity.WorkspacePath, identity.RelativeToWorkspace)
	// Replace the Agent now that we know more!
	agentProvider := agents.NewServiceAgentProvider(ctx, s.Identity)
	serviceProvider := agents.NewServiceProvider(ctx, s.Identity)

	s.Wool = agentProvider.Get(ctx)
	s.Logger = serviceProvider.Get(ctx)

	ctx = s.Wool.Inject(ctx)

	var err error

	s.Service, err = resources.LoadServiceFromDir(ctx, s.Location)
	if err != nil {
		return s.Wool.Wrapf(err, "cannot load service configuration")
	}

	s.Service.WithModule(s.Identity.Module)

	// The service is loaded by directory, so its endpoints arrive at their
	// authored visibility. What the agent reports has to be what the module
	// exports, or a consumer resolves an endpoint the validators refuse.
	if err = resources.ApplyModuleInterface(ctx, s.Service); err != nil {
		return s.Wool.Wrapf(err, "cannot apply module interface")
	}
	// The host's composition binds the interface dependencies: only the host
	// resolves a workspace that imports other workspaces, so a binding it
	// supplies is applied as is. An older host supplies none, and the service
	// is bound against the workspace on disk as before.
	if supplied := identity.GetInterfaceBindings(); supplied != nil {
		err = resources.ApplySuppliedInterfaceBindings(s.Service, supplied)
	} else {
		err = resources.ApplyInterfaceBindings(ctx, s.Service, identity.WorkspacePath)
	}
	if err != nil {
		return s.Wool.Wrapf(err, "cannot bind interface dependencies")
	}

	s.resetEnvironmentVariables()

	s.EnvironmentVariables.SetIdentity(identity)

	err = s.Service.LoadSettingsFromSpec(settings)
	if err != nil {
		return s.Wool.Wrapf(err, "cannot load settings from spec")
	}

	s.Information = &Information{
		Service: resources.ToServiceWithCase(s.Identity),
		Module:  resources.ToModuleWithCase(s.Identity),
		Agent:   s.Agent,
	}

	s.loaded = true
	return nil
}

func (s *Base) SetDefaultDockerImage(req *builderv1.DockerBuildContext) {
	s.imageMu.Lock()
	defer s.imageMu.Unlock()
	s.image = &resources.DockerImage{
		Name: path.Join(req.GetDockerRepository(), s.Identity.Module, s.Identity.Name),
		Tag:  s.Version().Version,
	}
	s.imageIsDefault = true
}

func (s *Base) SetDockerImage(image *resources.DockerImage) {
	s.imageMu.Lock()
	defer s.imageMu.Unlock()
	s.image = cloneDockerImage(image)
	s.imageIsDefault = false
}

func (s *Base) DockerImage(req *builderv1.DockerBuildContext) *resources.DockerImage {
	s.imageMu.Lock()
	defer s.imageMu.Unlock()
	if s.image == nil {
		s.image = &resources.DockerImage{
			Name: path.Join(req.GetDockerRepository(), s.Identity.Module, s.Identity.Name),
			Tag:  s.Version().Version,
		}
		s.imageIsDefault = true
	}
	image := cloneDockerImage(s.image)
	if digest := req.GetImageDigest(); digest != "" && s.imageIsDefault {
		image.Digest = digest
	}
	return image
}

func cloneDockerImage(image *resources.DockerImage) *resources.DockerImage {
	if image == nil {
		return nil
	}
	cloned := *image
	return &cloned
}

type WatchConfiguration struct {
	dependencies *builders.Dependencies
}

func NewWatchConfiguration(dependencies *builders.Dependencies) *WatchConfiguration {
	return &WatchConfiguration{
		dependencies: dependencies,
	}
}

func (s *Base) SetupWatcher(ctx context.Context, conf *WatchConfiguration, handler func(event code.Change) error) error {
	s.Wool.Debug("watching for changes", wool.Field("dependencies", builders.MakeDependenciesSummary(conf.dependencies)))
	// Init is an RPC, so its context is cancelled as soon as the handler
	// returns. A watcher is runtime state and must survive that request. Keep
	// the logging/value chain but detach cancellation; StopWatcher owns the
	// explicit lifetime.
	watcherCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	events := make(chan code.Change)
	var err error
	watcher, err := code.NewWatcher(ctx, events, s.Location, conf.dependencies)
	if err != nil {
		cancel()
		return err
	}
	s.Events = events
	s.Watcher = watcher
	// The Watcher is the SOLE closer of s.Events: its Start goroutine runs
	// `defer close(events)` on exit. Give it a dedicated cancelable context
	// stored on the Base so StopWatcher can end that goroutine and let the
	// deferred close fire exactly once. Runtime.Stop must NOT close s.Events
	// itself — a second close raced this goroutine into a "close of closed
	// channel" panic that crashed the agent.
	s.watcherCancel = cancel
	go watcher.Start(watcherCtx)

	// DEBOUNCE file-change events. A single save often fires a burst (multi-file
	// saves, gofmt rewriting several files, editor temp churn), and the handler
	// restarts/rebuilds the service per event. Firing one restart PER event
	// thrashes: rapid restarts can interrupt an in-flight operation — e.g. a
	// dependency's DB migration mid-apply, leaving golang-migrate "dirty" and
	// wedging the whole stack. Coalesce a burst into ONE handler call after a
	// quiet window so a save triggers exactly one rebuild.
	go func() {
		const quiet = WatchDebounce
		var timer *time.Timer
		var timerC <-chan time.Time
		var pending bool
		var last code.Change
		for {
			select {
			case event, ok := <-events:
				if !ok {
					return
				}
				last = event
				pending = true
				if timer == nil {
					timer = time.NewTimer(quiet)
				} else {
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(quiet)
				}
				timerC = timer.C
			case <-timerC:
				timerC = nil
				if pending {
					pending = false
					if err := handler(last); err != nil {
						s.Wool.Error("got", wool.ErrField(err))
					}
				}
			}
		}
	}()
	return nil
}

// WatchDebounce is the quiet window a burst of file-change events must settle
// into before the watcher fires one rebuild. Long enough to coalesce a save's
// multi-file churn, short enough to feel instant.
const WatchDebounce = 600 * time.Millisecond

// StopWatcher tears down the file watcher. It cancels the Watcher.Start
// goroutine, whose `defer close(Events)` then closes the events channel exactly
// once — unblocking the debounce consumer — and closes the underlying fsnotify
// handle. Idempotent: safe when no watcher is running and safe to call more than
// once. Runtime.Stop implementations MUST use this instead of closing s.Events
// directly; the Watcher is the sole closer, and a second close raced the watcher
// goroutine into a "close of closed channel" panic that crashed the agent.
func (s *Base) StopWatcher() {
	if s.Watcher != nil {
		s.Watcher.Pause()
	}
	if s.watcherCancel != nil {
		s.watcherCancel()
		s.watcherCancel = nil
	}
}

func (s *Base) Local(f string, args ...any) string {
	return path.Join(s.Location, fmt.Sprintf(f, args...))
}

func (s *Base) LocalDirCreate(ctx context.Context, f string, args ...any) (string, error) {
	dir := path.Join(s.Location, fmt.Sprintf(f, args...))
	_, err := shared.CheckDirectoryOrCreate(ctx, dir)
	if err != nil {
		return "", s.Wool.Wrapf(err, "cannot create dir")
	}
	return dir, nil
}

/* Some very important helpers */

func (s *Base) Errorf(format string, args ...any) error {
	return s.Wool.NewError(format, args...)
}

func (s *Base) Infof(msg string, args ...any) {
	_, _ = s.Wool.Forward([]byte(fmt.Sprintf(msg, args...)))
}

func (s *Base) Version() *basev1.Version {
	if s == nil || s.Service == nil {
		return &basev1.Version{}
	}
	return &basev1.Version{Version: s.Service.Version}
}

type TemplateWrapper struct {
	dir string
	fs  *shared.FSReader

	// Destination
	relative string
	absolute string

	PathSelect shared.PathSelect
	Override   shared.Override

	// SkipEmptyRender omits a manifest whose rendered template is blank (only
	// whitespace) rather than writing an empty stub into the destination tree.
	SkipEmptyRender bool
}

func (wrapper *TemplateWrapper) WithPathSelect(pathSelect shared.PathSelect) *TemplateWrapper {
	wrapper.PathSelect = pathSelect
	return wrapper
}

func (wrapper *TemplateWrapper) WithSkipEmptyRender() *TemplateWrapper {
	wrapper.SkipEmptyRender = true
	return wrapper
}

func (wrapper *TemplateWrapper) WithOverride(override shared.Override) *TemplateWrapper {
	wrapper.Override = override
	return wrapper
}

func WithTemplate(fsys fs.FS, from string, to string) *TemplateWrapper {
	return &TemplateWrapper{
		fs: shared.Embed(fsys), dir: fmt.Sprintf("templates/%s", from), relative: to}
}

func (wrapper *TemplateWrapper) WithDestination(destination string, args ...any) *TemplateWrapper {
	wrapper.absolute = fmt.Sprintf(destination, args...)
	return wrapper

}

func (wrapper *TemplateWrapper) Destination(s *Base) string {
	if wrapper.absolute != "" {
		return wrapper.absolute
	}
	return s.Local("%s", wrapper.relative)

}

func (s *Base) Templates(ctx context.Context, obj any, wrappers ...*TemplateWrapper) error {
	for _, wrapper := range wrappers {
		templator := &templates.Templator{PathSelect: wrapper.PathSelect, Override: wrapper.Override, NameReplacer: templates.CutTemplateSuffix{}, SkipEmptyRender: wrapper.SkipEmptyRender}
		destination := wrapper.Destination(s)
		s.Wool.Trace("copying and applying template", wool.DirField(destination))
		err := templator.CopyAndApply(ctx, wrapper.fs, wrapper.dir, destination, obj)
		if err != nil {
			return s.Wool.Wrapf(err, "cannot copy and apply template")
		}
	}
	return nil
}

func (s *Base) BaseEndpoint(api string) *resources.Endpoint {
	return s.Identity.BaseEndpoint(api)

}
