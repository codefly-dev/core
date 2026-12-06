package testing

import (
	"context"
	"sync/atomic"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

func TestGRPCConnectionServesTheRegisteredImplementation(t *testing.T) {
	server := health.NewServer()
	server.SetServingStatus("worker", healthpb.HealthCheckResponse_NOT_SERVING)
	var called atomic.Bool
	intercept := func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
		called.Store(true)
		return next(ctx, req)
	}
	conn := GRPCConnection(t, func(reg grpc.ServiceRegistrar) {
		healthpb.RegisterHealthServer(reg, server)
	}, grpc.UnaryInterceptor(intercept))
	status, err := healthpb.NewHealthClient(conn).Check(t.Context(), &healthpb.HealthCheckRequest{Service: "worker"})
	if err != nil || status.GetStatus() != healthpb.HealthCheckResponse_NOT_SERVING || !called.Load() {
		t.Fatalf("Check returned %v, %v (interceptor called %v)", status, err, called.Load())
	}
}
