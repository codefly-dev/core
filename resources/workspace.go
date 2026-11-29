package resources

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/codefly-dev/core/localsource"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"

	"github.com/codefly-dev/core/templates"

	actionsv1 "github.com/codefly-dev/core/generated/go/codefly/actions/v1"
	"github.com/codefly-dev/core/shared"
	"github.com/codefly-dev/core/wool"
)

const WorkspaceConfigurationName = "workspace.codefly.yaml"

type Workspace struct {
	selectedModules map[string]*ModuleResolution
	Name            string `yaml:"name"`

	Description string `yaml:"description,omitempty"`

	Layout string `yaml:"layout"`

	// ConfigurationExtensions opts named groups into additive import composition.
	ConfigurationExtensions map[string]ConfigurationExtension `yaml:"configuration-extensions,omitempty"`

	RunProfiles map[string]RunProfile `yaml:"run-profiles,omitempty"`

	// Modules in the Workspace (used for non-flat layouts)
	Modules []*ModuleReference `yaml:"modules,omitempty"`

	// Workspaces compose another owner's versioned workspace without copying its modules.
	Workspaces []*WorkspaceReference `yaml:"workspaces,omitempty"`
	// Solutions are the product's additions to its composed workspaces.
	Solutions []*ModuleReference `yaml:"solutions,omitempty"`
	// SolutionGroups organise the product's solutions for presentation; see
	// SolutionGroup. Authored by the composing product, validated once the
	// composition is resolved, and not inherited from composed workspaces.
	SolutionGroups []*SolutionGroup `yaml:"solution-groups,omitempty"`

	// Services in flat layout (embedded directly, replaces module.codefly.yaml)
	Services []*ServiceReference `yaml:"services,omitempty"`

	// Jobs in flat layout (embedded directly, replaces module.codefly.yaml)
	Jobs []*JobReference `yaml:"jobs,omitempty"`

	// Runnables in flat layout (embedded directly, replaces module.codefly.yaml)
	Runnables []*RunnableReference `yaml:"runnables,omitempty"`

	// Environments declares runtime configuration contexts.
	Environments []*Environment `yaml:"environments,omitempty"`

	// InterfaceBindings choose the provider of an interface that more than one
	// composed module implements.
	InterfaceBindings []*InterfaceBinding `yaml:"interface-bindings,omitempty"`

	// Extensions preserve declarations interpreted by the host, not Core.
	Extensions map[string]YAMLValue `yaml:",inline"`

	Path string `yaml:"path,omitempty"`

	// internal
	dir               string
	declarationPath   string
	declarationSHA256 string

	// helper
	layout Layout `yaml:"-"`

	// overlay is the machine-local codefly.local.yaml (if any) that maps modules
	// to where they physically live on this machine. nil when no overlay exists,
	// in which case module references resolve by committed config alone.
	overlay *LocalOverlay `yaml:"-"`

	// worktreeScan caches the one-time enumeration of local git checkouts under
	// the worktree container, so resolving several worktree-sourced modules in a
	// single load does not re-fork git across the whole tree per module.
	worktreeScan          []worktreeCheckout `yaml:"-"`
	worktreeScanned       bool               `yaml:"-"`
	composedWorkspaces    []*Workspace
	derivedModules        map[string]bool
	moduleDeclarationDirs map[string]string
	// memberRoles and memberOwners are the provenance of every composed
	// module (see Member): the role it was declared in and the workspace that
	// declared it. A module absent from both is the product's own.
	memberRoles  map[string]MemberRole
	memberOwners map[string]string

	// providerMemo is the last InterfaceProviders answer and what it was
	// computed from; guarded by providerMemoMu.
	providerMemo *providerMemo
}

func (workspace Workspace) MarshalYAML() (any, error) {
	if err := validateExtensionKeys(workspace, workspace.Extensions); err != nil {
		return nil, err
	}
	type resource Workspace
	if len(workspace.derivedModules) > 0 {
		workspace.Modules = workspace.authoredModules()
	}
	return resource(workspace), nil
}

func (workspace *Workspace) Proto(_ context.Context) (*basev1.Workspace, error) {
	proto := &basev1.Workspace{
		Name:        workspace.Name,
		Description: workspace.Description,
		Layout:      workspace.Layout,
	}
	if err := Validate(proto); err != nil {
		return nil, err
	}
	return proto, nil
}

func (workspace *Workspace) setDeclarationSource(file string, content []byte) error {
	absolute, err := filepath.Abs(file)
	if err != nil {
		return fmt.Errorf("resolve workspace declaration path: %w", err)
	}
	workspace.declarationPath = absolute
	workspace.declarationSHA256 = fmt.Sprintf("%x", sha256.Sum256(content))
	return nil
}

// DeclarationSource identifies the exact file bytes parsed for this workspace.
// It is load-time evidence, not a revalidation of the current file or a complete
// composition input identity. Programmatically constructed workspaces return empty values.
// The path is absolute and host-specific for local source revalidation; consumers
// must relativize it to their composition root before exporting diagnostics.
// This declaration digest is separate from value-free configuration origins.
func (workspace *Workspace) DeclarationSource() (file, sha256 string) {
	return workspace.declarationPath, workspace.declarationSHA256
}

// Dir is the directory of the
func (workspace *Workspace) Dir() string {
	if workspace.Path != "" {
		return path.Join(workspace.dir, workspace.Path)
	}
	return workspace.dir
}

