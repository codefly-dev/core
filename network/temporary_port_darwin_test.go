package network

import (
	"context"
	"testing"

	"golang.org/x/sys/unix"
)

// Darwin reuses ports from its automatic range for unrelated listeners while
// a composed service is starting, after the CLI releases its reservation.
func TestTemporaryServicePortOutsideAutomaticRanges(t *testing.T) {
	manager, err := NewRuntimeManager(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	port, err := manager.AllocateTemporaryPort(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"", "hi"} {
		first, err := unix.SysctlUint32("net.inet.ip.portrange." + prefix + "first")
		if err != nil {
			t.Fatal(err)
		}
		last, err := unix.SysctlUint32("net.inet.ip.portrange." + prefix + "last")
		if err != nil {
			t.Fatal(err)
		}
		if uint32(port) >= min(first, last) && uint32(port) <= max(first, last) {
			t.Fatalf("service port %d can be reassigned by an automatic bind in [%d,%d] during startup", port, first, last)
		}
	}
}
