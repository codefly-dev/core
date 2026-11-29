// Package racehelper is for tests that re-execute their own test binary as a
// helper process.
//
// A binary built with -race sleeps one second when it exits with status 0, to
// give a late report time to print. A test that starts such a helper and waits
// for it pays that second for every helper, and the suites that exercise
// process groups start dozens. The helper's environment is given
// atexit_sleep_ms=0, and only the helper's: the test process itself keeps the
// pause, and so keeps reporting what its own goroutines race on at exit. What
// is given up is a race report that would only have appeared in a helper's
// last second; the helper's races before that are reported as before.
package racehelper

import (
	"os"
	"strings"
)

const (
	variable = "GORACE"
	noPause  = "atexit_sleep_ms=0"
)

// Value is the GORACE a helper process is started with: whatever this process
// was given, then the option that removes the exit pause. The options already
// set are kept (halt_on_error, log_path, ...); a later option wins, so the
// pause is removed even where the caller configured one.
func Value() string {
	return value(os.Getenv(variable))
}

func value(current string) string {
	if strings.TrimSpace(current) == "" {
		return noPause
	}
	return current + " " + noPause
}

// Env is environ, as NAME=value, for a helper process.
func Env(environ []string) []string {
	current := ""
	kept := make([]string, 0, len(environ)+1)
	for _, entry := range environ {
		if rest, found := strings.CutPrefix(entry, variable+"="); found {
			current = rest
			continue
		}
		kept = append(kept, entry)
	}
	return append(kept, variable+"="+value(current))
}
