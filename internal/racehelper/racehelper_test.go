package racehelper

import (
	"slices"
	"testing"
)

func TestTheHelperLosesOnlyTheExitPause(t *testing.T) {
	for name, tc := range map[string]struct {
		environ []string
		want    []string
	}{
		"nothing set":            {[]string{"A=1"}, []string{"A=1", "GORACE=atexit_sleep_ms=0"}},
		"options are kept":       {[]string{"GORACE=halt_on_error=1 log_path=/tmp/r", "A=1"}, []string{"A=1", "GORACE=halt_on_error=1 log_path=/tmp/r atexit_sleep_ms=0"}},
		"a configured pause":     {[]string{"GORACE=atexit_sleep_ms=5000"}, []string{"GORACE=atexit_sleep_ms=5000 atexit_sleep_ms=0"}},
		"an empty variable":      {[]string{"GORACE="}, []string{"GORACE=atexit_sleep_ms=0"}},
		"another variable alike": {[]string{"GORACE_X=1"}, []string{"GORACE_X=1", "GORACE=atexit_sleep_ms=0"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Env(tc.environ); !slices.Equal(got, tc.want) {
				t.Fatalf("Env(%q) = %q, want %q", tc.environ, got, tc.want)
			}
		})
	}
}
