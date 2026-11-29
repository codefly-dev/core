package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
)

// GovulncheckVersion is the scanner revision Codefly resolves when no
// operator-provided binary is present. Pinning it makes release evidence
// reproducible and avoids the old host-PATH-dependent silent skip.
const GovulncheckVersion = "v1.6.0"

// Golang scans a Go module rooted at dir.
//
// Vulnerabilities: govulncheck -json ./...  (callgraph-aware; only
// reports vulns the binary can actually reach). Outdated: go list -m
// -u -json all (returns each module with its current + Update fields).
//
// A PATH-installed govulncheck is honored for hermetic/operator-managed
// environments. Otherwise Codefly runs the pinned scanner through the Go tool,
// which uses Go's content-addressed module/build cache without modifying the
// audited module. If neither path is possible the audit fails explicitly.
func Golang(ctx context.Context, dir string, includeOutdated bool) (*Result, error) {
	res := &Result{Language: "GO"}
	findings, scanner, err := runGovulncheck(ctx, dir)
	if err != nil {
		return nil, err
	}
	res.Findings = findings
	tools := []string{scanner}

	if includeOutdated && have("go") {
		tools = append(tools, "go list -u")
		outdated, err := runGoListUpdates(ctx, dir)
		if err != nil {
			return nil, err
		}
		res.Outdated = outdated
	}

	res.Tool = strings.Join(tools, "+")
	return res, nil
}

// govulncheckOutput streams JSON objects (one per line). We only care
// about the "finding" objects which contain CVE id + severity + the
// affected module/version. The schema is documented at
// https://pkg.go.dev/golang.org/x/vuln/internal/govulncheck.
type govulncheckTrace struct {
	Module   string `json:"module"`
	Version  string `json:"version"`
	Package  string `json:"package"`
	Function string `json:"function"`
}

type govulncheckOutput struct {
	// Config opens every stream govulncheck writes, before it loads a single
	// package. A stream without one is not govulncheck's.
	Config *struct {
		ScannerName string `json:"scanner_name"`
	} `json:"config,omitempty"`
	Finding *struct {
		OSV          string             `json:"osv"`
		FixedVersion string             `json:"fixed_version"`
		Trace        []govulncheckTrace `json:"trace"`
	} `json:"finding,omitempty"`
	OSV *struct {
		ID      string   `json:"id"`
		Summary string   `json:"summary"`
		Aliases []string `json:"aliases"`
	} `json:"osv,omitempty"`
}

func runGovulncheck(ctx context.Context, dir string) ([]*builderv1.AuditFinding, string, error) {
	name := "govulncheck"
	args := []string{"-json", "./..."}
	tool := "govulncheck"
	if !have(name) {
		if !have("go") {
			return nil, "", fmt.Errorf("govulncheck unavailable: neither govulncheck nor go is installed")
		}
		name = "go"
		args = []string{"run", "golang.org/x/vuln/cmd/govulncheck@" + GovulncheckVersion, "-json", "./..."}
		tool = "govulncheck@" + GovulncheckVersion
	}
	out, err := runCmd(ctx, dir, name, args...)
	// A run that printed nothing has nothing to parse: its error is the
	// account of it. Mirrors runGoListUpdates.
	if len(bytes.TrimSpace(out)) == 0 {
		if err != nil {
			return nil, "", err
		}
		return nil, "", errors.New("govulncheck printed nothing: an empty scan is not a clean one")
	}
	findings, parseErr := runGovulncheckParseBytes(out)
	if parseErr != nil {
		return nil, "", errors.Join(fmt.Errorf("govulncheck produced no complete report: %w", parseErr), err)
	}
	// With -json govulncheck exits zero whatever it found, so a failed run is
	// a scan that did not finish: packages that do not load print the opening
	// configuration message, exit 1 and list no finding. Reading that as
	// "no vulnerabilities" certified a module nothing had analysed. Findings a
	// failed run did report still stand; an audit never loses one.
	if err != nil && len(findings) == 0 {
		return nil, "", fmt.Errorf("govulncheck failed without reporting a finding: %w", err)
	}
	return findings, tool, nil
}

