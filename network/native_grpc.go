package network

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// NativeGRPC connects an agent's generated RPC client to a local workload.
// Only native mappings on loopback qualify. DNS names other than localhost,
// resolver schemes and alternate network views are refused before dialing.
func NativeGRPC(instance *basev1.NetworkInstance, credential credentials.PerRPCCredentials) (*grpc.ClientConn, error) {
	if instance.GetAccess().GetKind() != resources.NetworkAccessNative {
		return nil, errors.New("agent RPC requires a native network instance")
	}
	host, port, err := net.SplitHostPort(instance.GetAddress())
	if err != nil {
		return nil, errors.New("native RPC address must contain a loopback host and port")
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return nil, errors.New("native RPC address must contain a valid port")
	}
	if !strings.EqualFold(host, "localhost") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Unmap().IsLoopback() {
			return nil, errors.New("native RPC address must use loopback")
		}
	}
	// Resolve localhost without consulting configurable name services. Try
	// both families because a provider may bind only one of them.
	dial := func(ctx context.Context, _ string) (net.Conn, error) {
		addresses := []string{host}
		if strings.EqualFold(host, "localhost") {
			addresses = []string{"127.0.0.1", "::1"}
		}
		var failures []error
		var d net.Dialer
		for _, address := range addresses {
			conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(address, port))
			if err == nil {
				return conn, nil
			}
			failures = append(failures, err)
		}
		return nil, errors.Join(failures...)
	}
	options := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithContextDialer(dial)}
	if credential != nil {
		options = append(options, grpc.WithPerRPCCredentials(credential))
	}
	return grpc.NewClient("passthrough:///"+instance.GetAddress(), options...)
}