func NewWorkspace(ctx context.Context, name string, layout string) (*Workspace, error) {
	w := wool.Get(ctx).In("New", wool.NameField(name))
	if err := validateResourcePathComponent("workspace", name); err != nil {
		return nil, w.Wrap(err)
	}
	workspace := &Workspace{Name: name, Layout: layout}
	_, err := workspace.Proto(ctx)
	if err != nil {
		return nil, w.Wrapf(err, "cannot validate  name")
	}
	return workspace, nil
}

// CreateWorkspace creates a new Workspace
func CreateWorkspace(ctx context.Context, action *actionsv1.NewWorkspace) (createdWorkspace *Workspace, result error) {
	if action == nil {
		return nil, wool.Get(ctx).In("CreateWorkspace").NewError("workspace action is nil")
	}
	w := wool.Get(ctx).In("CreateWorkspace", wool.NameField(action.Name), wool.DirField(action.Path))
	if err := validateResourcePathComponent("workspace", action.Name); err != nil {
		return nil, w.Wrap(err)
	}

	dir := path.Join(action.Path, action.Name)

	exists, err := shared.DirectoryExists(ctx, dir)
	if err != nil {
		return nil, w.Wrapf(err, "cannot check directory")
	}
	if exists {
		return nil, w.NewError(" directory already exists")
	}

	createdDir, err := shared.CheckDirectoryOrCreate(ctx, dir)
	if err != nil {
		return nil, w.Wrapf(err, "cannot create  directory")
	}
	if !createdDir {
		return nil, w.NewError("workspace directory %s already exists", dir)
	}
	defer func() {
		if result == nil || !createdDir {
			return
		}
		if err := os.RemoveAll(dir); err != nil {
			result = errors.Join(result, w.Wrapf(err, "cannot remove partial workspace directory"))
		}
	}()

	workspace, err := NewWorkspace(ctx, action.Name, action.Layout)
	if err != nil {
		return nil, w.Wrapf(err, "cannot create workspace")
	}
	workspace.WithDir(dir)

	// Create layout
	workspace.layout, err = NewLayout(ctx, workspace.Dir(), action.Layout, nil)
	if err != nil {
		return nil, w.Wrapf(err, "cannot create layout")
	}

	// Scaffold the workspace
	template := fmt.Sprintf("templates/workspace/%s", workspace.Layout)
	err = templates.CopyAndApply(ctx, shared.Embed(fs), template, workspace.dir, workspace)
	if err != nil {
		return nil, w.Wrapf(err, "cannot copy and apply template")
	}
	if workspace.Layout == LayoutKindFlat {
		_, err = workspace.WithRootModule(ctx)
		if err != nil {
			return nil, w.Wrapf(err, "cannot create module for flat")
		}
	}

	err = workspace.Save(ctx)
	if err != nil {
		return nil, w.Wrapf(err, "cannot save ")
	}

	return workspace, nil
}

func (workspace *Workspace) Save(ctx context.Context) error {
	return workspace.SaveToDirUnsafe(ctx, workspace.Dir())
}

func (workspace *Workspace) SaveToDirUnsafe(ctx context.Context, dir string) error {
	w := wool.Get(ctx).In("Save", wool.NameField(workspace.Name))
	w.Debug("modules", wool.SliceCountField(workspace.Modules))
	serialized, err := workspace.preSave(ctx)
	if err != nil {
		return w.Wrapf(err, "cannot pre-save ")
	}
	// The workspace file is edited in place by commands (agent-overrides pins,
	// added modules); the operator's comments around those edits survive.
	err = SaveToDirKeepingComments[Workspace](ctx, serialized, dir)
	if err != nil {
		return w.Wrapf(err, "cannot save ")
	}
	return nil
}

/*
Loaders
*/

// LoadWorkspaceFromDir loads a Workspace configuration from a directory
func LoadWorkspaceFromDir(ctx context.Context, dir string) (*Workspace, error) {
	w := wool.Get(ctx).In("LoadFromDir")
	var err error
	dir, err = shared.SolvePath(dir)
	if err != nil {
		return nil, w.Wrap(err)
	}
	ctx, err = enterWorkspaceComposition(ctx, dir)
	if err != nil {
		return nil, w.Wrap(err)
	}

	workspace, err := LoadFromDir[Workspace](ctx, dir)
	if err != nil {
		return nil, w.Wrap(err)
	}
	workspace.dir = dir

	err = workspace.postLoad(ctx)
	if err != nil {
		return nil, w.Wrap(err)
	}

	workspace.overlay, err = LoadLocalOverlay(ctx, workspace.Dir())
	if err != nil {
		return nil, w.Wrap(err)
	}
	selection, err := localsource.FromEnv(ctx)
	if err != nil {
		return nil, err
	}
	ctx = localsource.WithSelection(ctx, selection)
	if err := workspace.composeWorkspaces(ctx); err != nil {
		return nil, w.Wrap(err)
	}
	if selection != nil {
		workspace.selectedModules = make(map[string]*ModuleResolution)
		for _, ref := range workspace.Modules {
			if ref.Source == "" {
				continue
			}
			resolution, err := selectedModule(selection, ref)
			if err != nil {
				return nil, err
			}
			workspace.selectedModules[ref.Name] = resolution
		}
	}
	if err := workspace.validateSolutionGroups(); err != nil {
		return nil, w.Wrap(err)
	}
	return workspace, nil
}

