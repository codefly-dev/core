package resources

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
)

type RunProfile struct {
	ExcludeDependencies            []string `yaml:"exclude-dependencies,omitempty"`
	ExcludeWorkspaceConfigurations []string `yaml:"exclude-workspace-configurations,omitempty"`
	// Runtime selects the runtime context of the run's services: a default,
	// by agent, and by service (`module/service` or an unambiguous name). It is
	// the shared, named form of what preferences.codefly.yaml says for one
	// developer, and a run's own selection outranks that file.
	Runtime *RuntimePreferences `yaml:"runtime,omitempty"`
}

type runProfileInventory struct {
	services                map[string]struct{}
	agents                  map[string]struct{}
	servicesByName          map[string][]string
	workspaceConfigurations map[string]struct{}
}

func (workspace *Workspace) ResolveRunProfile(ctx context.Context, name string, explicit RunProfile) (RunProfile, error) {
	selected := RunProfile{}
	// A blank selection (empty or whitespace-only) means "no named profile"; it
	// still composes with any explicit exclusions the caller passes. Normalizing
	// once here also lets a name with surrounding whitespace match its profile.
	if name = strings.TrimSpace(name); name != "" {
		var ok bool
		selected, ok = workspace.RunProfiles[name]
		if !ok {
			return RunProfile{}, fmt.Errorf("run profile %q is not declared", name)
		}
	}

	combined := RunProfile{
		ExcludeDependencies: append(
			append([]string(nil), selected.ExcludeDependencies...),
			explicit.ExcludeDependencies...,
		),
		ExcludeWorkspaceConfigurations: append(
			append([]string(nil), selected.ExcludeWorkspaceConfigurations...),
			explicit.ExcludeWorkspaceConfigurations...,
		),
	}
	for _, layer := range []*RuntimePreferences{selected.Runtime, explicit.Runtime} {
		if err := validateRuntimeSelection(layer); err != nil {
			return RunProfile{}, err
		}
	}
	// A selection that names a service or an agent is checked against the
	// composition; one that only sets a default names nothing to check.
	namesServices := func(layer *RuntimePreferences) bool {
		return layer != nil && (len(layer.ByService) > 0 || len(layer.ByAgent) > 0)
	}
	if len(combined.ExcludeDependencies) == 0 && len(combined.ExcludeWorkspaceConfigurations) == 0 &&
		!namesServices(selected.Runtime) && !namesServices(explicit.Runtime) {
		combined.Runtime = mergeRuntimeSelections(selected.Runtime, explicit.Runtime)
		return combined, nil
	}

	inventory, err := workspace.loadRunProfileInventory(ctx)
	if err != nil {
		return RunProfile{}, err
	}
	resolved, err := inventory.resolve(combined)
	if err != nil {
		return RunProfile{}, err
	}
	// Each layer is canonicalized before the two are merged: the profile may
	// say `accounts` where the run says `users/accounts`, and that is one
	// service, on which the run's word wins.
	layers := make([]*RuntimePreferences, 0, 2)
	for _, layer := range []*RuntimePreferences{selected.Runtime, explicit.Runtime} {
		canonical, err := inventory.canonicalRuntime(layer)
		if err != nil {
			return RunProfile{}, err
		}
		layers = append(layers, canonical)
	}
	resolved.Runtime = mergeRuntimeSelections(layers[0], layers[1])
	return resolved, nil
}

// validateRunProfiles checks each declared profile's SHAPE at load: a non-empty
// name, and every exclusion a non-empty, well-formed reference. It deliberately
// does not check that the references exist. That needs the service inventory,
// and a composition of pinned modules has none until the CLI has materialized
// them — which happens after this load, so an inventory check here refused every
// such workspace at load, `doctor` included. ResolveRunProfile checks the
// references at run time, once the composition is loadable, and is where an
// unknown service or workspace configuration is reported.
func (workspace *Workspace) validateRunProfiles(_ context.Context) error {
	names := make([]string, 0, len(workspace.RunProfiles))
	for name := range workspace.RunProfiles {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("run profile name cannot be empty")
		}
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		profile := workspace.RunProfiles[name]
		for _, dependency := range profile.ExcludeDependencies {
			if strings.TrimSpace(dependency) == "" {
				return fmt.Errorf("run profile %q: an excluded dependency cannot be empty", name)
			}
			if _, err := ParseServiceWithOptionalModule(strings.TrimSpace(dependency)); err != nil {
				return fmt.Errorf("run profile %q: excluded dependency %q: %w", name, dependency, err)
			}
		}
		for _, configuration := range profile.ExcludeWorkspaceConfigurations {
			if strings.TrimSpace(configuration) == "" {
				return fmt.Errorf("run profile %q: an excluded workspace configuration cannot be empty", name)
			}
		}
		if err := validateRuntimeSelection(profile.Runtime); err != nil {
			return fmt.Errorf("run profile %q: %w", name, err)
		}
	}
	return nil
}

