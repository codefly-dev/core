package manager

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-github/v89/github"
	"github.com/stretchr/testify/require"

	"github.com/codefly-dev/core/resources"
)

// recordRetryWaits replaces the release retry policy's clock for the test:
// every wait it asks for is recorded instead of slept, and a cancelled context
// still ends it. The policy's attempts, backoff and Retry-After bound are the
// production ones.
func recordRetryWaits(t *testing.T) func() []time.Duration {
	t.Helper()
	var mu sync.Mutex
	var waits []time.Duration
	previous := releaseRetry
	releaseRetry.sleep = func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		waits = append(waits, d)
		mu.Unlock()
		return ctx.Err()
	}
	t.Cleanup(func() { releaseRetry = previous })
	return func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Duration(nil), waits...)
	}
}

const (
	retryArchive   = "service-render_0.1.0_linux_amd64.tar.gz"
	retryTagPath   = "/repos/example-org/service-render/releases/tags/v0.1.0"
	retrySumsPath  = "/repos/example-org/service-render/releases/assets/13"
	retryAssetPath = "/repos/example-org/service-render/releases/assets/12"
)

// flakyRelease serves a release with a checksums file. fail decides, per path
// and per attempt at that path (1-based), whether that request is answered by
// a failure written by the handler instead of the real response.
type flakyRelease struct {
	mu    sync.Mutex
	calls map[string]int
	fail  func(w http.ResponseWriter, path string, attempt int) bool
}

func (f *flakyRelease) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[path]
}

func (f *flakyRelease) client(t *testing.T) *github.Client {
	t.Helper()
	f.calls = map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls[r.URL.Path]++
		attempt := f.calls[r.URL.Path]
		f.mu.Unlock()
		if f.fail != nil && f.fail(w, r.URL.Path, attempt) {
			return
		}
		switch r.URL.Path {
		case retryTagPath:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"tag_name":"v0.1.0","assets":[{"id":12,"name":%q,"size":7,"browser_download_url":%q},{"id":13,"name":"checksums.txt","size":80,"browser_download_url":"https://github.com/example-org/service-render/releases/download/v0.1.0/checksums.txt"}]}`, retryArchive, testReleaseURL)
		case retrySumsPath:
			fmt.Fprintf(w, "%s  %s\n", strings.Repeat("a", 64), retryArchive)
		case retryAssetPath:
			fmt.Fprint(w, "archive")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	endpoint := server.URL + "/"
	client, err := newGitHubReleaseClient("").Clone(github.WithURLs(&endpoint, &endpoint))
	require.NoError(t, err)
	return client
}

func badGateway(w http.ResponseWriter) {
	http.Error(w, `{"message":"Server Error"}`, http.StatusBadGateway)
}

// The failure observed in CI: one 502 on the checksums asset. Every release
// GET — the tag lookup, the checksums, the archive — rides out one transient
// failure, and the archive's digest still comes from the producer's record.
func TestAReleaseFetchRidesOutOneTransientFailurePerRequest(t *testing.T) {
	waits := recordRetryWaits(t)
	release := &flakyRelease{fail: func(w http.ResponseWriter, path string, attempt int) bool {
		if attempt > 1 {
			return false
		}
		switch path {
		case retryTagPath:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		case retrySumsPath:
			badGateway(w)
		case retryAssetPath:
			// A connection that dies without a valid response: a transport
			// failure. Something is written first so net/http's own retry of
			// a reused idle connection does not absorb it.
			conn, _, err := w.(http.Hijacker).Hijack()
			require.NoError(t, err)
			_, _ = conn.Write([]byte("garbage\r\n\r\n"))
			_ = conn.Close()
		}
		return true
	}}
	asset, err := FetchReleaseAsset(t.Context(), testReleaseURL, release.client(t))
	require.NoError(t, err)
	defer asset.Body.Close()
	require.Equal(t, strings.Repeat("a", 64), asset.Digest)
	require.Equal(t, DigestFromChecksums, asset.DigestSource)
	for _, path := range []string{retryTagPath, retrySumsPath, retryAssetPath} {
		require.Equal(t, 2, release.count(path), path)
	}
	require.Len(t, waits(), 3)
	for _, wait := range waits() {
		require.GreaterOrEqual(t, wait, releaseRetry.base/2)
		require.LessOrEqual(t, wait, releaseRetry.base)
	}
}

// A persistent outage still reads as one: the attempts are bounded, the error
// says how many were made, and the last failure is kept for the caller.
func TestAPersistentServerErrorFailsAfterTheBoundWithTheLastError(t *testing.T) {
	waits := recordRetryWaits(t)
	release := &flakyRelease{fail: func(w http.ResponseWriter, path string, _ int) bool {
		if path != retrySumsPath {
			return false
		}
		badGateway(w)
		return true
	}}
	_, err := FetchReleaseAsset(t.Context(), testReleaseURL, release.client(t))
	require.ErrorContains(t, err, "read the release's checksums: gave up after 5 attempts")
	require.ErrorContains(t, err, "502")
	var response *github.ErrorResponse
	require.ErrorAs(t, err, &response)
	require.Equal(t, http.StatusBadGateway, response.Response.StatusCode)
	require.Equal(t, releaseRetry.attempts, release.count(retrySumsPath))
	require.Zero(t, release.count(retryAssetPath), "no archive is opened without its digest")
	require.Len(t, waits(), releaseRetry.attempts-1)
	for i, wait := range waits() {
		ceiling := min(releaseRetry.base<<i, releaseRetry.ceiling)
		require.GreaterOrEqual(t, wait, ceiling/2)
		require.LessOrEqual(t, wait, ceiling)
	}
}

// A verdict about the release is final on the first answer: a missing asset,
// a refused request.
func TestAClientErrorFailsWithoutRetry(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusUnauthorized, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			waits := recordRetryWaits(t)
			release := &flakyRelease{fail: func(w http.ResponseWriter, path string, _ int) bool {
				if path != retrySumsPath {
					return false
				}
				http.Error(w, `{"message":"no"}`, status)
				return true
			}}
			_, err := FetchReleaseAsset(t.Context(), testReleaseURL, release.client(t))
			require.ErrorContains(t, err, fmt.Sprint(status))
			require.NotContains(t, err.Error(), "attempts")
			require.Equal(t, 1, release.count(retrySumsPath))
			require.Empty(t, waits())
		})
	}
}

// A digest mismatch is a verdict about the bytes, so Download refuses them
// after downloading the archive exactly once.
func TestADigestMismatchFailsWithoutRetry(t *testing.T) {
	waits := recordRetryWaits(t)
	agent := &resources.Agent{Kind: resources.ServiceAgent, Publisher: "example.com", Name: "widget", Version: "1.2.3"}
	releaseURL, err := DownloadURL(agent)
	require.NoError(t, err)
	parts := strings.Split(strings.TrimPrefix(releaseURL, "https://github.com/"), "/")
	owner, repo, name := parts[0], parts[1], parts[5]
	var archiveCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + owner + "/" + repo + "/releases/tags/v1.2.3":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"tag_name":"v1.2.3","assets":[{"id":12,"name":%q,"size":7,"digest":"sha256:%s","browser_download_url":%q}]}`, name, strings.Repeat("b", 64), releaseURL)
		case "/repos/" + owner + "/" + repo + "/releases/assets/12":
			archiveCalls.Add(1)
			fmt.Fprint(w, "archive")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	routeReleaseAPI(t, server)
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")

	err = Download(t.Context(), agent)
	require.ErrorContains(t, err, "refusing to install")
	require.EqualValues(t, 1, archiveCalls.Load())
	require.Empty(t, waits())
}