func FindWorkspaceUp(ctx context.Context) (*Workspace, error) {
	cur, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	return FindWorkspaceUpFrom(ctx, cur)
}

// FindWorkspaceUpFrom loads the workspace owning dir, searching dir and up,
// without consulting the process working directory.
func FindWorkspaceUpFrom(ctx context.Context, from string) (*Workspace, error) {
	w := wool.Get(ctx).In("LoadFromPath", wool.DirField(from))
	dir, err := FindUpFrom[Workspace](ctx, from)
	if err != nil {
		return nil, err
	}
	if dir == nil {
		w.Debug("no  found from path")
		return nil, nil
	}
	return LoadWorkspaceFromDir(ctx, *dir)
}

// LoadModuleFromReference loads an module from a reference
func (workspace *Workspace) LoadModuleFromReference(ctx context.Context, ref *ModuleReference) (*Module, error) {
	if err := validateModuleReferencePath(ref); err != nil {
		return nil, wool.Get(ctx).In("Workspace::LoadModuleFromReference").Wrap(err)
	}
	w := wool.Get(ctx).In("Workspace::LoadModuleFromReference", wool.NameField(ref.Name))

	if workspace.Layout == LayoutKindFlat && ref.Name == workspace.Name {
		resolution, err := workspace.ResolveModule(ctx, ref)
		if err != nil {
			return nil, w.Wrap(err)
		}
		services := workspace.Services
		if len(resolution.Services) > 0 {
			// Applying an override sets PathOverride on the module's service
			// references, and in a flat workspace those references ARE the
			// workspace's committed service list. They are copied first so a
			// machine-local path is never written into the objects a later
			// Workspace.Save serializes back into workspace.codefly.yaml.
			services = copyServiceReferences(workspace.Services)
		}
		mod := &Module{
			Kind:               ModuleKind,
			Name:               workspace.Name,
			ServiceReferences:  services,
			JobReferences:      workspace.Jobs,
			RunnableReferences: workspace.Runnables,
			dir:                workspace.Dir(),
			flatWorkspace:      workspace,
			workspace:          workspace,
		}
		if err := mod.postLoad(ctx); err != nil {
			return nil, w.Wrapf(err, "cannot post-load flat module")
		}
		if err := applyServiceResolutions(ctx, mod, resolution); err != nil {
			return nil, w.Wrap(err)
		}
		return mod, nil
	}

	resolution, err := workspace.ResolveModule(ctx, ref)
	if err != nil {
		return nil, w.Wrap(err)
	}
	if resolution.Kind == ResolutionPinned {
		return nil, w.NewError("module <%s> resolves to a pinned artifact (source %q, version %q); pinned modules are pulled by the CLI, not loadable as a local checkout", ref.Name, resolution.Source, resolution.Version)
	}
	mod, err := LoadModuleFromDir(ctx, resolution.Dir)
	if err != nil {
		return nil, w.Wrapf(err, "cannot load module")
	}
	// The reference name is the module's workspace-local identity: dependency
	// wiring and service uniques key off it. When the reference carries an
	// explicit coordinate (source/module, a path override, or an overlay
	// directive), that coordinate — not the name — identifies which module is
	// composed, so the name is a free alias and the module's own declared name
	// may differ (e.g. renamed at its source without breaking consumers). Only a
	// bare-name reference, which locates the module purely by that name, is
	// silently inconsistent when the declared name differs, so reject just that
	// case rather than let the mismatch surface as a baffling "module not found".
	if !workspace.referenceIdentifiesByCoordinate(ref) && mod.Name != ref.Name {
		return nil, w.NewError("module referenced by bare name <%s> declares its own name <%s> in %s; either match the declared name or compose it under an alias with a source/module or path", ref.Name, mod.Name, resolution.Dir)
	}
	if err = applyServiceResolutions(ctx, mod, resolution); err != nil {
		return nil, w.Wrap(err)
	}
	if mod.agentOverrides, err = workspace.AgentOverrides(); err != nil {
		return nil, w.Wrap(err)
	}
	mod.adoptWorkspaceName(ref.Name)
	mod.workspace = workspace
	return mod, nil
}

// copyServiceReferences clones a reference list so that redirecting a service
// mutates the copy rather than the caller's own slice.
func copyServiceReferences(refs []*ServiceReference) []*ServiceReference {
	copied := make([]*ServiceReference, len(refs))
	for i, ref := range refs {
		clone := *ref
		copied[i] = &clone
	}
	return copied
}

// applyServiceResolutions redirects the module's own service references at the
// directories the overlay resolved them to. Pointing PathOverride at them is the
// whole plumbing: ServicePath, LoadServices and every consumer downstream read
// the override from there, so run, test, ci and doctor all see the same service.
func applyServiceResolutions(ctx context.Context, mod *Module, resolution *ModuleResolution) error {
	w := wool.Get(ctx).In("Workspace::applyServiceResolutions", wool.NameField(mod.Name))
	for _, name := range sortedKeys(resolution.Services) {
		service := resolution.Services[name]
		ref, err := mod.GetServiceReferences(name)
		if err != nil {
			return w.Wrap(err)
		}
		if ref == nil {
			return w.NewError("overlay overrides service <%s> of module <%s>, which declares no such service; it declares %s", name, mod.Name, strings.Join(declaredServiceNames(mod), ", "))
		}
		if service.Kind == ResolutionPinned {
			return w.NewError("service <%s> of module <%s> resolves to the module package at version %q; versioned service overrides are materialized by the CLI, not loadable as a local checkout", name, mod.Name, service.Version)
		}
		if err = CheckServiceOverrideContract(ctx, mod, ref, service.Dir); err != nil {
			return w.Wrap(err)
		}
		ref.PathOverride = &service.Dir
	}
	return nil
}

