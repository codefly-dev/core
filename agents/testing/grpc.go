package testing

import (
	"testing"

	"github.com/codefly-dev/core/internal/grpctest"
	"google.golang.org/grpc"
)

// GRPCConnection serves the agent implementations registered by register on an
// in-memory listener. Pass the connection to a generated client. Each test
// owns its server, connection and listener until cleanup.
func GRPCConnection(t testing.TB, register func(grpc.ServiceRegistrar), options ...grpc.ServerOption) *grpc.ClientConn {
	t.Helper()
	server := grpc.NewServer(options...)
	register(server)
	return grpctest.Serve(t, server)
}