// runGovulncheckParseBytes is the pure JSON-parsing path, exposed for
// testing without invoking the binary.
func runGovulncheckParseBytes(out []byte) ([]*builderv1.AuditFinding, error) {
	// Build OSV id → summary lookup as we stream.
	summaries := map[string]string{}
	// govulncheck emits one finding per reachable call trace. A single
	// advisory can therefore appear hundreds of times for the same affected
	// module. Release evidence is advisory/module based, not call-path based.
	findingsByKey := map[string]*builderv1.AuditFinding{}

	configured := false
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var msg govulncheckOutput
		if err := dec.Decode(&msg); err != nil {
			// A malformed or truncated message ends the stream, and what was
			// read before it is not a report: the findings after the break are
			// unknown. (json.Decoder does not advance past a syntax error, so
			// carrying on is not an option either — it once spun the agent at
			// 100% CPU.) Stopping quietly here returned the partial list as
			// the whole one.
			return nil, fmt.Errorf("govulncheck output is not a stream of JSON messages: %w", err)
		}
		if msg.Config != nil {
			configured = true
		}
		if msg.OSV != nil {
			summaries[msg.OSV.ID] = msg.OSV.Summary
		}
		if msg.Finding != nil {
			var reachable *govulncheckTrace
			for index := range msg.Finding.Trace {
				if msg.Finding.Trace[index].Function != "" {
					reachable = &msg.Finding.Trace[index]
					break
				}
			}
			// govulncheck also emits module- and package-level inventory
			// findings when the vulnerable symbol is not reachable. Those are
			// useful scanner context, but they are not release-gating evidence.
			if reachable == nil {
				continue
			}
			key := msg.Finding.OSV + "\x00" + reachable.Module + "\x00" + reachable.Version
			finding, exists := findingsByKey[key]
			if !exists {
				finding = &builderv1.AuditFinding{
					Severity:       builderv1.AuditFinding_HIGH, // govulncheck only reports actually-reachable vulns
					Id:             msg.Finding.OSV,
					Package:        reachable.Module,
					CurrentVersion: reachable.Version,
					Url:            "https://pkg.go.dev/vuln/" + msg.Finding.OSV,
				}
				findingsByKey[key] = finding
			}
			if finding.FixedVersion == "" && msg.Finding.FixedVersion != "" {
				finding.FixedVersion = msg.Finding.FixedVersion
			}
		}
	}
	if !configured {
		return nil, errors.New("govulncheck output has no configuration message, so it is not a govulncheck report")
	}
	findings := make([]*builderv1.AuditFinding, 0, len(findingsByKey))
	for _, finding := range findingsByKey {
		finding.Summary = summaries[finding.Id]
		findings = append(findings, finding)
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].GetId() != findings[j].GetId() {
			return findings[i].GetId() < findings[j].GetId()
		}
		if findings[i].GetPackage() != findings[j].GetPackage() {
			return findings[i].GetPackage() < findings[j].GetPackage()
		}
		return findings[i].GetCurrentVersion() < findings[j].GetCurrentVersion()
	})
	return findings, nil
}

// goListUpdate is the json shape of `go list -m -u -json all` per module.
type goListUpdate struct {
	Path    string `json:"Path"`
	Version string `json:"Version"`
	Update  *struct {
		Version string `json:"Version"`
	} `json:"Update,omitempty"`
	Indirect bool `json:"Indirect,omitempty"`
}

func runGoListUpdates(ctx context.Context, dir string) ([]*builderv1.OutdatedDep, error) {
	out, err := runCmd(ctx, dir, "go", "list", "-m", "-u", "-json", "all")
	if err != nil && len(out) == 0 {
		// `go list` failed completely; nothing to parse.
		return nil, nil
	}
	return parseGoListUpdates(out)
}

// parseGoListUpdates is the pure JSON-parsing path, exposed for testing.
func parseGoListUpdates(out []byte) ([]*builderv1.OutdatedDep, error) {
	var outdated []*builderv1.OutdatedDep
	dec := json.NewDecoder(strings.NewReader(string(out)))
	for dec.More() {
		var m goListUpdate
		if err := dec.Decode(&m); err != nil {
			// Decoder cannot advance past a syntax error: break, never
			// continue (which would spin forever). See parseGovulncheck.
			break
		}
		if m.Update == nil || m.Indirect {
			continue
		}
		outdated = append(outdated, &builderv1.OutdatedDep{
			Package: m.Path,
			Current: m.Version,
			// go list -u doesn't distinguish patch/minor vs major; treat
			// the available update as "latest_safe" — true for most modules
			// since Go modules use semantic import versioning for major bumps.
			LatestSafe: m.Update.Version,
		})
	}
	return outdated, nil
}