// CheckServiceOverrideContract refuses an override that is not the same service
// the module composed. The module's other services and its interface bind to the
// declared name, agent and endpoints, so an override that renames the service,
// swaps its agent, or drops an endpoint silently breaks wiring that the module
// itself still believes in. The agent VERSION is free to differ — running a
// service at a different agent version is a reason to override it.
//
// mod must be the module as it declares itself, loaded without overrides
// applied: the comparison is against the copy the module composed. It is
// exported so that a diagnostic reporting on an override and the load that
// refuses it cannot drift apart.
func CheckServiceOverrideContract(ctx context.Context, mod *Module, ref *ServiceReference, dir string) error {
	w := wool.Get(ctx).In("Workspace::checkServiceOverrideContract", wool.NameField(ref.Name))
	override, err := LoadFromDir[Service](ctx, dir)
	if err != nil {
		return w.Wrapf(err, "cannot load service override for <%s> of module <%s> from %s", ref.Name, mod.Name, dir)
	}
	declared, err := LoadFromDir[Service](ctx, mod.ServicePath(ctx, ref))
	if err != nil {
		return w.Wrapf(err, "cannot load the module's own copy of service <%s> to compare the override against", ref.Name)
	}
	if override.Name != ref.Name {
		return w.NewError("service override at %s declares name <%s>, but module <%s> composes it as <%s>", dir, override.Name, mod.Name, ref.Name)
	}
	if agentName(override) != agentName(declared) {
		return w.NewError("service override at %s runs agent <%s>, but module <%s> declares service <%s> on agent <%s>; a different agent is a different service", dir, agentName(override), mod.Name, ref.Name, agentName(declared))
	}
	if missing := missingEndpoints(declared, override); len(missing) > 0 {
		return w.NewError("service override at %s does not expose endpoints %s declared by module <%s> for service <%s>; it exposes %s",
			dir, strings.Join(missing, ", "), mod.Name, ref.Name, strings.Join(endpointNames(override), ", "))
	}
	return nil
}

// agentName reads a manifest's agent name. The override is a user-pointed
// directory, so its manifest may be missing the agent entirely; that reads as an
// empty name and mismatches the declared one.
func agentName(service *Service) string {
	if service.Agent == nil {
		return ""
	}
	return service.Agent.Name
}

// missingEndpoints lists the declared endpoint names the override does not
// expose. The override may expose more — adding an endpoint breaks nothing.
func missingEndpoints(declared, override *Service) []string {
	exposed := make(map[string]bool, len(override.Endpoints))
	for _, endpoint := range override.Endpoints {
		exposed[endpoint.Name] = true
	}
	var missing []string
	for _, endpoint := range declared.Endpoints {
		if !exposed[endpoint.Name] {
			missing = append(missing, endpoint.Name)
		}
	}
	return missing
}

// declaredServiceNames lists what the module does declare, so a typo'd override
// is answered with the choices rather than a bare rejection.
func declaredServiceNames(mod *Module) []string {
	names := make([]string, len(mod.ServiceReferences))
	for i, ref := range mod.ServiceReferences {
		names[i] = ref.Name
	}
	return names
}

func endpointNames(service *Service) []string {
	names := make([]string, len(service.Endpoints))
	for i, endpoint := range service.Endpoints {
		names[i] = endpoint.Name
	}
	return names
}

// referenceIdentifiesByCoordinate reports whether ref locates its module by an
// explicit coordinate — a source, a committed path override, or a local overlay
// directive — rather than by its bare name alone. The Module subpath is not a
// coordinate on its own: ResolveModule consults it only when a source or overlay
// worktree supplies the checkout root to join it onto, and ignores it otherwise,
// so a bare `module:` with no source still resolves purely by name. Treating it
// as a coordinate here would wrongly suppress the declared-name mismatch guard
// for exactly that name-only resolution.
func (workspace *Workspace) referenceIdentifiesByCoordinate(ref *ModuleReference) bool {
	if ref.Source != "" || ref.PathOverride != nil {
		return true
	}
	return workspace.overlay != nil && workspace.overlay.Resolve[ref.Name] != nil
}

// LoadModuleFromName loads an module from a name
func (workspace *Workspace) LoadModuleFromName(ctx context.Context, name string) (*Module, error) {
	w := wool.Get(ctx).In("Workspace::LoadModuleFromName", wool.NameField(name))
	if ref := workspace.moduleReference(name); ref != nil {
		return workspace.LoadModuleFromReference(ctx, ref)
	}
	var present []string
	for _, ref := range workspace.Modules {
		present = append(present, ref.Name)
	}
	return nil, w.NewError("cannot find module <%s> in  <%s>, present: %v", name, workspace.Name, present)
}

// LoadModules returns the modules in the
func (workspace *Workspace) LoadModules(ctx context.Context) ([]*Module, error) {
	w := wool.Get(ctx).In("Workspace::.LoadModules", wool.NameField(workspace.Name))
	var modules []*Module
	for _, ref := range workspace.Modules {
		mod, err := workspace.LoadModuleFromReference(ctx, ref)
		if err != nil {
			return nil, w.Wrapf(err, "cannot load module: <%s>", ref.Name)
		}
		modules = append(modules, mod)
	}
	return modules, nil
}

