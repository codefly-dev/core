package network

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/codefly-dev/core/callertoken"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	pb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
)

func TestNativeGRPCReachesOnlyTheResolvedLoopbackWorkload(t *testing.T) {
	instance := &basev1.NetworkInstance{Access: resources.NewNativeNetworkAccess()}
	for _, address := range []string{"", "service.example:80", "8.8.8.8:443", "localhost:0", "localhost:65536", "dns:///localhost:443"} {
		instance.Address = address
		_, err := NativeGRPC(instance, nil)
		require.Error(t, err)
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	s := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		if values := md.Get(callertoken.MetadataKey); len(values) != 1 || values[0] != "test-token" {
			t.Errorf("missing caller token")
		}
		return handler(ctx, req)
	}))
	pb.RegisterHealthServer(s, health.NewServer())
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)
	_, port, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	instance.Address = net.JoinHostPort("localhost", port)
	conn, err := NativeGRPC(instance, callertoken.PerRPCCredentials("test-token"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = pb.NewHealthClient(conn).Check(ctx, &pb.HealthCheckRequest{})
	require.NoError(t, err)
	instance.Access = resources.NewContainerNetworkAccess()
	_, err = NativeGRPC(instance, nil)
	require.Error(t, err)
}
