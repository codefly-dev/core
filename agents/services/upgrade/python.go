package upgrade

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/codefly-dev/core/languages/pythondeps"
)

// Python bumps Python dependencies in dir's uv lockfile.
//
// Dependencies are declared in pyproject.toml and locked in uv.lock; a pip
// requirements file is refused (pythondeps). uv owns resolution: a dry run of
// `uv lock --upgrade` lists every package it would move, the selection keeps
// the ones Options allow (Only, and IncludeMajor=false drops a package any of
// whose versions would cross a major component), and the upgrade re-locks
// with `--upgrade-package` for exactly those packages. A package uv locks at
// several versions (one per Python-version fork) reports them comma-joined.
// pyproject.toml specifiers are never rewritten; an upgrade they forbid is not
// offered. The reported changes are what the applying `uv lock` printed.
//
// dry_run reports the selected changes and never writes uv.lock.
func Python(ctx context.Context, dir string, opts Options) (*Result, error) {
	if err := pythondeps.Refuse(dir); err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(dir, "pyproject.toml")); errors.Is(err, os.ErrNotExist) {
		return &Result{}, nil
	}
	if _, err := os.Stat(filepath.Join(dir, "uv.lock")); errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no uv.lock in %s: run `uv lock` and commit it before upgrading", dir)
	}
	if !have("uv") {
		return nil, fmt.Errorf("uv is required to upgrade Python dependencies")
	}
	plan, err := uvLock(ctx, dir, "--upgrade", "--dry-run")
	if err != nil {
		return nil, err
	}
	var changes []*builderv1.UpgradeChange
	for _, change := range parseUvLockUpdates(plan) {
		if !inOnly(change.Package, opts.Only) {
			continue
		}
		if !opts.IncludeMajor && crossesMajor(change) {
			continue
		}
		changes = append(changes, change)
	}
	if opts.DryRun || len(changes) == 0 {
		return &Result{Changes: changes}, nil
	}
	args := []string{}
	for _, change := range changes {
		args = append(args, "--upgrade-package", change.Package)
	}
	report, err := uvLock(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	return &Result{
		Changes:      parseUvLockUpdates(report),
		LockfileDiff: gitDiffShortstat(ctx, dir, "uv.lock"),
	}, nil
}

// uvLock runs `uv lock` and returns its report. uv writes the report to
// stderr; stdout and stderr are both returned so nothing it says is lost.
func uvLock(ctx context.Context, dir string, args ...string) (string, error) {
	c := exec.CommandContext(ctx, "uv", append([]string{"lock"}, args...)...)
	c.Dir = dir
	var output bytes.Buffer
	c.Stdout = &output
	c.Stderr = &output
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("uv lock %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(output.String()))
	}
	return output.String(), nil
}

var uvLockUpdate = regexp.MustCompile(`^Updated? (\S+) (v\S+(?:, v\S+)*) -> (v\S+(?:, v\S+)*)$`)

// parseUvLockUpdates reads the `Update <name> v<from> -> v<to>` lines of a
// `uv lock --dry-run` report and the `Updated …` lines of an applying one.
// Each side may list several comma-joined versions when uv forks the
// resolution by Python version.
func parseUvLockUpdates(report string) []*builderv1.UpgradeChange {
	var changes []*builderv1.UpgradeChange
	for _, line := range strings.Split(report, "\n") {
		if m := uvLockUpdate.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			changes = append(changes, &builderv1.UpgradeChange{Package: m[1], From: uvVersions(m[2]), To: uvVersions(m[3])})
		}
	}
	return changes
}

// uvVersions turns uv's "v3.20, v3.21" into "3.20, 3.21".
func uvVersions(list string) string {
	versions := strings.Split(list, ", ")
	for i, version := range versions {
		versions[i] = strings.TrimPrefix(version, "v")
	}
	return strings.Join(versions, ", ")
}

// crossesMajor reports whether any version a change moves to has a different
// major component from any version it moves from.
func crossesMajor(change *builderv1.UpgradeChange) bool {
	majors := map[string]bool{}
	for _, side := range []string{change.From, change.To} {
		for _, version := range strings.Split(side, ", ") {
			majors[majorOf(version)] = true
		}
	}
	return len(majors) > 1
}

// majorOf returns the leading numeric component of a version, or empty.
// "5.4.5" -> "5", "1.0.0a1" -> "1", "" -> "".
var majorRe = regexp.MustCompile(`^(\d+)`)

func majorOf(v string) string {
	m := majorRe.FindStringSubmatch(v)
	if len(m) >= 2 {
		return m[1]
	}
	return ""
}