// ValidateServiceDependencies checks that no declarer — service, job, runnable
// or application — depends on an endpoint its module may not have: a private
// endpoint of another module, or any module's endpoint from a solution. It is
// the static, workspace-wide counterpart to Module.ValidateInterface: the
// interface guards the producing side, this guards the consuming side. Handing
// a consumer a dependency's address goes through
// ResolveDependencyNetworkMappings, which applies the same verdict with the
// same provenance as it selects, so the run and deploy paths cannot permit
// what this refuses or refuse what this permits. This pass is the wider one:
// it judges every declared edge whatever stage its kind constrains, including
// edges that inject no address and so are never resolved.
func (workspace *Workspace) ValidateServiceDependencies(ctx context.Context) error {
	w := wool.Get(ctx).In("Workspace::ValidateServiceDependencies", wool.NameField(workspace.Name))
	modules, err := workspace.LoadModules(ctx)
	if err != nil {
		return w.Wrap(err)
	}
	if err := validateModuleDependencyVisibility(ctx, modules, admitsEveryDependency); err != nil {
		return w.Wrap(err)
	}
	return nil
}

// admitsEveryDependency validates a dependency whatever stage its kind
// constrains. The workspace-wide pass uses it: a lint over every pinned module
// has no stage to scope to, so it judges every declared edge.
func admitsEveryDependency(*ServiceDependency) bool { return true }

// validateModuleDependencyVisibility is the shared body of the visibility pass.
// The workspace-wide pass runs it over every pinned module and a stage runs it
// over its closure; scoping is the only difference between them. admits must
// select the same dependencies that selected the module set, or an edge's
// verdict turns on whether some unrelated module happened to be loaded
// alongside it.
func validateModuleDependencyVisibility(ctx context.Context, modules []*Module, admits func(*ServiceDependency) bool) error {
	w := wool.Get(ctx).In("resources.validateModuleDependencyVisibility")
	byName := make(map[string]*Module, len(modules))
	for _, mod := range modules {
		byName[mod.Name] = mod
	}
	for _, mod := range modules {
		declarers, err := mod.LoadDependencyDeclarers(ctx)
		if err != nil {
			return w.Wrap(err)
		}
		for _, declarer := range declarers {
			for _, dep := range declarer.Dependencies {
				if !admits(dep) {
					continue
				}
				producerModule := dep.Module
				if producerModule == "" {
					producerModule = mod.Name
				}
				// Whether the producer module and service exist is the
				// dependency resolver's concern, so an unresolvable producer is
				// skipped rather than reported here. Real load failures (e.g.
				// malformed config) still propagate.
				producerMod, ok := byName[producerModule]
				if !ok {
					continue
				}
				producer, err := producerMod.LoadServiceFromName(ctx, dep.Name)
				if err != nil {
					var notFound *shared.ErrorResourceNotFound
					if errors.As(err, &notFound) {
						continue
					}
					return w.Wrap(err)
				}
				producerEndpoints, err := producer.DependencyEndpoints()
				if err != nil {
					return w.Wrap(err)
				}
				if err := ValidateServiceDependencyEndpoints(dep, producerEndpoints); err != nil {
					return w.Wrap(err)
				}
				if err := ValidateDependencyPrerequisite(dep, producerEndpoints); err != nil {
					return w.Wrap(err)
				}
				// The one verdict, with the composition that carries this module
				// as the provenance of both ends: a module loaded outside a
				// composition has none, and the verdict refuses to judge without.
				if _, err := ConsumedDependencyEndpoints(mod.workspace, mod.Name, dep, producerEndpoints); err != nil {
					return w.Wrapf(err, "%s %s/%s", declarer.Kind, mod.Name, declarer.Name)
				}
			}
		}
	}
	return nil
}

// ModulesNames returns the names of the modules in the
func (workspace *Workspace) ModulesNames() []string {
	var names []string
	for _, app := range workspace.Modules {
		names = append(names, app.Name)
	}
	return names
}

// ModulePath returns the absolute path of an module
// Cases for Reference.Dir
// nil: relative path to  with name
// rel: relative path
// /abs: absolute path
func (workspace *Workspace) ModulePath(ctx context.Context, ref *ModuleReference) string {
	if r := workspace.selectedModules[ref.Name]; r != nil {
		return r.Dir
	}
	w := wool.Get(ctx).In("Workspace::ModulePath", wool.Field("module ref", ref))
	if ref.PathOverride == nil {
		p := workspace.layout.ModulePath(ref.Name)
		w.Trace("no path override", wool.Path(p))
		return p
	}
	if filepath.IsAbs(*ref.PathOverride) {
		return *ref.PathOverride
	}
	return path.Join(workspace.Dir(), *ref.PathOverride)
}

