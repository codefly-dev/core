package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/gofrs/flock"
)

const (
	TrivyVersion = "v0.72.0"
	TrivyImage   = "ghcr.io/aquasecurity/trivy@sha256:cffe3f5161a47a6823fbd23d985795b3ed72a4c806da4c4df16266c02accdd6f"
)

// Docker scans a container image (e.g. postgres:16, redis:7) for known
// CVEs using trivy. Used by Docker-only agents (postgres, redis,
// neo4j, temporal, vault) where the codefly service is the official
// upstream image — there is no application code to scan, just the
// distribution itself.
//
// trivy must be available; missing tooling is an incomplete audit and fails.
func Docker(ctx context.Context, image string) (*Result, error) {
	res := &Result{Language: "DOCKER"}
	if image == "" {
		return nil, fmt.Errorf("trivy audit requires a container image reference")
	}
	name := "trivy"
	cache, err := trivyCacheDir()
	if err != nil {
		return nil, fmt.Errorf("resolve Trivy cache: %w", err)
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return nil, fmt.Errorf("create Trivy cache: %w", err)
	}
	// Trivy's filesystem cache is single-writer. Codefly audits services in
	// parallel and each service agent is a separate process, so an in-process
	// mutex cannot protect the shared BoltDB cache. Use a cross-process lock
	// around the scan for both native and containerized Trivy. This preserves
	// one reusable vulnerability database without nondeterministic lock
	// timeouts or multiplying the database per service.
	cacheLock, err := lockTrivyCache(ctx, cache)
	if err != nil {
		return nil, err
	}
	defer func() { _ = cacheLock.Unlock() }()

	args := []string{"--cache-dir", cache, "image", "--quiet", "--format", "json", "--severity", "HIGH,CRITICAL", image}
	res.Tool = "trivy"
	if !have(name) {
		if !have("docker") {
			return nil, fmt.Errorf("trivy audit unavailable: neither trivy nor docker is installed")
		}
		name = "docker"
		args = []string{"run", "--rm", "--network", "bridge", "-v", cache + ":/root/.cache/trivy", TrivyImage,
			"image", "--quiet", "--format", "json", "--severity", "HIGH,CRITICAL", image}
		res.Tool = "trivy@" + TrivyVersion
	}

	// --quiet suppresses progress; --format json gives parseable output;
	// --severity HIGH,CRITICAL keeps the output focused on actionable
	// findings (postgres images can carry hundreds of LOW/MEDIUM CVEs
	// in OS packages that the user can't fix without rebuilding upstream).
	// trivy signals "found vulnerabilities" via a non-zero exit code, which
	// is NOT a run failure — keep parsing stdout in that case. Only treat it
	// as a genuine failure (binary error, image pull failure, etc.) when the
	// command both errored AND produced no output to parse.
	out, err := runCmd(ctx, "", name, args...)
	if err != nil && len(out) == 0 {
		auditErr := fmt.Errorf("trivy audit failed: %w", err)
		if !isCorruptTrivyDatabaseError(auditErr) {
			return nil, auditErr
		}
		if resetErr := resetTrivyDatabasesLocked(ctx, cache); resetErr != nil {
			return nil, fmt.Errorf("recover corrupt Trivy database: %w", errors.Join(
				auditErr,
				fmt.Errorf("reset Trivy databases: %w", resetErr),
			))
		}

		out, err = runCmd(ctx, "", name, args...)
		if err != nil && len(out) == 0 {
			retryErr := fmt.Errorf("trivy audit failed after database reset: %w", err)
			if !isCorruptTrivyDatabaseError(retryErr) {
				return nil, retryErr
			}
			if resetErr := resetTrivyDatabasesLocked(ctx, cache); resetErr != nil {
				return nil, errors.Join(
					retryErr,
					fmt.Errorf("reset Trivy databases after failed retry: %w", resetErr),
				)
			}
			return nil, fmt.Errorf("Trivy database was reset again after a corrupt audit retry: %w", retryErr)
		}
	}
	findings, parseErr := parseTrivy(out)
	if parseErr != nil {
		// The scanner said something that is not a report. Its exit status is
		// the best account of why, so it goes with the refusal.
		return nil, errors.Join(fmt.Errorf("trivy audit of %s produced no report: %w", image, parseErr), err)
	}
	if err != nil && len(findings) == 0 {
		// A failed scan that still printed a report shell lists nothing, and
		// "nothing listed" must not be read as "nothing found".
		return nil, fmt.Errorf("trivy audit of %s failed without reporting a finding: %w", image, err)
	}
	res.Findings = findings
	return res, nil
}

