package runnable_test

import (
	"strings"
	"testing"

	"github.com/codefly-dev/core/runnable"
	"github.com/stretchr/testify/require"
)

func TestToolReviewIsNotExecutable(t *testing.T) {
	b := connectBinding()
	b.Policy.Tool = exposedTool()
	b.ToolPublished = true
	verified, err := runnable.DecodePrepared(encoded(t, b))
	require.NoError(t, err)
	raw, err := runnable.EncodeToolReview(verified)
	require.NoError(t, err)
	_, err = runnable.DecodePrepared(raw)
	require.ErrorIs(t, err, runnable.ErrInvalid)
	for _, hidden := range []string{b.Call.Address, b.Policy.Tool.Description, "contract", "audience", "timeout"} {
		require.NotContains(t, string(raw), hidden)
	}
	got, err := runnable.DecodeToolReview(raw)
	require.NoError(t, err)
	require.Equal(t, b.Policy.Tool.Name, got.Name)
	require.Equal(t, b.Policy.Tool.Effect, got.Effect)
	require.Equal(t, b.Operation.Spelling, got.Method)
	require.Len(t, got.InvokeScopes, 1)
	require.Len(t, got.LookupScopes, 1)
	for _, bad := range []string{
		string(encoded(t, b)), `{"version":1}`, `{"version":1,"tool":null,"tool":null}`,
		strings.Replace(string(raw), `"version":1`, `"version":2`, 1),
		strings.Replace(string(raw), `"effect":2`, `"effect":99`, 1),
		strings.Replace(string(raw), `"acme.item"`, `""`, 1),
		strings.Replace(string(raw), connectSpelling, "/invalid", 1),
	} {
		_, err := runnable.DecodeToolReview([]byte(bad))
		require.ErrorIs(t, err, runnable.ErrInvalid, bad)
	}
	verified.ToolPublished = false
	raw, err = runnable.EncodeToolReview(verified)
	require.NoError(t, err)
	require.JSONEq(t, `{"version":1,"tool":null}`, string(raw))
	hidden, err := runnable.DecodeToolReview(raw)
	require.NoError(t, err)
	require.Nil(t, hidden)
	verified.Contract = nil
	_, err = runnable.EncodeToolReview(verified)
	require.ErrorIs(t, err, runnable.ErrInvalid)
}

func TestToolReviewOmitsPublishedRESTBindings(t *testing.T) {
	b := restBinding()
	b.ToolPublished = true
	b.Policy.Tool = exposedTool()
	verified, err := runnable.DecodePrepared(encoded(t, b))
	require.NoError(t, err)
	review, err := runnable.ReviewPrepared(verified)
	require.NoError(t, err)
	require.Nil(t, review)
}