// postLoad ensures the workspace is valid after loading
func (workspace *Workspace) postLoad(ctx context.Context) error {
	w := wool.Get(ctx).In("Workspace::postLoad", wool.NameField(workspace.Name))
	_, err := workspace.Proto(ctx)
	if err != nil {
		return w.Wrapf(err, "cannot validate proto")
	}
	if err := workspace.validatePaths(); err != nil {
		return w.Wrapf(err, "invalid workspace path data")
	}
	for _, env := range workspace.Environments {
		if env == nil {
			return w.NewError("workspace declares an empty environment entry")
		}
	}
	if workspace.Layout == LayoutKindFlat {
		// A flat workspace IS one module, named after itself, so the derived
		// list replaces whatever was declared. REFUSE a declared list rather
		// than overwriting it: the two disagree about what the composition
		// carries, and since core#721 every judged edge asks exactly that, so
		// a silent replacement answers a question with a module nobody wrote.
		// A reader who declared `modules:` here and watched judging refuse an
		// edge between modules that are plainly listed has no way to see why.
		if len(workspace.Modules) > 0 {
			declared := make([]string, 0, len(workspace.Modules))
			for _, ref := range workspace.Modules {
				if ref != nil {
					declared = append(declared, ref.Name)
				}
			}
			if len(declared) != 1 || !ReferenceMatch(declared[0], workspace.Name) {
				return w.NewError("workspace %q declares layout %q and modules [%s]: a flat workspace is one module named after itself, so it may declare no module list, or only %q; use layout %q to carry modules of other names",
					workspace.Name, LayoutKindFlat, strings.Join(declared, ", "), workspace.Name, LayoutKindModules)
			}
		}
		workspace.Modules = []*ModuleReference{{Name: workspace.Name}}

		// Backward compat: migrate from module.codefly.yaml if it exists
		moduleFile := path.Join(workspace.Dir(), ModuleConfigurationName)
		if ok, _ := shared.FileExists(ctx, moduleFile); ok {
			if refuse, _ := ctx.Value(workspaceMigrationRefusalKey{}).(bool); refuse {
				return w.NewError("workspace %q has a legacy %s pending migration; inspection refuses before rewriting workspace files", workspace.Dir(), ModuleConfigurationName)
			}
			mod, loadErr := LoadFromDir[Module](ctx, workspace.Dir())
			if loadErr != nil {
				return w.Wrapf(loadErr, "cannot load legacy module for migration")
			}
			if pathErr := mod.validatePaths(); pathErr != nil {
				return w.Wrapf(pathErr, "legacy module contains invalid path data")
			}

			referenceConflict := hasReferenceConflict(workspace.Services, mod.ServiceReferences) ||
				hasReferenceConflict(workspace.Jobs, mod.JobReferences) ||
				hasReferenceConflict(workspace.Runnables, mod.RunnableReferences)
			servicesBefore := len(workspace.Services)
			jobsBefore := len(workspace.Jobs)
			runnablesBefore := len(workspace.Runnables)
			workspace.Services = mergeReferences(workspace.Services, mod.ServiceReferences)
			workspace.Jobs = mergeReferences(workspace.Jobs, mod.JobReferences)
			workspace.Runnables = mergeReferences(workspace.Runnables, mod.RunnableReferences)
			if pathErr := workspace.validatePaths(); pathErr != nil {
				return w.Wrapf(pathErr, "migrated workspace contains invalid path data")
			}
			changed := len(workspace.Services) != servicesBefore || len(workspace.Jobs) != jobsBefore ||
				len(workspace.Runnables) != runnablesBefore
			if changed {
				// Persist the complete destination before deleting the only legacy
				// copy. SaveToDir uses an atomic temp+rename write, so a crash leaves
				// either the old workspace plus module or the complete new workspace.
				clean := workspace.Clone()
				clean.Modules = nil
				if saveErr := SaveToDir[Workspace](ctx, clean, workspace.Dir()); saveErr != nil {
					return w.Wrapf(saveErr, "cannot save workspace after migration")
				}
				w.Info("migrated legacy module references into workspace",
					wool.Field("services", len(workspace.Services)-servicesBefore),
					wool.Field("jobs", len(workspace.Jobs)-jobsBefore),
					wool.Field("runnables", len(workspace.Runnables)-runnablesBefore))
			}

			// These fields have no representation in a flat Workspace. Keep the
			// legacy file so an automatic load can never discard them; an explicit
			// migration can decide where they belong.
			if referenceConflict || legacyModuleHasUnrepresentableData(mod) {
				w.Warn("legacy module contains data that cannot be represented in a flat workspace; keeping module.codefly.yaml")
			} else if removeErr := os.Remove(moduleFile); removeErr != nil {
				return w.Wrapf(removeErr, "cannot remove migrated legacy module")
			}
		}
	}
	workspace.layout, err = NewLayout(context.Background(), workspace.Dir(), workspace.Layout, nil)
	if err != nil {
		return w.Wrapf(err, "cannot create layout")
	}
	if err := workspace.validateRunProfiles(ctx); err != nil {
		return w.Wrapf(err, "invalid run profiles")
	}
	return nil
}

func optionalPathValue(path *string) string {
	if path == nil {
		return ""
	}
	return *path
}

// pathReference is what a module-level reference contributes to the flat
// migration: its name and where it points.
type pathReference interface {
	*ServiceReference | *JobReference | *RunnableReference
	referenceName() string
	referencePathOverride() *string
}

func (ref *ServiceReference) referenceName() string           { return ref.Name }
func (ref *ServiceReference) referencePathOverride() *string  { return ref.PathOverride }
func (ref *JobReference) referenceName() string               { return ref.Name }
func (ref *JobReference) referencePathOverride() *string      { return ref.PathOverride }
func (ref *RunnableReference) referenceName() string          { return ref.Name }
func (ref *RunnableReference) referencePathOverride() *string { return ref.PathOverride }

