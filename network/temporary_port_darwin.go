package network

import "golang.org/x/sys/unix"

// The CLI has to release its reservation before the service can listen.
// Keep that handoff outside both ranges Darwin uses for automatic binds.
func temporaryBindPort() (int, error) {
	var automatic [2][2]int
	for i, prefix := range []string{"", "hi"} {
		first, err := unix.SysctlUint32("net.inet.ip.portrange." + prefix + "first")
		if err != nil {
			return 0, err
		}
		last, err := unix.SysctlUint32("net.inet.ip.portrange." + prefix + "last")
		if err != nil {
			return 0, err
		}
		automatic[i] = [2]int{int(min(first, last)), int(max(first, last))}
	}

	return selectTemporaryPort(1024, automatic)
}
