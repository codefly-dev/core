package manager

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/google/go-github/v89/github"
)

// releaseRetryPolicy bounds how the loader repeats an idempotent GET against
// GitHub's release API when the answer says nothing about the release: a 5xx,
// a 429, or a transport failure before a response arrived. Everything else —
// a 4xx, a missing or ambiguous asset, a digest that does not match — is a
// verdict about the release and fails on the first attempt.
//
// shared.Retry was not reused: it sleeps without the caller's context, retries
// every error alike, and has no jitter or Retry-After.
type releaseRetryPolicy struct {
	// attempts is the total number of requests made, the first included.
	attempts int
	// base is the backoff before the second attempt; each later one doubles,
	// up to ceiling. The wait is jittered over its upper half so concurrent
	// CI jobs hitting the same outage do not retry in lockstep.
	base, ceiling time.Duration
	// maxRetryAfter is the longest wait a server may ask for. A longer one is
	// a rate limit nobody should sit out inside a build, so it fails at once.
	maxRetryAfter time.Duration
	// sleep waits for d or until ctx ends; now reads the clock a rate-limit
	// reset is measured against; jitter returns a value in [0, n). They are
	// fields so tests prove the policy without waiting real seconds.
	sleep  func(ctx context.Context, d time.Duration) error
	now    func() time.Time
	jitter func(n int64) int64
}

// releaseRetry is the policy every release lookup and download uses: five
// attempts spend at most ~7.5s of backoff (0.5s, 1s, 2s, 4s), enough to ride
// out a load-balancer 502 without hiding an outage.
var releaseRetry = releaseRetryPolicy{
	attempts:      5,
	base:          500 * time.Millisecond,
	ceiling:       8 * time.Second,
	maxRetryAfter: time.Minute,
	sleep:         sleepContext,
	now:           time.Now,
	jitter:        rand.Int64N,
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// do runs request until it succeeds, fails with a verdict, exhausts the
// attempts, or ctx ends. An exhausted or interrupted retry names how many
// attempts were made, wrapping the last failure so callers still classify it.
func (p releaseRetryPolicy) do(ctx context.Context, request func() error) error {
	var last error
	for attempt := 1; ; attempt++ {
		last = request()
		if last == nil {
			return nil
		}
		if ctx.Err() != nil {
			if attempt == 1 {
				return last
			}
			return fmt.Errorf("stopped after %d attempts: %w (last failure: %v)", attempt, ctx.Err(), last)
		}
		retryAfter, transient := transientReleaseFailure(last, p.now())
		if !transient {
			return last
		}
		if attempt >= p.attempts {
			return fmt.Errorf("gave up after %d attempts: %w", attempt, last)
		}
		if retryAfter > p.maxRetryAfter {
			return fmt.Errorf("GitHub asked to wait %s, longer than the %s a release fetch waits (after %d attempts): %w", retryAfter, p.maxRetryAfter, attempt, last)
		}
		if err := p.sleep(ctx, max(p.backoff(attempt), retryAfter)); err != nil {
			return fmt.Errorf("stopped after %d attempts: %w (last failure: %v)", attempt, err, last)
		}
	}
}

// backoff is the jittered wait after the given failed attempt (1-based).
func (p releaseRetryPolicy) backoff(attempt int) time.Duration {
	d := p.base
	for i := 1; i < attempt && d < p.ceiling; i++ {
		d *= 2
	}
	d = min(d, p.ceiling)
	half := int64(d / 2)
	if half <= 0 {
		return d
	}
	return time.Duration(half + p.jitter(half+1))
}

// transientReleaseFailure reports whether err is a failure a repeat of the same
// GET can cure, and how long the server asked to be left alone first.
func transientReleaseFailure(err error, now time.Time) (time.Duration, bool) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return 0, false
	}
	if response := githubResponse(err); response != nil {
		status := response.StatusCode
		if status != http.StatusTooManyRequests && status < http.StatusInternalServerError {
			return 0, false
		}
		return retryAfter(response.Header, now), true
	}
	// A certificate GitHub's host does not verify against will not verify on
	// the next attempt either.
	var certificate *tls.CertificateVerificationError
	if errors.As(err, &certificate) {
		return 0, false
	}
	var urlErr *url.Error
	var netErr net.Error
	if errors.As(err, &urlErr) || errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF) {
		return 0, true
	}
	return 0, false
}

// githubResponse is the HTTP response behind a go-github failure, if any.
func githubResponse(err error) *http.Response {
	var response *github.ErrorResponse
	if errors.As(err, &response) {
		return response.Response
	}
	var primary *github.RateLimitError
	if errors.As(err, &primary) {
		return primary.Response
	}
	var secondary *github.AbuseRateLimitError
	if errors.As(err, &secondary) {
		return secondary.Response
	}
	return nil
}

// retryAfter reads the wait a response asks for: Retry-After in seconds or as
// an HTTP date, else — for an exhausted primary rate limit — the time until
// X-RateLimit-Reset. Zero when the response asks for nothing.
func retryAfter(header http.Header, now time.Time) time.Duration {
	if value := header.Get("Retry-After"); value != "" {
		if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
			return max(time.Duration(seconds)*time.Second, 0)
		}
		if at, err := http.ParseTime(value); err == nil {
			return max(at.Sub(now), 0)
		}
	}
	if header.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return max(time.Unix(reset, 0).Sub(now), 0)
		}
	}
	return 0
}
