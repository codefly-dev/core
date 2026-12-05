//go:build !skip_infra

package dockerrun_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/network"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/runners/dockerrun"
	"github.com/codefly-dev/core/shared"
	"github.com/stretchr/testify/require"
)

// A real consumer writes to a peer at the address Codefly advertised for
// container access. Read it back inside the provider to prove where it landed.
func TestPrivatePortReceivesWritesFromAPeerContainer(t *testing.T) {
	requireDocker(t)
	ctx := t.Context()
	manager, err := network.NewRuntimeManager(ctx, nil)
	require.NoError(t, err)
	port, err := manager.AllocateTemporaryPort(ctx)
	require.NoError(t, err)
	portText := strconv.Itoa(int(port))
	image := resources.NewDockerImage("redis:7.2.4-alpine")
	newEnv := func(role string) *dockerrun.DockerEnvironment {
		env, err := dockerrun.NewDockerHeadlessEnvironment(ctx, image, fmt.Sprintf("test-peer-%s-%d", role, time.Now().UnixNano()))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, env.Shutdown(context.Background())) })
		return env
	}
	provider := newEnv("provider")
	require.NoError(t, provider.WithPeerPortMapping(ctx, port, port))
	provider.WithCommand("redis-server", "--port", portText, "--protected-mode", "no")
	require.NoError(t, provider.Init(ctx))
	consumer := newEnv("consumer")
	consumer.WithPause()
	require.NoError(t, consumer.Init(ctx))

	command := func(env *dockerrun.DockerEnvironment, args ...string) string {
		process, err := env.NewProcess("redis-cli", args...)
		require.NoError(t, err)
		out := shared.NewSliceWriter()
		process.WithOutput(out)
		require.NoError(t, process.Run(ctx))
		return strings.TrimSpace(strings.Join(out.Snapshot(), ""))
	}
	peer := network.Container(&basev1.Endpoint{Api: "tcp"}, port)
	require.Equal(t, "OK", command(consumer, "-h", peer.Hostname, "-p", portText, "SET", "proof", "written-by-peer"))
	require.Equal(t, "written-by-peer", command(provider, "-p", portText, "GET", "proof"))
}
