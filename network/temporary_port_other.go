//go:build !darwin && !linux

package network

// Port zero asks the kernel to select a temporary listener.
func temporaryBindPort() (int, error) { return 0, nil }
