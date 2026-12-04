package proto

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCapabilitiesSortedAndUnique(t *testing.T) {
	t.Parallel()

	caps := Capabilities()
	require.NotEmpty(t, caps)
	require.True(t, slices.IsSorted(caps), "capabilities must be sorted: %v", caps)
	require.Len(t, slices.Compact(slices.Clone(caps)), len(caps), "capabilities must be unique")
	for _, c := range caps {
		require.NotEmpty(t, c)
	}
}

func TestCapabilitiesReturnsCopy(t *testing.T) {
	t.Parallel()

	caps := Capabilities()
	caps[0] = "mutated"
	require.NotEqual(t, Capability("mutated"), Capabilities()[0])
}

func TestVersionInfoJSON(t *testing.T) {
	t.Parallel()

	in := VersionInfo{
		Version:      "v1.2.3",
		Commit:       "abc",
		BuildID:      "id",
		GoVersion:    "go1",
		Platform:     "linux/amd64",
		APIVersion:   APIVersion,
		Capabilities: Capabilities(),
	}
	data, err := json.Marshal(in)
	require.NoError(t, err)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(data, &raw))
	require.ElementsMatch(t, []string{
		"version", "commit", "build_id", "go_version", "platform",
		"api_version", "capabilities",
	}, mapKeys(raw))
	require.InDelta(t, float64(APIVersion), raw["api_version"], 0)

	var out VersionInfo
	require.NoError(t, json.Unmarshal(data, &out))
	require.Equal(t, in, out)
	require.True(t, out.Has(CapabilitySSE))
	require.False(t, out.Has("nope"))
}

// TestVersionInfoOldServer checks that a response from a server that
// predates api_version and capabilities still decodes.
func TestVersionInfoOldServer(t *testing.T) {
	t.Parallel()

	var vi VersionInfo
	require.NoError(t, json.Unmarshal([]byte(`{"version":"v0.104.0","commit":"c","build_id":"b","go_version":"go1","platform":"linux/amd64"}`), &vi))
	require.Equal(t, "v0.104.0", vi.Version)
	require.Zero(t, vi.APIVersion)
	require.Empty(t, vi.Capabilities)
	require.False(t, vi.Has(CapabilitySSE))
}

func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
