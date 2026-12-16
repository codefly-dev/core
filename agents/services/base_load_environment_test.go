package services

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
)

// A service's builder and runtime share one Base. A local run that starts the
// service from its image loads the runtime, then the builder for the recipe,
// then initializes the runtime. The builder's load used to start the shared
// environment variables from nothing, so the environment the runtime's load
// recorded was gone by Init and the started process was handed no
// CODEFLY__ENVIRONMENT: a scaffolded service that asks whether the run is
// local was told it was not, and refused to start without production stores.
func TestALaterLoadKeepsTheRunsEnvironment(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"workspace.codefly.yaml":                         "name: product\nlayout: modules\nmodules:\n    - name: shop\n",
		"modules/shop/module.codefly.yaml":               "kind: module\nname: shop\nservices:\n    - name: api\n",
		"modules/shop/services/api/service.codefly.yaml": "kind: service\nname: api\nversion: 0.0.1\nagent:\n    kind: codefly:service\n    name: go-grpc\n    version: 0.0.1\n    publisher: codefly.dev\n",
	} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	identity := &basev1.ServiceIdentity{
		Name: "api", Module: "shop", Workspace: "product", Version: "0.0.1",
		WorkspacePath: root, RelativeToWorkspace: "modules/shop/services/api",
	}
	ctx := context.Background()
	base := NewServiceBase(ctx, &resources.Agent{Kind: resources.ServiceAgent, Name: "go-grpc", Version: "0.0.1", Publisher: "codefly.dev"})
	named := func() string {
		t.Helper()
		all, err := base.EnvironmentVariables.All()
		require.NoError(t, err)
		for _, variable := range all {
			if variable.Key == resources.EnvironmentPrefix {
				return variable.String()
			}
		}
		return ""
	}

	// The runtime's load: it names the run's environment.
	require.NoError(t, base.Load(ctx, identity, &struct{}{}))
	require.Empty(t, named(), "a first load has no environment until one is named")
	base.EnvironmentVariables.SetEnvironment(&basev1.Environment{Name: "local"})
	require.Equal(t, "CODEFLY__ENVIRONMENT=local", named())

	// The builder's load, on the same Base, names none.
	require.NoError(t, base.Load(ctx, identity, &struct{}{}))
	require.Equal(t, "CODEFLY__ENVIRONMENT=local", named(), "a later load erased the environment the run named")

	// A load that does name one still decides.
	require.NoError(t, base.HeadlessLoad(ctx, identity))
	base.EnvironmentVariables.SetEnvironment(&basev1.Environment{Name: "staging"})
	require.Equal(t, "CODEFLY__ENVIRONMENT=staging", named())
}
