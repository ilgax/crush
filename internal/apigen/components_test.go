package apigen

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type leaf struct {
	Value string `json:"value"`
}

type branch struct {
	Name   string  `json:"name"`
	Leaf   leaf    `json:"leaf"`
	Leaves []*leaf `json:"leaves,omitempty"`
	Anon   struct {
		N int `json:"n"`
	} `json:"anon"`
}

func TestComponentsRefs(t *testing.T) {
	t.Parallel()
	c := newComponents()
	root := c.ref(branch{})
	schemas := c.schemas()

	require.Equal(t, "#/components/schemas/branch", root.Ref)
	require.Empty(t, root.Type)
	require.Contains(t, schemas, "branch")
	require.Contains(t, schemas, "leaf")

	body := schemas["branch"]
	require.Equal(t, "object", body.Type)
	require.Equal(t, "#/components/schemas/leaf", body.Properties["leaf"].Ref)
	require.Equal(t, "array", body.Properties["leaves"].Type)
	require.Equal(t, "#/components/schemas/leaf", body.Properties["leaves"].Items.Ref)
	require.ElementsMatch(t, []string{"name", "leaf", "anon"}, body.Required)
}

func TestComponentsAnonymousStructInline(t *testing.T) {
	t.Parallel()
	c := newComponents()
	c.ref(branch{})
	schemas := c.schemas()

	anon := schemas["branch"].Properties["anon"]
	require.Empty(t, anon.Ref)
	require.Equal(t, "object", anon.Type)
	require.Equal(t, "integer", anon.Properties["n"].Type)

	// A root that is itself anonymous stays inline and adds no component.
	c = newComponents()
	s := c.ref(struct {
		X string `json:"x"`
	}{})
	require.Empty(t, s.Ref)
	require.Equal(t, "string", s.Properties["x"].Type)
	require.Empty(t, c.schemas())
}

func TestComponentsRecursion(t *testing.T) {
	t.Parallel()
	c := newComponents()
	root := c.ref(cyc{})
	schemas := c.schemas()

	require.Equal(t, "#/components/schemas/cyc", root.Ref)
	require.Len(t, schemas, 1)
	require.Equal(t, "#/components/schemas/cyc", schemas["cyc"].Properties["child"].Ref)
}

func TestComponentsEmbeddedFlattened(t *testing.T) {
	t.Parallel()
	c := newComponents()
	c.ref(embeds{})
	schemas := c.schemas()

	require.Contains(t, schemas["embeds"].Properties, "value")
	require.Contains(t, schemas["embeds"].Properties, "extra")
	require.NotContains(t, schemas, "nested")
}

func TestComponentsForeignStructsStayFreeForm(t *testing.T) {
	t.Parallel()
	type holder struct {
		Header http.Header `json:"header"`
		Cookie http.Cookie `json:"cookie"`
	}
	c := newComponents()
	c.ref(holder{})
	body := c.schemas()["holder"]

	require.Empty(t, body.Properties["cookie"].Ref)
	require.Equal(t, "http.Cookie", body.Properties["cookie"].Description)
}

// URL shares its Go name with net/url.URL.
type URL struct {
	Raw string `json:"raw"`
}

func TestComponentsNameCollision(t *testing.T) {
	t.Parallel()

	for _, order := range [][]any{{URL{}, url.URL{}}, {url.URL{}, URL{}}} {
		c := newComponents()
		refs := []*Schema{c.ref(order[0]), c.ref(order[1])}
		schemas := c.schemas()

		// Both colliding types are prefixed, whatever the order.
		require.Contains(t, schemas, "ApigenURL")
		require.Contains(t, schemas, "UrlURL")
		require.NotContains(t, schemas, "URL")
		require.Contains(t, schemas, "Userinfo") // Pulled in by url.URL.
		for i, v := range order {
			want := "#/components/schemas/ApigenURL"
			if _, ok := v.(url.URL); ok {
				want = "#/components/schemas/UrlURL"
			}
			require.Equal(t, want, refs[i].Ref)
		}
		require.Contains(t, schemas["ApigenURL"].Properties, "raw")
		require.Contains(t, schemas["UrlURL"].Properties, "Scheme")
	}
}

type box[T any] struct {
	V T `json:"v"`
}

func TestComponentNamesAreValidKeys(t *testing.T) {
	t.Parallel()
	c := newComponents()
	c.ref(box[int]{})
	c.ref(box[leaf]{})
	valid := regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)
	schemas := c.schemas()
	require.Len(t, schemas, 3) // box[int], box[leaf], leaf.
	for name := range schemas {
		require.Regexp(t, valid, name)
	}
}

