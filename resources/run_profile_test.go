package resources_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/core/architecture"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceRunProfilesResolveAndRoundTrip(t *testing.T) {
	ctx := context.Background()
	fixture := "testdata/workspaces/run-profiles"
	workspace, err := resources.LoadWorkspaceFromDir(ctx, fixture)
	require.NoError(t, err)

	local, err := workspace.ResolveRunProfile(ctx, "local", resources.RunProfile{})
	require.NoError(t, err)
	require.Equal(t, resources.RunProfile{
		ExcludeDependencies:            []string{"users/accounts"},
		ExcludeWorkspaceConfigurations: []string{"internal-auth"},
	}, local)

	saas, err := workspace.ResolveRunProfile(ctx, "saas", resources.RunProfile{})
	require.NoError(t, err)
	require.Equal(t, resources.RunProfile{}, saas)

	composed, err := workspace.ResolveRunProfile(ctx, "local", resources.RunProfile{
		ExcludeDependencies:            []string{"postgres", "users/accounts"},
		ExcludeWorkspaceConfigurations: []string{"forge-edge-auth", "internal-auth"},
	})
	require.NoError(t, err)
	require.Equal(t, resources.RunProfile{
		ExcludeDependencies:            []string{"storage/postgres", "users/accounts"},
		ExcludeWorkspaceConfigurations: []string{"forge-edge-auth", "internal-auth"},
	}, composed)

	assertRunComposition(t, ctx, workspace, local, []architecture.Service{{Unique: "storage/postgres"}})
	assertRunComposition(t, ctx, workspace, saas, []architecture.Service{
		{Unique: "storage/postgres"},
		{Unique: "users/accounts"},
	})

	root := t.TempDir()
	require.NoError(t, os.CopyFS(root, os.DirFS(fixture)))
	copyWorkspace, err := resources.LoadWorkspaceFromDir(ctx, root)
	require.NoError(t, err)
	require.NoError(t, copyWorkspace.Save(ctx))
	reloaded, err := resources.LoadWorkspaceFromDir(ctx, root)
	require.NoError(t, err)
	require.Equal(t, copyWorkspace.RunProfiles, reloaded.RunProfiles)

	serialized, err := os.ReadFile(filepath.Join(root, resources.WorkspaceConfigurationName))
	require.NoError(t, err)
	require.Contains(t, string(serialized), "run-profiles:")
	require.Contains(t, string(serialized), "exclude-workspace-configurations:")
}