// Cancelling the caller's context ends the wait between attempts: no further
// request is made, and the error carries the cancellation and the last failure.
func TestACancelledContextStopsRetrying(t *testing.T) {
	previous := releaseRetry
	t.Cleanup(func() { releaseRetry = previous })
	ctx, cancel := context.WithCancel(t.Context())
	releaseRetry.sleep = func(ctx context.Context, d time.Duration) error {
		cancel()
		// The production wait, which must return as soon as ctx ends.
		return sleepContext(ctx, time.Hour)
	}
	release := &flakyRelease{fail: func(w http.ResponseWriter, path string, _ int) bool {
		if path != retryTagPath {
			return false
		}
		badGateway(w)
		return true
	}}
	_, err := FetchReleaseAsset(ctx, testReleaseURL, release.client(t))
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorContains(t, err, "stopped after 1 attempts")
	require.ErrorContains(t, err, "502")
	require.Equal(t, 1, release.count(retryTagPath))
}

// Retry-After is honoured when it fits the bound, and a longer one fails at
// once rather than stalling a build for it.
func TestRetryAfterIsHonouredWithinTheBound(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		header    string
		wantWait  time.Duration
		wantCalls int
		wantError string
	}{
		{name: "seconds", header: "7", wantWait: 7 * time.Second, wantCalls: 2},
		{name: "too long", header: "3600", wantCalls: 1, wantError: "GitHub asked to wait 1h0m0s"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			waits := recordRetryWaits(t)
			release := &flakyRelease{fail: func(w http.ResponseWriter, path string, attempt int) bool {
				if path != retryTagPath || attempt > 1 {
					return false
				}
				w.Header().Set("Retry-After", scenario.header)
				http.Error(w, `{"message":"slow down"}`, http.StatusTooManyRequests)
				return true
			}}
			asset, err := FetchReleaseAsset(t.Context(), testReleaseURL, release.client(t))
			require.Equal(t, scenario.wantCalls, release.count(retryTagPath))
			if scenario.wantError != "" {
				require.ErrorContains(t, err, scenario.wantError)
				require.Empty(t, waits())
				return
			}
			require.NoError(t, err)
			defer asset.Body.Close()
			require.Equal(t, []time.Duration{scenario.wantWait}, waits())
		})
	}
}

func TestRetryAfterReadsSecondsDatesAndRateLimitResets(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	header := http.Header{}
	require.Zero(t, retryAfter(header, now))
	header.Set("Retry-After", "12")
	require.Equal(t, 12*time.Second, retryAfter(header, now))
	header.Set("Retry-After", now.Add(30*time.Second).Format(http.TimeFormat))
	require.Equal(t, 30*time.Second, retryAfter(header, now))
	header = http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {fmt.Sprint(now.Add(2 * time.Hour).Unix())}}
	require.Equal(t, 2*time.Hour, retryAfter(header, now))
}

// The latest-version lookup is the same idempotent GET and gets the same policy.
func TestTheLatestReleaseLookupRetriesATransientFailure(t *testing.T) {
	waits := recordRetryWaits(t)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			badGateway(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"tag_name":"v0.0.77"}`)
	}))
	t.Cleanup(server.Close)
	routeReleaseAPI(t, server)
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	tag, err := githubLatestReleaseTag(t.Context(), "codefly-dev", "service-go")
	require.NoError(t, err)
	require.Equal(t, "v0.0.77", tag)
	require.EqualValues(t, 2, calls.Load())
	require.Len(t, waits(), 1)
}

func TestTransientReleaseFailureClassification(t *testing.T) {
	now := time.Now()
	for _, err := range []error{context.Canceled, fmt.Errorf("wrapped: %w", context.DeadlineExceeded), errors.New("agent release is not published")} {
		_, transient := transientReleaseFailure(err, now)
		require.False(t, transient, err.Error())
	}
}