func hasReferenceConflict[T pathReference](current, legacy []T) bool {
	paths := make(map[string]string, len(current))
	for _, ref := range current {
		if ref != nil {
			paths[ref.referenceName()] = optionalPathValue(ref.referencePathOverride())
		}
	}
	for _, ref := range legacy {
		if ref == nil {
			continue
		}
		if path, exists := paths[ref.referenceName()]; exists && path != optionalPathValue(ref.referencePathOverride()) {
			return true
		}
	}
	return false
}

func mergeReferences[T pathReference](current, legacy []T) []T {
	seen := make(map[string]struct{}, len(current))
	for _, ref := range current {
		if ref != nil {
			seen[ref.referenceName()] = struct{}{}
		}
	}
	for _, ref := range legacy {
		if ref == nil {
			continue
		}
		if _, exists := seen[ref.referenceName()]; exists {
			continue
		}
		current = append(current, ref)
		seen[ref.referenceName()] = struct{}{}
	}
	return current
}

func legacyModuleHasUnrepresentableData(mod *Module) bool {
	return mod.Description != "" || mod.PathOverride != nil || mod.Interface != nil || mod.Agent != nil || len(mod.ApplicationReferences) > 0
}

func (workspace *Workspace) preSave(ctx context.Context) (*Workspace, error) {
	w := wool.Get(ctx).In("preSave", wool.NameField(workspace.Name))
	_, err := workspace.Proto(ctx)
	if err != nil {
		return nil, w.Wrapf(err, "cannot validate proto")
	}
	if err := workspace.validatePaths(); err != nil {
		return nil, w.Wrapf(err, "invalid workspace path data")
	}
	if err := workspace.validateRunProfiles(ctx); err != nil {
		return nil, w.Wrapf(err, "invalid run profiles")
	}
	serialized := workspace.Clone()
	if workspace.Layout == LayoutKindFlat {
		serialized.Modules = nil
		// Clear the redundant Module field from ServiceReferences for flat layout
		// (Module is implied to be the workspace). Clone() is a shallow copy, so the
		// ServiceReference pointers are shared with the in-memory workspace — copy each
		// reference before blanking it to avoid corrupting the original.
		cleaned := make([]*ServiceReference, len(serialized.Services))
		for i, ref := range serialized.Services {
			cp := *ref
			cp.Module = ""
			cleaned[i] = &cp
		}
		serialized.Services = cleaned
		// For non-flat layouts, don't serialize Services
	} else {
		serialized.Services = nil
	}
	return serialized, nil
}

// ExistsModule returns true if the module exists in the
func (workspace *Workspace) ExistsModule(name string) bool {
	for _, app := range workspace.Modules {
		if app.Name == name {
			return true
		}
	}
	return false
}

// AddModuleReference adds an module to the
func (workspace *Workspace) AddModuleReference(modRef *ModuleReference) error {
	if err := validateModuleReferencePath(modRef); err != nil {
		return err
	}
	for _, mod := range workspace.Modules {
		if mod.Name == modRef.Name {
			return nil
		}
	}
	workspace.Modules = append(workspace.Modules, modRef)
	return nil
}

// DeleteModule deletes an module from the
func (workspace *Workspace) DeleteModule(ctx context.Context, name string) error {
	w := wool.Get(ctx).In(".DeleteModule")
	if workspace.derivedModules[name] {
		return w.NewError("module <%s> is composed; change its owning workspace or solution declaration", name)
	}
	if !workspace.ExistsModule(name) {
		return w.NewError("module <%s> does not exist in  <%s>", name, workspace.Name)
	}
	var modRefs []*ModuleReference
	for _, modRef := range workspace.Modules {
		if modRef.Name != name {
			modRefs = append(modRefs, modRef)
		}
	}
	workspace.Modules = modRefs
	return workspace.Save(ctx)
}

// DeleteServiceDependencies deletes all service dependencies from a
func (workspace *Workspace) DeleteServiceDependencies(ctx context.Context, ref *ServiceReference) error {
	w := wool.Get(ctx).In("configurations.DeleteService", wool.NameField(ref.String()))
	mods, err := workspace.LoadModules(ctx)
	if err != nil {
		return w.Wrapf(err, "cannot load services")
	}
	for _, mod := range mods {
		err = mod.DeleteServiceDependencies(ctx, ref)
		if err != nil {
			return w.Wrapf(err, "cannot delete service dependencies")
		}
	}

	return nil
}

// LoadService loads a service from a reference
func (workspace *Workspace) LoadService(ctx context.Context, input *ServiceWithModule) (*Service, error) {
	w := wool.Get(ctx).In("Workspace::LoadService", wool.NameField(input.Name))
	mod, err := workspace.LoadModuleFromName(ctx, input.Module)
	if err != nil {
		return nil, w.Wrapf(err, "cannot load module")
	}
	return mod.LoadServiceFromName(ctx, input.Name)
}

func Reload(ctx context.Context, workspace *Workspace) (*Workspace, error) {
	return LoadWorkspaceFromDir(ctx, workspace.Dir())
}

// FindEnvironment looks up a declared environment by name. Returns nil
// if the workspace declares no environments or the name doesn't match.
//
// Callers (cli/cmd/deploy, cli/cmd/build) treat a nil return as "fall
// back to legacy behavior" (bare-name env, hardcoded kubeconfig /
// registry defaults). That preserves backward-compat with workspace
// YAMLs that haven't been updated to declare environments.
//
// "local" is returned synthetically (LocalEnvironment) when not
// declared, so single-env dev workspaces don't have to add YAML
// boilerplate just to keep working.
func (workspace *Workspace) FindEnvironment(name string) *Environment {
	for _, env := range workspace.Environments {
		if env.Name == name {
			return env
		}
	}
	if name == "local" {
		return LocalEnvironment()
	}
	return nil
}