func (workspace *Workspace) loadRunProfileInventory(ctx context.Context) (*runProfileInventory, error) {
	services, err := workspace.LoadServices(ctx)
	if err != nil {
		return nil, fmt.Errorf("cannot load services for run profiles: %w", err)
	}

	inventory := &runProfileInventory{
		services:                make(map[string]struct{}, len(services)),
		agents:                  make(map[string]struct{}),
		servicesByName:          make(map[string][]string),
		workspaceConfigurations: make(map[string]struct{}),
	}
	for _, service := range services {
		identity, err := service.Identity()
		if err != nil {
			return nil, fmt.Errorf("cannot identify service for run profiles: %w", err)
		}
		unique := identity.Unique()
		inventory.services[unique] = struct{}{}
		if service.Agent != nil && service.Agent.Name != "" {
			inventory.agents[service.Agent.Name] = struct{}{}
		}
		inventory.servicesByName[identity.Name] = append(inventory.servicesByName[identity.Name], unique)
		for _, configuration := range service.WorkspaceConfigurationDependencies {
			inventory.workspaceConfigurations[configuration] = struct{}{}
		}
	}
	for name := range inventory.servicesByName {
		slices.Sort(inventory.servicesByName[name])
	}
	return inventory, nil
}

func (inventory *runProfileInventory) resolve(profile RunProfile) (RunProfile, error) {
	dependencies := make(map[string]struct{}, len(profile.ExcludeDependencies))
	for _, dependency := range profile.ExcludeDependencies {
		canonical, err := inventory.resolveService(dependency)
		if err != nil {
			return RunProfile{}, err
		}
		dependencies[canonical] = struct{}{}
	}

	configurations := make(map[string]struct{}, len(profile.ExcludeWorkspaceConfigurations))
	for _, configuration := range profile.ExcludeWorkspaceConfigurations {
		configuration = strings.TrimSpace(configuration)
		if _, ok := inventory.workspaceConfigurations[configuration]; !ok {
			return RunProfile{}, fmt.Errorf("unknown workspace configuration %q", configuration)
		}
		configurations[configuration] = struct{}{}
	}

	resolved := RunProfile{
		ExcludeDependencies:            make([]string, 0, len(dependencies)),
		ExcludeWorkspaceConfigurations: make([]string, 0, len(configurations)),
	}
	for dependency := range dependencies {
		resolved.ExcludeDependencies = append(resolved.ExcludeDependencies, dependency)
	}
	for configuration := range configurations {
		resolved.ExcludeWorkspaceConfigurations = append(resolved.ExcludeWorkspaceConfigurations, configuration)
	}
	slices.Sort(resolved.ExcludeDependencies)
	slices.Sort(resolved.ExcludeWorkspaceConfigurations)
	return resolved, nil
}

// canonicalRuntime names every service of a runtime selection by its
// `module/service`, the one key a run looks a service up by. Two references to
// one service that disagree are refused: neither is the more specific.
func (inventory *runProfileInventory) canonicalRuntime(layer *RuntimePreferences) (*RuntimePreferences, error) {
	if layer == nil {
		return nil, nil
	}
	canonical := &RuntimePreferences{Default: layer.Default, ByAgent: layer.ByAgent}
	// An agent no service of the composition uses selects nothing. Said, not
	// skipped: a mistyped agent name would otherwise leave every service on
	// the context the run was launched with, and nothing would say so.
	for _, agent := range slices.Sorted(maps.Keys(layer.ByAgent)) {
		if _, used := inventory.agents[agent]; !used {
			return nil, fmt.Errorf("unknown agent %q: no service of this composition uses it (agents in use: %s)",
				agent, strings.Join(slices.Sorted(maps.Keys(inventory.agents)), ", "))
		}
	}
	if len(layer.ByService) > 0 {
		canonical.ByService = make(map[string]string, len(layer.ByService))
	}
	// Sorted, so a disagreement is reported the same way every time rather
	// than by map order.
	for _, reference := range slices.Sorted(maps.Keys(layer.ByService)) {
		unique, err := inventory.resolveService(reference)
		if err != nil {
			return nil, err
		}
		selected := layer.ByService[reference]
		if previous, ok := canonical.ByService[unique]; ok && previous != selected {
			return nil, fmt.Errorf("service %q is given two runtime contexts: %q and %q", unique, previous, selected)
		}
		canonical.ByService[unique] = selected
	}
	return canonical, nil
}

