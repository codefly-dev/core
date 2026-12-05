package readiness

import (
	"context"
	"errors"
	"net/http"
)

// HTTPStatus observes the response to a GET on a resolved workload endpoint.
// The caller supplies the client's timeout and redirect policy. The response
// body is closed before returning. Every HTTP status is reported so the agent
// can distinguish a running listener from an application-level health verdict.
func HTTPStatus(ctx context.Context, client *http.Client, address string) (int, error) {
	if client == nil {
		return 0, errors.New("readiness HTTP client is required")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return 0, err
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	return response.StatusCode, nil
}