func (workspace *Workspace) LoadServices(ctx context.Context) ([]*Service, error) {
	w := wool.Get(ctx).In("Workspace.LoadServices")
	refs, err := workspace.LoadServiceWithModules(ctx)
	if err != nil {
		return nil, w.Wrapf(err, "cannot load service references")
	}
	var services []*Service
	for _, ref := range refs {
		svc, err := workspace.LoadService(ctx, ref)
		if err != nil {
			return nil, w.Wrapf(err, "cannot load service: %s", ref.Name)
		}
		services = append(services, svc)
	}
	return services, nil
}

func (workspace *Workspace) LoadServiceWithModules(ctx context.Context) ([]*ServiceWithModule, error) {
	w := wool.Get(ctx).In("Workspace.LoadServices")
	var services []*ServiceWithModule
	for _, modRef := range workspace.Modules {
		mod, err := workspace.LoadModuleFromReference(ctx, modRef)
		if err != nil {
			return nil, w.Wrapf(err, "cannot load module")
		}
		for _, svc := range mod.ServiceReferences {
			services = append(services, &ServiceWithModule{Name: svc.Name, Module: mod.Name})
		}
	}
	return services, nil
}

type NonUniqueServiceNameError struct {
	name string
}

func (n NonUniqueServiceNameError) Error() string {
	return fmt.Sprintf("service name %s is not unique in ", n.name)
}

// FindUniqueServiceAndModuleByName finds a service by name
// returns ResourceNotFound error if not found
func (workspace *Workspace) FindUniqueServiceAndModuleByName(ctx context.Context, name string) (*ServiceWithModule, error) {
	w := wool.Get(ctx).In("Workspace::FindUniqueServiceByName", wool.NameField(name))
	svcRef, err := ParseServiceWithOptionalModule(name)
	if err != nil {
		return nil, w.Wrapf(err, "cannot parse service name")
	}
	if svcRef.Module != "" {
		return svcRef, nil
	}
	// We look at all the services and check if the name is unique
	var found *ServiceWithModule
	svcs, err := workspace.LoadServiceWithModules(ctx)
	if err != nil {
		return nil, w.Wrapf(err, "cannot load services")
	}
	for _, s := range svcs {
		if s.Name == svcRef.Name {
			if found != nil {
				return nil, NonUniqueServiceNameError{name}
			}
			found = s
		}
	}
	if found == nil {
		return nil, shared.NewErrorResourceNotFound("service", name)
	}
	return found, nil
}

// FindUniqueServiceByName finds a service by name
// returns ResourceNotFound error if not found
func (workspace *Workspace) FindUniqueServiceByName(ctx context.Context, name string) (*Service, error) {
	w := wool.Get(ctx).In("Workspace::FindUniqueServiceByName", wool.NameField(name))
	unique, err := workspace.FindUniqueServiceAndModuleByName(ctx, name)
	if err != nil {
		return nil, w.Wrapf(err, "cannot find unique service")
	}
	mod, err := workspace.LoadModuleFromName(ctx, unique.Module)
	if err != nil {
		return nil, w.Wrapf(err, "cannot load module")
	}
	svc, err := mod.LoadServiceFromName(ctx, unique.Name)
	if err != nil {
		return nil, w.Wrapf(err, "cannot load service")
	}
	return svc, nil

}

// FindUniqueModuleServiceByName finds a service by name
// returns ResourceNotFound error if not found
func (workspace *Workspace) FindUniqueModuleServiceByName(ctx context.Context, name string) (*Service, *Module, error) {
	w := wool.Get(ctx).In("Workspace::FindUniqueServiceByName", wool.NameField(name))
	unique, err := workspace.FindUniqueServiceAndModuleByName(ctx, name)
	if err != nil {
		return nil, nil, w.Wrapf(err, "cannot find unique service")
	}
	mod, err := workspace.LoadModuleFromName(ctx, unique.Module)
	if err != nil {
		return nil, nil, w.Wrapf(err, "cannot load module")
	}
	svc, err := mod.LoadServiceFromName(ctx, unique.Name)
	if err != nil {
		return nil, nil, w.Wrapf(err, "cannot load service")
	}
	return svc, mod, nil

}

// Valid checks if the workspace is valid
func (workspace *Workspace) Valid() error {
	if workspace.layout == nil {
		return fmt.Errorf("layout is nil")
	}
	return nil
}

// WithDir sets the directory of the workspace
func (workspace *Workspace) WithDir(dir string) {
	workspace.dir = dir
}

// RootModule only applies to Flat layout
func (workspace *Workspace) RootModule(ctx context.Context) (*Module, error) {
	w := wool.Get(ctx).In("Workspace.RootModule")
	if workspace.Layout != LayoutKindFlat {
		return nil, w.NewError("root module only applies to flat layout")
	}
	return workspace.LoadModuleFromName(ctx, workspace.Name)
}

// Clone returns a copy of the workspace
func (workspace *Workspace) Clone() *Workspace {
	clone := *workspace
	return &clone
}

func (workspace *Workspace) RelativeDir(service *Service) (string, error) {
	return filepath.Rel(workspace.Dir(), service.Dir())
}
