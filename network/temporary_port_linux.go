package network

import (
	"fmt"
	"math"
	"os"
)

// During the handoff from a CLI reservation to the actual service, both
// outbound connections and port-zero listeners can take a port from the
// current network namespace's automatic range.
func temporaryBindPort() (int, error) {
	settings, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		return 0, err
	}
	var first, last int
	if _, err = fmt.Sscan(string(settings), &first, &last); err != nil {
		return 0, fmt.Errorf("read ip_local_port_range: %w", err)
	}
	if first < 1 || first > last || last > math.MaxUint16 {
		return 0, fmt.Errorf("invalid ip_local_port_range: %d %d", first, last)
	}
	floor := 1024
	settings, err = os.ReadFile("/proc/sys/net/ipv4/ip_unprivileged_port_start")
	if err != nil && !os.IsNotExist(err) {
		return 0, err
	}
	if err == nil {
		if _, err = fmt.Sscan(string(settings), &floor); err != nil {
			return 0, fmt.Errorf("read ip_unprivileged_port_start: %w", err)
		}
	}
	return selectTemporaryPort(max(1024, floor), [2][2]int{{first, last}})
}