func lockTrivyCache(ctx context.Context, cache string) (*flock.Flock, error) {
	lock := flock.New(filepath.Join(cache, ".codefly.lock"))
	locked, err := lock.TryLockContext(ctx, 250*time.Millisecond)
	if err != nil {
		return nil, fmt.Errorf("lock Trivy cache: %w", err)
	}
	if !locked {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("lock Trivy cache: %w", err)
		}
		return nil, fmt.Errorf("lock Trivy cache: lock was not acquired")
	}
	return lock, nil
}

// trivyOutput captures the subset of `trivy image --format json` we need.
type trivyOutput struct {
	// SchemaVersion is in every report Trivy writes, and in nothing else it
	// prints: it is what tells a report with no findings from a JSON document
	// that is not a report at all.
	SchemaVersion int `json:"SchemaVersion"`
	Results       []struct {
		Target          string `json:"Target"`
		Vulnerabilities []struct {
			VulnerabilityID  string `json:"VulnerabilityID"`
			PkgName          string `json:"PkgName"`
			InstalledVersion string `json:"InstalledVersion"`
			FixedVersion     string `json:"FixedVersion"`
			Severity         string `json:"Severity"`
			Title            string `json:"Title"`
			PrimaryURL       string `json:"PrimaryURL"`
		} `json:"Vulnerabilities"`
	} `json:"Results"`
}

// parseTrivy reads one Trivy JSON report. Anything else is an error: empty
// output, a diagnostic, a truncated document or JSON of another shape used to
// parse as "no findings", which an audit reports as CLEAN — a scan that could
// not pull its image passed for a scan that found nothing.
func parseTrivy(out []byte) ([]*builderv1.AuditFinding, error) {
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, errors.New("the scanner printed nothing")
	}
	var t trivyOutput
	decoder := json.NewDecoder(bytes.NewReader(out))
	if err := decoder.Decode(&t); err != nil {
		return nil, fmt.Errorf("the scanner's output is not a JSON report: %w", err)
	}
	if decoder.More() {
		return nil, errors.New("the scanner's output continues after its JSON report")
	}
	if t.SchemaVersion == 0 {
		return nil, errors.New("the scanner's JSON carries no SchemaVersion, so it is not a Trivy report")
	}
	var findings []*builderv1.AuditFinding
	for _, r := range t.Results {
		for _, v := range r.Vulnerabilities {
			findings = append(findings, &builderv1.AuditFinding{
				Severity:       trivySeverity(v.Severity),
				Id:             v.VulnerabilityID,
				Package:        v.PkgName,
				CurrentVersion: v.InstalledVersion,
				FixedVersion:   v.FixedVersion,
				Summary:        v.Title,
				Url:            v.PrimaryURL,
			})
		}
	}
	return findings, nil
}

func trivySeverity(s string) builderv1.AuditFinding_Severity {
	switch strings.ToUpper(s) {
	case "LOW":
		return builderv1.AuditFinding_LOW
	case "MEDIUM":
		return builderv1.AuditFinding_MEDIUM
	case "HIGH":
		return builderv1.AuditFinding_HIGH
	case "CRITICAL":
		return builderv1.AuditFinding_CRITICAL
	default:
		return builderv1.AuditFinding_UNKNOWN
	}
}