// mergeRuntimeSelections layers a run's explicit selection over its profile's:
// the explicit default replaces the profile's, and an explicit agent or service
// entry replaces the profile's entry for the same key. Nil when neither says
// anything.
func mergeRuntimeSelections(profile, explicit *RuntimePreferences) *RuntimePreferences {
	if profile == nil && explicit == nil {
		return nil
	}
	merged := &RuntimePreferences{}
	for _, layer := range []*RuntimePreferences{profile, explicit} {
		if layer == nil {
			continue
		}
		if layer.Default != "" {
			merged.Default = layer.Default
		}
		for agent, selected := range layer.ByAgent {
			if merged.ByAgent == nil {
				merged.ByAgent = map[string]string{}
			}
			merged.ByAgent[agent] = selected
		}
		for service, selected := range layer.ByService {
			if merged.ByService == nil {
				merged.ByService = map[string]string{}
			}
			merged.ByService[strings.TrimSpace(service)] = selected
		}
	}
	return merged
}

// validateRuntimeSelection checks a runtime selection's shape: every context is
// one a run can take, and every agent and service it names is named. Whether a
// service exists is ResolveRunProfile's question, for the reason
// validateRunProfiles gives.
func validateRuntimeSelection(runtime *RuntimePreferences) error {
	if runtime == nil {
		return nil
	}
	check := func(what, selected string) error {
		if !slices.Contains(RuntimeContexts(), selected) {
			return fmt.Errorf("%s: unknown runtime context %q (one of %s)", what, selected, strings.Join(RuntimeContexts(), ", "))
		}
		return nil
	}
	if runtime.Default != "" {
		if err := check("runtime default", runtime.Default); err != nil {
			return err
		}
	}
	for _, agent := range slices.Sorted(maps.Keys(runtime.ByAgent)) {
		if strings.TrimSpace(agent) == "" {
			return fmt.Errorf("a runtime selection by agent cannot name an empty agent")
		}
		if err := check(fmt.Sprintf("runtime for agent %q", agent), runtime.ByAgent[agent]); err != nil {
			return err
		}
	}
	for _, service := range slices.Sorted(maps.Keys(runtime.ByService)) {
		if strings.TrimSpace(service) == "" {
			return fmt.Errorf("a runtime selection by service cannot name an empty service")
		}
		if _, err := ParseServiceWithOptionalModule(strings.TrimSpace(service)); err != nil {
			return fmt.Errorf("runtime for service %q: %w", service, err)
		}
		if err := check(fmt.Sprintf("runtime for service %q", service), runtime.ByService[service]); err != nil {
			return err
		}
	}
	return nil
}

// RuntimeContextFor is the runtime context this profile selects for a service,
// named by its canonical `module/service` as ResolveRunProfile leaves it:
// by service, then by agent, then the default, then fallback.
func (profile RunProfile) RuntimeContextFor(service, agent, fallback string) string {
	return (&UserPreferences{Runtime: profile.Runtime}).RuntimeContextFor(service, agent, fallback)
}

func (inventory *runProfileInventory) resolveService(reference string) (string, error) {
	reference = strings.TrimSpace(reference)
	service, err := ParseServiceWithOptionalModule(reference)
	if err != nil {
		return "", err
	}
	if service.Module != "" {
		unique := service.Unique()
		if _, ok := inventory.services[unique]; !ok {
			return "", fmt.Errorf("unknown service %q", reference)
		}
		return unique, nil
	}

	candidates := inventory.servicesByName[service.Name]
	switch len(candidates) {
	case 0:
		return "", fmt.Errorf("unknown service %q", reference)
	case 1:
		return candidates[0], nil
	default:
		return "", fmt.Errorf("service %q is ambiguous: %s", reference, strings.Join(candidates, ", "))
	}
}
