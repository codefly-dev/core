package test

import (
	"context"
	"os"
	"path"
	"testing"

	"github.com/codefly-dev/core/actions/service"

	"github.com/codefly-dev/core/actions/module"

	"github.com/codefly-dev/core/wool"

	"github.com/codefly-dev/core/shared"

	"github.com/codefly-dev/core/actions/workspace"

	"github.com/codefly-dev/core/actions/actions"
	actionsv1 "github.com/codefly-dev/core/generated/go/codefly/actions/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

// FileExists and DirectoryExists answer (false, nil) for a missing path, so the
// answer is what has to be checked, not the error.
func requireFile(t *testing.T, file string) {
	t.Helper()
	exists, err := shared.FileExists(context.Background(), file)
	require.NoError(t, err)
	require.True(t, exists, "the scaffold did not create the file %s", file)
}

func requireDirectory(t *testing.T, dir string) {
	t.Helper()
	exists, err := shared.DirectoryExists(context.Background(), dir)
	require.NoError(t, err)
	require.True(t, exists, "the scaffold did not create the directory %s", dir)
}

func TestWorkspaceFlatLayout(t *testing.T) {
	wool.SetGlobalLogLevel(wool.DEBUG)

	ctx := context.Background()

	p := t.TempDir()
	//p = shared.MustSolvePath("testdata")

	defer func() {
		err := os.RemoveAll(p)
		require.NoError(t, err)
	}()

	var action actions.Action
	var err error

	Name := "test-flat-workspace"
	action, err = workspace.NewActionNewWorkspace(ctx, &actionsv1.NewWorkspace{
		Name:   Name,
		Path:   p,
		Layout: resources.LayoutKindFlat,
	})
	require.NoError(t, err)

	out, err := action.Run(ctx, nil)
	require.NoError(t, err)

	ws, err := actions.As[resources.Workspace](out)
	require.NoError(t, err)
	require.Equal(t, Name, ws.Name)
	require.Equal(t, path.Join(p, Name), ws.Dir())

	// Creating again should return an error
	_, err = action.Run(ctx, nil)
	require.Error(t, err)

	// Check that we have these files at root
	// A flat workspace keeps its one module in the workspace file: there is
	// no module manifest beside it (see Workspace.WithRootModule).
	files := []string{resources.WorkspaceConfigurationName, "README.md"}
	for _, file := range files {
		requireFile(t, path.Join(ws.Dir(), file))
	}

	hasModuleManifest, err := shared.FileExists(ctx, path.Join(ws.Dir(), resources.ModuleConfigurationName))
	require.NoError(t, err)
	require.False(t, hasModuleManifest, "a flat workspace has no module manifest of its own")

	// Read the workspace configuration
	// Ensure we don't save "modules"
	content, err := os.ReadFile(path.Join(ws.Dir(), resources.WorkspaceConfigurationName))
	require.NoError(t, err)
	require.NotContains(t, string(content), "modules:")

	// Check that we have these folders at root
	// The scaffold makes what its templates hold. An environment directory
	// such as configurations/local is made when a configuration is written,
	// at this level; only a service is scaffolded with one.
	folders := []string{"services", "configurations"}
	for _, folder := range folders {
		requireDirectory(t, path.Join(ws.Dir(), folder))
	}
	files = []string{"services/README.md"}
	for _, file := range files {
		requireFile(t, path.Join(ws.Dir(), file))
	}

	files = []string{"configurations/README.md"}
	for _, file := range files {
		requireFile(t, path.Join(ws.Dir(), file))
	}

	// Create a new Module should get an error
	action, err = module.NewActionAddModule(ctx, &actionsv1.NewModule{
		Name: "should get error",
	})
	require.NoError(t, err)
	out, err = action.Run(ctx, &actions.Space{Workspace: ws})
	require.Error(t, err)

	// Get the root module
	mod, err := ws.RootModule(ctx)
	require.NoError(t, err)

	// Create a Service
	action, err = service.NewActionAddService(ctx, &actionsv1.AddService{
		Name:  "service-test",
		Agent: agentTest(),
	})
	require.NoError(t, err)

	out, err = action.Run(ctx, &actions.Space{Module: mod})
	require.NoError(t, err)

	// Check files
	files = []string{resources.ServiceConfigurationName, "README.md"}
	for _, file := range files {
		requireFile(t, path.Join(ws.Dir(), "services", "service-test", file))
	}

	// Check that we have these folders in service
	folders = []string{"configurations", "configurations/local"}
	for _, folder := range folders {
		requireDirectory(t, path.Join(ws.Dir(), "services", "service-test", folder))
	}

	svc, err := actions.As[resources.Service](out)
	require.NoError(t, err)
	require.Equal(t, "service-test", svc.Name)
}

func TestModuleLayout(t *testing.T) {
	wool.SetGlobalLogLevel(wool.DEBUG)

	ctx := context.Background()

	p := t.TempDir()
	// p = shared.MustSolvePath("testdata")

	defer func() {
		err := os.RemoveAll(p)
		require.NoError(t, err)
	}()

	var action actions.Action
	var err error

	Name := "test-flat-workspace"
	action, err = workspace.NewActionNewWorkspace(ctx, &actionsv1.NewWorkspace{
		Name:   Name,
		Path:   p,
		Layout: resources.LayoutKindModules,
	})
	require.NoError(t, err)

	out, err := action.Run(ctx, nil)
	require.NoError(t, err)

	ws, err := actions.As[resources.Workspace](out)
	require.NoError(t, err)
	require.Equal(t, Name, ws.Name)
	require.Equal(t, path.Join(p, Name), ws.Dir())

	// Creating again should return an error
	out, err = action.Run(ctx, nil)
	require.Error(t, err)

	// Check that we have these files at root
	files := []string{resources.WorkspaceConfigurationName, "README.md"}
	for _, file := range files {
		requireFile(t, path.Join(ws.Dir(), file))
	}

	// Check that we have these folders at root
	folders := []string{"modules", "configurations"}
	for _, folder := range folders {
		requireDirectory(t, path.Join(ws.Dir(), folder))
	}
	files = []string{"modules/README.md"}
	for _, file := range files {
		requireFile(t, path.Join(ws.Dir(), file))
	}

	files = []string{"configurations/README.md"}
	for _, file := range files {
		requireFile(t, path.Join(ws.Dir(), file))
	}

	// Create a new Module should get an error
	action, err = module.NewActionAddModule(ctx, &actionsv1.NewModule{
		Name: "module-test",
	})
	require.NoError(t, err)

	out, err = action.Run(ctx, &actions.Space{Workspace: ws})
	require.NoError(t, err)

	mod, err := actions.As[resources.Module](out)
	require.NoError(t, err)
	require.Equal(t, "module-test", mod.Name)
	require.Equal(t, path.Join(ws.Dir(), "modules", "module-test"), mod.Dir())

	// Check that we have these folders in module
	folders = []string{"services"}
	for _, folder := range folders {
		requireDirectory(t, path.Join(ws.Dir(), "modules", "module-test", folder))
	}

	// Get the root module
	_, err = ws.RootModule(ctx)
	require.Error(t, err)

	// Create a Service
	action, err = service.NewActionAddService(ctx, &actionsv1.AddService{
		Name:  "service-test",
		Agent: agentTest(),
	})
	require.NoError(t, err)

	out, err = action.Run(ctx, &actions.Space{Module: mod})
	require.NoError(t, err)

	// Check files
	files = []string{resources.ServiceConfigurationName, "README.md"}
	for _, file := range files {
		requireFile(t, path.Join(ws.Dir(), "modules", "module-test", "services", "service-test", file))
	}

	// Check that we have these folders in service
	folders = []string{"configurations", "configurations/local"}
	for _, folder := range folders {
		requireDirectory(t, path.Join(ws.Dir(), "modules", "module-test", "services", "service-test", folder))
	}

	svc, err := actions.As[resources.Service](out)
	require.NoError(t, err)
	require.Equal(t, "service-test", svc.Name)

}
