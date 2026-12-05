package readiness

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHTTPStatusObservesTheResolvedEndpointAndCallerLifetime(t *testing.T) {
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/warming" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(endpoint.Close)
	status, err := HTTPStatus(t.Context(), endpoint.Client(), endpoint.URL+"/warming")
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, status)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = HTTPStatus(ctx, endpoint.Client(), endpoint.URL)
	require.ErrorIs(t, err, context.Canceled)
	_, err = HTTPStatus(t.Context(), nil, endpoint.URL)
	require.Error(t, err)
	_, err = HTTPStatus(t.Context(), endpoint.Client(), "://")
	require.Error(t, err)
}
