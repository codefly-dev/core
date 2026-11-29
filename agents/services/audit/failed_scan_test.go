package audit

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// An audit with no findings is reported CLEAN, so "no findings" has to mean a
// scanner finished and listed none. Each case below is a scan that did not
// finish, taken from what the scanners really print, and each used to come
// back as an empty list with no error.

const (
	trivyCleanReport      = `{"SchemaVersion":2,"ArtifactName":"postgres:16","Results":[{"Target":"postgres:16 (debian 12.5)"}]}`
	govulncheckConfigOnly = `{"config":{"protocol_version":"v1.0.0","scanner_name":"govulncheck","scanner_version":"v1.6.0"}}`
	govulncheckFinding    = `{"finding":{"osv":"GO-2024-2887","fixed_version":"v1.22.7","trace":[{"module":"std","version":"go1.22.5","package":"net/http","function":"net/http.(*http2serverConn).canonicalHeader"}]}}`
)

func TestParseTrivyRefusesWhatIsNotAReport(t *testing.T) {
	for name, output := range map[string]string{
		"nothing":                    "",
		"whitespace":                 " \n",
		"a diagnostic":               "FATAL: cannot pull image",
		"a truncated report":         `{"SchemaVersion":2,"Results":[{"Target":"postgres:16","Vulnerabilities":[{"VulnerabilityID":"CVE-2024-0001"`,
		"JSON of another shape":      `{"error":"unauthorized"}`,
		"an empty object":            `{}`,
		"null":                       `null`,
		"a list":                     `[]`,
		"a report then a diagnostic": trivyCleanReport + "\nFATAL: database error",
	} {
		t.Run(name, func(t *testing.T) {
			findings, err := parseTrivy([]byte(output))
			require.Error(t, err)
			require.Empty(t, findings)
		})
	}

	findings, err := parseTrivy([]byte(trivyCleanReport))
	require.NoError(t, err, "a report with no vulnerability is the one clean answer")
	require.Empty(t, findings)
}

func TestDockerRefusesAScanThatDidNotFinish(t *testing.T) {
	for name, tc := range map[string]struct{ script, want string }{
		"a diagnostic on stdout and a failure": {"echo 'FATAL: cannot pull image'\nexit 1", "produced no report"},
		"nothing and a success":                {"exit 0", "produced no report"},
		"a clean report and a failure":         {"echo '" + trivyCleanReport + "'\nexit 2", "failed without reporting a finding"},
	} {
		t.Run(name, func(t *testing.T) {
			testTrivyCacheDir(t)
			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "trivy"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755))
			t.Setenv("PATH", bin)

			result, err := Docker(context.Background(), "postgres:16")
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, result, "a scan that did not finish must not yield a result an audit can call clean")
		})
	}
}

func TestParseGovulncheckRefusesAnIncompleteStream(t *testing.T) {
	for name, output := range map[string]string{
		"plain text":                    "govulncheck: loading packages: undefined: x",
		"a finding cut short":           govulncheckConfigOnly + "\n" + govulncheckFinding[:60],
		"a diagnostic after a finding":  govulncheckConfigOnly + "\n" + govulncheckFinding + "\npanic: runtime error",
		"no configuration message":      `{"progress":{"message":"Scanning"}}`,
		"another tool's JSON":           `{"Results":[]}`,
		"a finding with no stream head": govulncheckFinding,
	} {
		t.Run(name, func(t *testing.T) {
			findings, err := runGovulncheckParseBytes([]byte(output))
			require.Error(t, err)
			require.Empty(t, findings, "a partial list must not be handed on as the whole one")
		})
	}

	findings, err := runGovulncheckParseBytes([]byte(govulncheckConfigOnly + "\n" + `{"progress":{"message":"Checking the code against the vulnerabilities..."}}`))
	require.NoError(t, err, "a complete stream with no finding is the one clean answer")
	require.Empty(t, findings)
}

func TestGolangRefusesAScanThatDidNotFinish(t *testing.T) {
	for name, tc := range map[string]struct{ script, want string }{
		// What govulncheck does for a module whose packages do not load: the
		// configuration message, an error on stderr, exit 1.
		"packages that do not load": {"echo '" + govulncheckConfigOnly + "'\necho 'govulncheck: loading packages: undefined: x' >&2\nexit 1", "failed without reporting a finding"},
		"nothing and a success":     {"exit 0", "printed nothing"},
		"plain text and a failure":  {"echo 'no go.mod file'\nexit 1", "no complete report"},
		"a truncated finding":       {"echo '" + govulncheckConfigOnly + "'\nprintf '%s' '" + govulncheckFinding[:60] + "'\nexit 1", "no complete report"},
	} {
		t.Run(name, func(t *testing.T) {
			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "govulncheck"), []byte("#!/bin/sh\n"+tc.script+"\n"), 0o755))
			t.Setenv("PATH", bin)

			result, err := Golang(context.Background(), t.TempDir(), false)
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, result, "a scan that did not finish must not yield a result an audit can call clean")
		})
	}
}

// A failed run that did report findings keeps them: refusing the scan must
// never be how a vulnerability is lost.
func TestGolangKeepsTheFindingsOfARunThatFailed(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\necho '" + govulncheckConfigOnly + "'\necho '" + govulncheckFinding + "'\nexit 3\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "govulncheck"), []byte(script), 0o755))
	t.Setenv("PATH", bin)

	result, err := Golang(context.Background(), t.TempDir(), false)
	require.NoError(t, err)
	require.Len(t, result.Findings, 1)
	require.Equal(t, "GO-2024-2887", result.Findings[0].Id)
}