func TestUniqueNames(t *testing.T) {
	t.Parallel()
	names := uniqueNames(map[reflect.Type]string{
		reflect.TypeFor[leaf]():   "X",
		reflect.TypeFor[branch](): "X",
	})
	require.ElementsMatch(t, []string{"X", "X2"}, []string{
		names[reflect.TypeFor[leaf]()], names[reflect.TypeFor[branch]()],
	})
	// The later type by Go type string gets the suffix.
	require.Equal(t, "X2", names[reflect.TypeFor[leaf]()])
}

func TestSpecJSONComponents(t *testing.T) {
	t.Parallel()
	info := Info{Title: "Test API", Version: "1.0", ErrorBody: leaf{}}
	noop := func(http.ResponseWriter, *http.Request) {}
	data, err := SpecJSON(info, "/v1", []Endpoint{
		Post("/v1/things").Accepts(branch{}).Responds(branch{}).Fails(400).Handle(noop),
		Get("/v1/things").Responds([]branch{}).Handle(noop),
	})
	require.NoError(t, err)

	var spec struct {
		OpenAPI string `json:"openapi"`
		Info    struct {
			Title   string `json:"title"`
			Version string `json:"version"`
		} `json:"info"`
		Paths      map[string]map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	require.NoError(t, json.Unmarshal(data, &spec))
	require.Equal(t, "Test API", spec.Info.Title)
	require.Equal(t, "1.0", spec.Info.Version)
	require.Contains(t, spec.Components.Schemas, "branch")
	require.Contains(t, spec.Components.Schemas, "leaf")
	require.Equal(t, 1, strings.Count(string(data), `"value": {`), "leaf defined once")

	// Operations point at components instead of inlining them.
	text := string(data)
	require.Contains(t, text, `"$ref": "#/components/schemas/branch"`)
	require.Contains(t, text, `"$ref": "#/components/schemas/leaf"`)
}

func TestSpecJSONErrorBody(t *testing.T) {
	t.Parallel()
	noop := func(http.ResponseWriter, *http.Request) {}
	endpoints := []Endpoint{Get("/v1/x").Fails(404).Handle(noop)}

	data, err := SpecJSON(Info{ErrorBody: leaf{}}, "/v1", endpoints)
	require.NoError(t, err)
	require.Contains(t, string(data), `"#/components/schemas/leaf"`)

	data, err = SpecJSON(Info{}, "/v1", endpoints)
	require.NoError(t, err)
	require.NotContains(t, string(data), "components")
	require.Contains(t, string(data), `"404"`)
}

func TestSchemaOfStaysInline(t *testing.T) {
	t.Parallel()
	s := SchemaOf(branch{})
	require.Empty(t, s.Ref)
	require.Empty(t, s.Properties["leaf"].Ref)
	require.Equal(t, "string", s.Properties["leaf"].Properties["value"].Type)
}

func TestComponentsRootThroughContainers(t *testing.T) {
	t.Parallel()
	c := newComponents()
	list := c.ref([]leaf{})
	m := c.ref(map[string]leaf{})

	require.Contains(t, c.schemas(), "leaf")
	require.Equal(t, "#/components/schemas/leaf", list.Items.Ref)
	require.Equal(t, "#/components/schemas/leaf", m.AdditionalProperties.Ref)
}

type dupA struct {
	ID string `json:"id"`
}

type dupB struct {
	dupA
	ID2 string `json:"id2"`
	ID  string `json:"id"`
}

func TestSchemaRequiredHasNoDuplicates(t *testing.T) {
	t.Parallel()
	// dupB's own "id" shadows the embedded one; required must not list it
	// twice, which JSON Schema forbids.
	s := SchemaOf(dupB{})
	require.ElementsMatch(t, []string{"id", "id2"}, s.Required)
}

func TestSpecJSONServers(t *testing.T) {
	t.Parallel()
	noop := func(http.ResponseWriter, *http.Request) {}
	endpoints := []Endpoint{Get("/v1/x").Handle(noop)}

	data, err := SpecJSON(Info{}, "/v1", endpoints)
	require.NoError(t, err)
	require.Contains(t, string(data), `"servers": [`)
	require.Contains(t, string(data), `"url": "/v1"`)

	data, err = SpecJSON(Info{}, "", endpoints)
	require.NoError(t, err)
	require.NotContains(t, string(data), "servers")
}
