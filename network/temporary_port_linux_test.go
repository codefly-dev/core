package network

import (
	"fmt"
	"os"
	"testing"
)

func TestLinuxTemporaryPortOutsideAutomaticRange(t *testing.T) {
	settings, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		t.Fatal(err)
	}
	var first, last int
	if _, err := fmt.Sscan(string(settings), &first, &last); err != nil {
		t.Fatal(err)
	}
	manager, err := NewRuntimeManager(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	port, err := manager.AllocateTemporaryPort(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if int(port) >= first && int(port) <= last {
		t.Fatalf("service port %d is in the kernel's automatic range [%d,%d]", port, first, last)
	}
}
