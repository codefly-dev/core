package services

import (
	"testing"

	"github.com/codefly-dev/core/internal/grpctest"

	"google.golang.org/grpc"
)

func TestServiceAgentExposesAdditiveExecutionExporterClient(t *testing.T) {
	connection := grpctest.Serve(t, grpc.NewServer())

	agent := NewServiceAgentClient(connection)
	if agent.AgentClient == nil {
		t.Fatal("Agent client is nil")
	}
	if agent.ExecutionExporter == nil {
		t.Fatal("ExecutionExporter client is nil")
	}
}
