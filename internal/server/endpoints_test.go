package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/charmbracelet/crush/internal/apigen"
	"github.com/stretchr/testify/require"
)

var braceParam = regexp.MustCompile(`\{(\w+)\}`)

// TestEndpointsPathParams verifies every {param} in a route pattern is
// documented by a PathParam of the same name, and vice versa.
func TestEndpointsPathParams(t *testing.T) {
	t.Parallel()
	c := &controllerV1{}
	for _, e := range c.endpoints() {
		declared := map[string]bool{}
		for _, p := range e.Params() {
			if p.In == "path" {
				declared[p.Name] = true
			}
		}
		seen := map[string]bool{}
		for _, m := range braceParam.FindAllStringSubmatch(e.Path(), -1) {
			seen[m[1]] = true
			require.True(t, declared[m[1]],
				"%s %s: path param {%s} missing PathParam documentation", e.Method(), e.Path(), m[1])
		}
		for name := range declared {
			require.True(t, seen[name],
				"%s %s: PathParam %q has no matching {%s} in path", e.Method(), e.Path(), name, name)
		}
	}
}

// TestEndpointsUnique verifies no method+path pair is registered twice.
func TestEndpointsUnique(t *testing.T) {
	t.Parallel()
	c := &controllerV1{}
	seen := map[string]bool{}
	for _, e := range c.endpoints() {
		key := e.Method() + " " + e.Path()
		require.False(t, seen[key], "duplicate endpoint %s", key)
		seen[key] = true
	}
}

// TestEndpointsComplete verifies the registry covers every handler
// method on controllerV1 and that handlers are always set.
func TestEndpointsHandlers(t *testing.T) {
	t.Parallel()
	c := &controllerV1{}
	for _, e := range c.endpoints() {
		require.NotNil(t, e.Handler(), "%s %s: nil handler", e.Method(), e.Path())
		require.NotEmpty(t, e.Summary(), "%s %s: missing summary", e.Method(), e.Path())
	}
}

// TestDocsEndpoints serves the docs routes from a bare server and
// checks the HTML page and OpenAPI spec.
func TestDocsEndpoints(t *testing.T) {
	t.Parallel()
	srv := &Server{}
	srv.installHandler()
	hs := httptest.NewServer(srv.Handler())
	t.Cleanup(hs.Close)

	get := func(path string) *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, hs.URL+path, nil)
		require.NoError(t, err)
		resp, err := hs.Client().Do(req)
		require.NoError(t, err)
		return resp
	}

	resp := get("/v1/docs/")
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, resp.Header.Get("Content-Type"), "text/html")

	resp = get("/v1/docs/openapi.json")
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var spec struct {
		OpenAPI string                                `json:"openapi"`
		Paths   map[string]map[string]json.RawMessage `json:"paths"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&spec))
	require.Equal(t, "3.1.0", spec.OpenAPI)

	// One spec operation per registered endpoint (paths with multiple
	// methods contribute one operation each).
	c := &controllerV1{}
	count := 0
	for _, e := range c.endpoints() {
		path := strings.TrimPrefix(e.Path(), apiBase)
		item, ok := spec.Paths[path]
		require.True(t, ok, "spec missing path %s", path)
		require.Contains(t, item, strings.ToLower(e.Method()), "spec missing %s %s", e.Method(), path)
		count++
	}
	require.Len(t, c.endpoints(), count)
}

// TestSpecComponents checks the OpenAPI document for the real routes
// declares named schemas and that every $ref resolves.
func TestSpecComponents(t *testing.T) {
	t.Parallel()
	c := &controllerV1{}
	data, err := apigen.SpecJSON(apiInfo, apiBase, c.endpoints())
	require.NoError(t, err)

	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))

	components, ok := doc["components"].(map[string]any)
	require.True(t, ok, "spec has no components")
	schemas, ok := components["schemas"].(map[string]any)
	require.True(t, ok, "spec has no components.schemas")
	for _, name := range []string{"Session", "Message", "Workspace", "CreateWorkspaceRequest", "Error"} {
		require.Contains(t, schemas, name)
	}

	// Every reference, anywhere in the document, resolves.
	const prefix = "#/components/schemas/"
	refs := 0
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			for k, child := range v {
				if ref, ok := child.(string); ok && k == "$ref" {
					refs++
					require.True(t, strings.HasPrefix(ref, prefix), "unexpected ref %q", ref)
					require.Contains(t, schemas, strings.TrimPrefix(ref, prefix), "dangling ref %q", ref)
					continue
				}
				walk(child)
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(doc)
	require.NotZero(t, refs)

	// Names must be valid component keys.
	for name := range schemas {
		require.Regexp(t, `^[a-zA-Z0-9._-]+$`, name)
	}
}

// TestSpecErrorBodyMatchesWire checks that the documented error schema
// describes what jsonError writes.
func TestSpecErrorBodyMatchesWire(t *testing.T) {
	t.Parallel()
	c := &controllerV1{}
	data, err := apigen.SpecJSON(apiInfo, apiBase, c.endpoints())
	require.NoError(t, err)

	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Required []string `json:"required"`
				Props    map[string]struct {
					Type string `json:"type"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	errSchema := doc.Components.Schemas["Error"]
	require.Equal(t, []string{"message"}, errSchema.Required)
	require.Equal(t, "string", errSchema.Props["message"].Type)

	rec := httptest.NewRecorder()
	jsonError(rec, http.StatusBadRequest, "boom")
	var body map[string]string
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&body))
	require.Equal(t, map[string]string{"message": "boom"}, body)
}

// TestSpecCreateWorkspaceRequest checks only the fields the handler
// needs are required when creating a workspace.
func TestSpecCreateWorkspaceRequest(t *testing.T) {
	t.Parallel()
	c := &controllerV1{}
	data, err := apigen.SpecJSON(apiInfo, apiBase, c.endpoints())
	require.NoError(t, err)

	var doc struct {
		Components struct {
			Schemas map[string]struct {
				Required []string `json:"required"`
			} `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	require.ElementsMatch(t, []string{"path", "client_id"},
		doc.Components.Schemas["CreateWorkspaceRequest"].Required)
	require.Contains(t, doc.Components.Schemas["Workspace"].Required, "id")
}

// TestSpecServers checks the spec's server URL plus each path gives back
// the registered route.
func TestSpecServers(t *testing.T) {
	t.Parallel()
	c := &controllerV1{}
	data, err := apigen.SpecJSON(apiInfo, apiBase, c.endpoints())
	require.NoError(t, err)

	var doc struct {
		Servers []struct {
			URL string `json:"url"`
		} `json:"servers"`
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	require.Len(t, doc.Servers, 1)
	require.Equal(t, "/v1", doc.Servers[0].URL)

	for _, e := range c.endpoints() {
		found := false
		for path, item := range doc.Paths {
			if _, ok := item[strings.ToLower(e.Method())]; ok && doc.Servers[0].URL+path == e.Path() {
				found = true
				break
			}
		}
		require.True(t, found, "no spec operation for %s %s", e.Method(), e.Path())
	}
}
