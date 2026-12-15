//go:build darwin || linux

package network

import "testing"

func TestSelectTemporaryPort(t *testing.T) {
	for _, tt := range []struct {
		name   string
		ranges [2][2]int
		want   int
	}{
		{"one range", [2][2]int{{1024, 65534}}, 65535},
		{"between reversed ranges", [2][2]int{{2010, 65535}, {1024, 2008}}, 2009},
		{"overlap", [2][2]int{{2001, 3000}, {2500, 65535}}, 2000},
		{"no gap above floor", [2][2]int{{2000, 65535}}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := selectTemporaryPort(2000, tt.ranges)
			if got != tt.want || (err != nil) != (tt.want == 0) {
				t.Fatalf("got (%d, %v), want port %d", got, err, tt.want)
			}
		})
	}
}
