package dockerrun

import (
	"context"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/require"
	"net/netip"
	"testing"
)

func TestDockerPortBindingsDefaultToLoopback(t *testing.T) {
	env := &DockerEnvironment{}
	env.WithPortMapping(context.Background(), 15432, 5432)

	bindings := env.portBindings()
	if len(bindings) != 1 {
		t.Fatalf("port bindings = %+v", bindings)
	}
	for _, byPort := range bindings {
		if len(byPort) != 1 || byPort[0].HostIP.String() != "127.0.0.1" {
			t.Fatalf("default port binding = %+v, want loopback", byPort)
		}
	}
}

func TestDockerPublicPortsRequireExplicitOptIn(t *testing.T) {
	env := &DockerEnvironment{}
	env.WithPortMapping(context.Background(), 15432, 5432)
	env.WithPublicPorts()

	bindings := env.portBindings()
	if len(bindings) != 1 {
		t.Fatalf("port bindings = %+v", bindings)
	}
	for _, byPort := range bindings {
		if len(byPort) != 1 || byPort[0].HostIP.String() != "0.0.0.0" {
			t.Fatalf("public port binding = %+v, want all interfaces", byPort)
		}
	}
}

func TestPeerPortPublishesOnlyOnLoopbackAndTheDiscoveredPrivateGateway(t *testing.T) {
	gateway := netip.MustParseAddr("10.44.0.1")
	config := network.IPAMConfig{Subnet: netip.MustParsePrefix("10.44.0.0/24"), Gateway: gateway}
	resolved, err := privateBridgeGateway([]network.IPAMConfig{config})
	require.NoError(t, err)
	env := &DockerEnvironment{portMappings: []*DockerPortMapping{{Host: 15432, Container: 5432}}, peerGateways: map[uint16]netip.Addr{5432: resolved}}
	portMap := env.portBindings()
	require.Len(t, portMap, 1)
	for _, bindings := range portMap {
		require.Len(t, bindings, 2)
		require.True(t, bindings[0].HostIP.IsLoopback())
		require.Equal(t, gateway, bindings[1].HostIP)
		require.Equal(t, bindings[0].HostPort, bindings[1].HostPort)
	}
	for _, invalid := range []string{"0.0.0.0", "192.0.2.1", "10.45.0.1", "::1"} {
		config.Gateway = netip.MustParseAddr(invalid)
		_, err := privateBridgeGateway([]network.IPAMConfig{config})
		require.Error(t, err)
	}
}
