package grpcconfig

import (
	"context"
	"strings"
	"testing"

	"github.com/codefly-dev/core/internal/grpctest"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	toolingv1 "github.com/codefly-dev/core/generated/go/codefly/services/tooling/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type envelopeToolingServer struct {
	toolingv1.UnimplementedToolingServer
	payloadBytes int
}

func (s envelopeToolingServer) GetSemanticIndex(context.Context, *toolingv1.GetSemanticIndexRequest) (*toolingv1.GetSemanticIndexResponse, error) {
	return &toolingv1.GetSemanticIndexResponse{Failure: &basev1.Failure{
		Code:    basev1.FailureCode_FAILURE_CODE_INTERNAL,
		Message: strings.Repeat("x", s.payloadBytes),
	}}, nil
}

func TestTypedMessageEnvelopeTransportsPayloadAboveGRPCDefault(t *testing.T) {
	client := startEnvelopeTooling(t, MaxTypedMessageBytes, 5<<20)
	response, err := client.GetSemanticIndex(t.Context(), &toolingv1.GetSemanticIndexRequest{})
	if err != nil {
		t.Fatalf("receive typed payload above gRPC default: %v", err)
	}
	if got := len(response.GetFailure().GetMessage()); got != 5<<20 {
		t.Fatalf("received payload bytes = %d, want %d", got, 5<<20)
	}
}

func TestTypedMessageEnvelopeFailsClosedAboveLimit(t *testing.T) {
	const limit = 1 << 20
	client := startEnvelopeTooling(t, limit, 2<<20)
	_, err := client.GetSemanticIndex(t.Context(), &toolingv1.GetSemanticIndexRequest{})
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("over-limit call error = %v, want ResourceExhausted", err)
	}
}

func startEnvelopeTooling(t *testing.T, maxBytes, payloadBytes int) toolingv1.ToolingClient {
	t.Helper()
	server := grpc.NewServer(typedMessageServerOptions(maxBytes)...)
	toolingv1.RegisterToolingServer(server, envelopeToolingServer{payloadBytes: payloadBytes})
	connection := grpctest.Serve(t, server, typedMessageClientDialOption(maxBytes))
	return toolingv1.NewToolingClient(connection)
}
