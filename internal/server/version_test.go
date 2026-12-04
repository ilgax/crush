package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/charmbracelet/crush/internal/backend"
	"github.com/charmbracelet/crush/internal/proto"
	"github.com/charmbracelet/crush/internal/version"
	"github.com/stretchr/testify/require"
)

func TestGetVersionReportsAPIVersionAndCapabilities(t *testing.T) {
	t.Parallel()

	srv := &Server{}
	srv.backend = backend.New(context.Background(), nil, func() {})
	srv.installHandler()

	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, hs.URL+"/v1/version", nil)
	require.NoError(t, err)
	resp, err := hs.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	var vi proto.VersionInfo
	require.NoError(t, json.Unmarshal(body, &vi))

	// Existing fields are unchanged.
	require.Equal(t, version.Version, vi.Version)
	require.Equal(t, version.Commit, vi.Commit)
	require.Equal(t, version.BuildID, vi.BuildID)
	require.NotEmpty(t, vi.GoVersion)
	require.NotEmpty(t, vi.Platform)

	require.Equal(t, proto.APIVersion, vi.APIVersion)
	require.GreaterOrEqual(t, vi.APIVersion, 1)
	require.NotEmpty(t, vi.Capabilities)
	require.True(t, slices.IsSorted(vi.Capabilities), "capabilities must be sorted: %v", vi.Capabilities)
	require.Len(t, slices.Compact(slices.Clone(vi.Capabilities)), len(vi.Capabilities), "capabilities must be unique")
	require.True(t, vi.Has(proto.CapabilitySSE))

	// The wire names are the documented ones.
	var raw map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &raw))
	require.Contains(t, raw, "api_version")
	require.Contains(t, raw, "capabilities")
}
