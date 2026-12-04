package proto

import (
	"encoding/json"
	"testing"

	"github.com/charmbracelet/crush/internal/config"
	"github.com/stretchr/testify/require"
)

// TestCreateWorkspaceRequestWire checks that a Workspace body, which is
// what clients send, decodes into every field of the request and maps
// back unchanged.
func TestCreateWorkspaceRequestWire(t *testing.T) {
	t.Parallel()
	ws := Workspace{
		Path:           "/tmp/project",
		ClientID:       "6f1c1c0e-9a0e-4d0b-8d58-1d6b3f6d9b11",
		PermissionMode: WorkspacePermissionModeYolo,
		Debug:          true,
		DataDir:        "/tmp/data",
		Version:        "v1.2.3",
		Env:            []string{"A=b"},
		Channels:       []string{"chan"},
		Prompts:        config.PromptPaths{"coder": "/tmp/coder.md"},
	}
	data, err := json.Marshal(ws)
	require.NoError(t, err)

	var req CreateWorkspaceRequest
	require.NoError(t, json.Unmarshal(data, &req))
	require.Equal(t, ws, req.Workspace())
}