func TestWorkspaceRunProfileValidation(t *testing.T) {
	fixture := "testdata/workspaces/run-profiles"
	content, err := os.ReadFile(filepath.Join(fixture, resources.WorkspaceConfigurationName))
	require.NoError(t, err)

	tests := []struct {
		name        string
		old         string
		replacement string
		want        string
	}{
		{
			name:        "empty profile name",
			old:         "  local:",
			replacement: "  \"\":",
			want:        "run profile name cannot be empty",
		},
		{
			name:        "malformed excluded dependency",
			old:         "users/accounts",
			replacement: "users/accounts/extra",
			want:        "excluded dependency",
		},
		{
			name:        "empty excluded workspace configuration",
			old:         "internal-auth",
			replacement: "\"\"",
			want:        "excluded workspace configuration cannot be empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.CopyFS(root, os.DirFS(fixture)))
			invalid := strings.Replace(string(content), tt.old, tt.replacement, 1)
			require.NoError(t, os.WriteFile(
				filepath.Join(root, resources.WorkspaceConfigurationName),
				[]byte(invalid),
				0o600,
			))

			_, err := resources.LoadWorkspaceFromDir(context.Background(), root)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestResolveRunProfileRejectsUnknownSelections(t *testing.T) {
	ctx := context.Background()
	workspace, err := resources.LoadWorkspaceFromDir(ctx, "testdata/workspaces/run-profiles")
	require.NoError(t, err)

	_, err = workspace.ResolveRunProfile(ctx, "missing", resources.RunProfile{})
	require.ErrorContains(t, err, "not declared")

	_, err = workspace.ResolveRunProfile(ctx, "", resources.RunProfile{
		ExcludeDependencies: []string{"users/missing"},
	})
	require.ErrorContains(t, err, "unknown service")

	_, err = workspace.ResolveRunProfile(ctx, "", resources.RunProfile{
		ExcludeWorkspaceConfigurations: []string{"missing-auth"},
	})
	require.ErrorContains(t, err, "unknown workspace configuration")
}

func TestResolveRunProfileNormalizesSelectionName(t *testing.T) {
	ctx := context.Background()
	workspace, err := resources.LoadWorkspaceFromDir(ctx, "testdata/workspaces/run-profiles")
	require.NoError(t, err)

	// A blank selection (whitespace-only, like an empty name) is treated as "no
	// named profile" rather than an error, matching the empty-string path.
	blank, err := workspace.ResolveRunProfile(ctx, "   ", resources.RunProfile{})
	require.NoError(t, err)
	require.Equal(t, resources.RunProfile{}, blank)

	// A real name with surrounding whitespace still resolves to its profile.
	trimmed, err := workspace.ResolveRunProfile(ctx, "  local  ", resources.RunProfile{})
	require.NoError(t, err)
	require.Equal(t, resources.RunProfile{
		ExcludeDependencies:            []string{"users/accounts"},
		ExcludeWorkspaceConfigurations: []string{"internal-auth"},
	}, trimmed)
}

func assertRunComposition(
	t *testing.T,
	ctx context.Context,
	workspace *resources.Workspace,
	profile resources.RunProfile,
	want []architecture.Service,
) {
	t.Helper()
	dependencies, err := architecture.NewServiceDependencies(
		ctx,
		workspace,
		architecture.ExcludeServices(profile.ExcludeDependencies...),
	)
	require.NoError(t, err)
	order, err := dependencies.OrderTo(ctx, "mind/mind")
	require.NoError(t, err)
	require.ElementsMatch(t, want, order)
}

// TestRunProfileReferencesAreCheckedAtResolveNotLoad: a profile naming a service
// or workspace configuration the composition does not have still LOADS — the
// inventory that would tell is not available at load for a composition of
// pinned modules — and is refused where the inventory exists, at ResolveRunProfile.
func TestRunProfileReferencesAreCheckedAtResolveNotLoad(t *testing.T) {
	fixture := "testdata/workspaces/run-profiles"
	content, err := os.ReadFile(filepath.Join(fixture, resources.WorkspaceConfigurationName))
	require.NoError(t, err)

	tests := []struct {
		name        string
		old         string
		replacement string
		want        string
	}{
		{name: "unknown service", old: "users/accounts", replacement: "users/missing", want: "unknown service"},
		{name: "unknown workspace configuration", old: "internal-auth", replacement: "missing-auth", want: "unknown workspace configuration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			require.NoError(t, os.CopyFS(root, os.DirFS(fixture)))
			invalid := strings.Replace(string(content), tt.old, tt.replacement, 1)
			require.NoError(t, os.WriteFile(filepath.Join(root, resources.WorkspaceConfigurationName), []byte(invalid), 0o600))

			workspace, err := resources.LoadWorkspaceFromDir(ctx, root)
			require.NoError(t, err, "a reference the inventory cannot confirm is not a load failure")

			_, err = workspace.ResolveRunProfile(ctx, "local", resources.RunProfile{})
			require.ErrorContains(t, err, tt.want)
		})
	}
}

// TestRunProfileDoesNotMakeAPinnedCompositionUnloadable: a workspace that
// composes a pinned module cannot load that module's services until the CLI has
// materialized it. Declaring a run profile with exclusions must not turn that
// into "cannot load workspace" — before this, every command refused at load,
// doctor included.
func TestRunProfileDoesNotMakeAPinnedCompositionUnloadable(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	writeWorkspace(t, dir, "name: solution\nlayout: modules\nmodules:\n  - name: notes\n    source: acme/solution-kit\n    version: \"0a18964f\"\nrun-profiles:\n  local:\n    exclude-dependencies: [documents/docx]\n    exclude-workspace-configurations: [document-formats]\n")

	workspace, err := resources.LoadWorkspaceFromDir(ctx, dir)
	require.NoError(t, err)
	require.Contains(t, workspace.RunProfiles, "local")

	resolution, err := workspace.ResolveModule(ctx, workspace.Modules[0])
	require.NoError(t, err)
	require.Equal(t, resources.ResolutionPinned, resolution.Kind)
}

// A profile names how its services run, so a team can share "these run from
// their built image" by name instead of each developer editing a local file.
// The service is canonicalized like an exclusion is: a bare name that resolves
// is stored as module/service, which is the one key a run looks up.
func TestRunProfileSelectsRuntimeContexts(t *testing.T) {
	ctx := context.Background()
	workspace, err := resources.LoadWorkspaceFromDir(ctx, "testdata/workspaces/run-profiles")
	require.NoError(t, err)

	built, err := workspace.ResolveRunProfile(ctx, "built", resources.RunProfile{})
	require.NoError(t, err)
	require.Equal(t, &resources.RuntimePreferences{
		ByAgent:   map[string]string{"go-grpc": "container"},
		ByService: map[string]string{"users/accounts": "container"},
	}, built.Runtime)
	require.Equal(t, "container", built.RuntimeContextFor("users/accounts", "python-fastapi", "native"))
	require.Equal(t, "container", built.RuntimeContextFor("mind/api", "go-grpc", "native"))
	require.Equal(t, "native", built.RuntimeContextFor("storage/postgres", "postgres", "native"))

	// What the run itself says outranks its profile, key by key.
	layered, err := workspace.ResolveRunProfile(ctx, "built", resources.RunProfile{Runtime: &resources.RuntimePreferences{
		Default:   "nix",
		ByService: map[string]string{"users/accounts": "native", "postgres": "container"},
	}})
	require.NoError(t, err)
	require.Equal(t, "native", layered.RuntimeContextFor("users/accounts", "python-fastapi", "free"))
	require.Equal(t, "container", layered.RuntimeContextFor("storage/postgres", "postgres", "free"))
	require.Equal(t, "container", layered.RuntimeContextFor("mind/api", "go-grpc", "free"))
	require.Equal(t, "nix", layered.RuntimeContextFor("mind/web", "nextjs", "free"))

	// With no profile, the run's own selection stands alone.
	alone, err := workspace.ResolveRunProfile(ctx, "", resources.RunProfile{Runtime: &resources.RuntimePreferences{
		ByAgent: map[string]string{"go-grpc": "container"},
	}})
	require.NoError(t, err)
	require.Equal(t, "container", alone.RuntimeContextFor("mind/api", "go-grpc", "native"))

	// No selection leaves the fallback alone.
	require.Equal(t, "native", resources.RunProfile{}.RuntimeContextFor("mind/api", "go-grpc", "native"))
}

func TestRunProfileRefusesARuntimeSelectionItCannotApply(t *testing.T) {
	ctx := context.Background()
	workspace, err := resources.LoadWorkspaceFromDir(ctx, "testdata/workspaces/run-profiles")
	require.NoError(t, err)

	for want, runtime := range map[string]*resources.RuntimePreferences{
		"unknown runtime context": {ByService: map[string]string{"users/accounts": "docker"}},
		"unknown service":         {ByService: map[string]string{"users/missing": "container"}},
		"two runtime contexts":    {ByService: map[string]string{"accounts": "container", "users/accounts": "native"}},
		"empty agent":             {ByAgent: map[string]string{" ": "container"}},
	} {
		_, err := workspace.ResolveRunProfile(ctx, "", resources.RunProfile{Runtime: runtime})
		require.ErrorContains(t, err, want)
	}

	// A declared profile is refused at load, where the author sees it.
	root := t.TempDir()
	require.NoError(t, os.CopyFS(root, os.DirFS("testdata/workspaces/run-profiles")))
	manifest := filepath.Join(root, resources.WorkspaceConfigurationName)
	content, err := os.ReadFile(manifest)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(manifest, []byte(strings.Replace(string(content), "go-grpc: container", "go-grpc: docker", 1)), 0o600))
	_, err = resources.LoadWorkspaceFromDir(ctx, root)
	require.ErrorContains(t, err, `run profile "built": runtime for agent "go-grpc": unknown runtime context "docker"`)
}

// A service that does not exist is refused; an agent no service uses used to
// be accepted and select nothing, so one typo left the whole run on its launch
// context with no word about it.
func TestRunProfileRefusesAnAgentNoServiceUses(t *testing.T) {
	ctx := context.Background()
	workspace, err := resources.LoadWorkspaceFromDir(ctx, "testdata/workspaces/run-profiles")
	require.NoError(t, err)

	_, err = workspace.ResolveRunProfile(ctx, "", resources.RunProfile{Runtime: &resources.RuntimePreferences{
		ByAgent: map[string]string{"go-gprc": "container"},
	}})
	require.ErrorContains(t, err, `unknown agent "go-gprc"`)
	require.ErrorContains(t, err, "go-grpc, postgres", "the refusal names what is in use")

	_, err = workspace.ResolveRunProfile(ctx, "", resources.RunProfile{Runtime: &resources.RuntimePreferences{
		ByAgent: map[string]string{"postgres": "container"},
	}})
	require.NoError(t, err)
}

// The preferences file is the same selection as a profile's, for one machine,
// and gets the same checks: an unknown context is refused where the file is
// read, and a service can be named by module so two of one name stay apart.
func TestUserPreferencesAreValidatedAndReadByModule(t *testing.T) {
	write := func(content string) string {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, resources.UserPreferencesFile), []byte(content), 0o600))
		return dir
	}
	_, err := resources.LoadUserPreferences(write("runtime:\n  by-service:\n    api: docker\n"))
	require.ErrorContains(t, err, `unknown runtime context "docker"`)
	_, err = resources.LoadUserPreferences(write("runtime:\n  default: contianer\n"))
	require.ErrorContains(t, err, "runtime default")

	prefs, err := resources.LoadUserPreferences(write("runtime:\n  by-agent:\n    go-grpc: nix\n  by-service:\n    users/api: container\n    worker: container\n"))
	require.NoError(t, err)
	require.Equal(t, "container", prefs.RuntimeContextForService("users/api", "api", "go-grpc", "native"))
	require.Equal(t, "nix", prefs.RuntimeContextForService("billing/api", "api", "go-grpc", "native"), "another module's service of the same name is not selected")
	require.Equal(t, "container", prefs.RuntimeContextForService("billing/worker", "worker", "go-grpc", "native"), "a bare name still selects")
	require.Equal(t, "native", prefs.RuntimeContextForService("billing/api", "api", "python", "native"))

	var none *resources.UserPreferences
	require.Equal(t, "native", none.RuntimeContextForService("users/api", "api", "go-grpc", "native"))
	missing, err := resources.LoadUserPreferences(t.TempDir())
	require.NoError(t, err)
	require.Equal(t, "native", missing.RuntimeContextForService("users/api", "api", "go-grpc", "native"))
}
