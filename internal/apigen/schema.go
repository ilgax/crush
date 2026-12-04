package apigen

import (
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Schema is a JSON-Schema-shaped description of a Go value, derived by
// reflection. It supports the subset of JSON Schema used by the docs
// page and the OpenAPI document.
type Schema struct {
	Ref                  string             `json:"$ref,omitempty"`
	Type                 string             `json:"type,omitempty"`
	Format               string             `json:"format,omitempty"`
	Description          string             `json:"description,omitempty"`
	Properties           map[string]*Schema `json:"properties,omitempty"`
	Required             []string           `json:"required,omitempty"`
	Items                *Schema            `json:"items,omitempty"`
	AdditionalProperties *Schema            `json:"additionalProperties,omitempty"`
}

var (
	timeType  = reflect.TypeOf(time.Time{})
	errorType = reflect.TypeOf((*error)(nil)).Elem()
)

// SchemaOf derives a [Schema] from the type of v, honoring encoding/json
// tags: field names come from json tags, and fields marked omitempty are
// not required.
//
// Structs from the same package as v's type are expanded recursively;
// structs from other packages (and true type cycles) are rendered as
// free-form objects described by their type name, which keeps schemas
// for wide external types honest without inventing shape.
//
// The result is fully inlined, with no $ref. The OpenAPI document uses a
// [components] collector instead, so shared types are emitted once.
func SchemaOf(v any) *Schema {
	t := reflect.TypeOf(v)
	if t == nil {
		return &Schema{}
	}
	return schemaOf(t, rootPkg(t), &walker{expanding: map[reflect.Type]bool{}})
}

// components collects named struct schemas for the OpenAPI document's
// components.schemas section. Add each example value with [components.ref],
// then call [components.schemas] once to resolve names.
//
// Component names are the Go type name. When two distinct types share a
// name (e.g. proto.Session and backend.Session), every type in that group
// is prefixed with its package's last path element in title case
// (ProtoSession, BackendSession), so the result does not depend on the
// order in which types were discovered. If that still collides (same
// package name at different import paths), the full import path is used
// as the prefix.
type components struct {
	bodies  map[reflect.Type]*Schema
	pending []pendingRef
}

type pendingRef struct {
	t reflect.Type
	s *Schema
}

func newComponents() *components {
	return &components{bodies: map[reflect.Type]*Schema{}}
}

// ref derives a schema for the type of v in which same-package named
// structs are references into the collector. Names are only filled in
// by [components.schemas].
func (c *components) ref(v any) *Schema {
	t := reflect.TypeOf(v)
	if t == nil {
		return &Schema{}
	}
	return schemaOf(t, rootPkg(t), &walker{expanding: map[reflect.Type]bool{}, comps: c})
}

// schemas assigns final names, resolves every pending reference, and
// returns the component schemas by name.
func (c *components) schemas() map[string]*Schema {
	names := c.names()
	for _, p := range c.pending {
		p.s.Ref = "#/components/schemas/" + names[p.t]
	}
	out := make(map[string]*Schema, len(c.bodies))
	for t, body := range c.bodies {
		out[names[t]] = body
	}
	return out
}

func (c *components) names() map[reflect.Type]string {
	groups := map[string][]reflect.Type{}
	for t := range c.bodies {
		n := componentBase(t)
		groups[n] = append(groups[n], t)
	}
	names := make(map[reflect.Type]string, len(c.bodies))
	for base, ts := range groups {
		if len(ts) == 1 {
			names[ts[0]] = base
			continue
		}
		short := map[string]int{}
		for _, t := range ts {
			short[pkgPrefix(t.PkgPath(), false)]++
		}
		for _, t := range ts {
			full := short[pkgPrefix(t.PkgPath(), false)] > 1
			names[t] = pkgPrefix(t.PkgPath(), full) + base
		}
	}
	return uniqueNames(names)
}

// uniqueNames is the last resort for names that still collide, e.g.
// distinct generic instantiations that sanitize to the same string: the
// later type, in order of its Go type string, gets a numeric suffix.
func uniqueNames(names map[reflect.Type]string) map[reflect.Type]string {
	ts := make([]reflect.Type, 0, len(names))
	for t := range names {
		ts = append(ts, t)
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i].String() < ts[j].String() })
	used := map[string]bool{}
	for _, t := range ts {
		n := names[t]
		for i := 2; used[names[t]]; i++ {
			names[t] = n + strconv.Itoa(i)
		}
		used[names[t]] = true
	}
	return names
}

// componentBase returns t's name made safe for a component key, which
// OpenAPI limits to [A-Za-z0-9._-]. Generic instantiations carry type
// arguments in their names, so everything else is dropped.
func componentBase(t reflect.Type) string {
	return strings.Map(func(r rune) rune {
		if isASCIIAlnum(r) || r == '_' || r == '-' || r == '.' {
			return r
		}
		return -1
	}, t.Name())
}

func isASCIIAlnum(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

// pkgPrefix title-cases the last element of an import path, or all of
// its elements when full is set.
func pkgPrefix(path string, full bool) string {
	parts := strings.FieldsFunc(path, func(r rune) bool { return !isASCIIAlnum(r) })
	if !full && len(parts) > 1 {
		parts = parts[len(parts)-1:]
	}
	var sb strings.Builder
	for _, p := range parts {
		sb.WriteString(strings.ToUpper(p[:1]) + p[1:])
	}
	return sb.String()
}

// walker carries the state of one schema derivation. With comps nil the
// output is fully inlined; otherwise named structs go through comps and
// recursive types resolve through references.
type walker struct {
	expanding map[reflect.Type]bool
	comps     *components
}

// rootPkg returns the package path of the named type at the root of t,
// looking through pointers, slices, arrays and maps so that []pkg.T is
// bounded to pkg like pkg.T. It is used to bound struct expansion to one
// package.
func rootPkg(t reflect.Type) string {
	for {
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			t = t.Elem()
		default:
			return t.PkgPath()
		}
	}
}

func schemaOf(t reflect.Type, pkg string, w *walker) *Schema {
	switch t {
	case timeType:
		return &Schema{Type: "string", Format: "date-time"}
	case errorType:
		return &Schema{Type: "string"}
	}

	switch t.Kind() {
	case reflect.Pointer:
		return schemaOf(t.Elem(), pkg, w)
	case reflect.Bool:
		return &Schema{Type: "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return &Schema{Type: "integer"}
	case reflect.Float32, reflect.Float64:
		return &Schema{Type: "number"}
	case reflect.String:
		return &Schema{Type: "string"}
	case reflect.Slice, reflect.Array:
		return &Schema{Type: "array", Items: schemaOf(t.Elem(), pkg, w)}
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			return &Schema{Type: "object"}
		}
		return &Schema{Type: "object", AdditionalProperties: schemaOf(t.Elem(), pkg, w)}
	case reflect.Struct:
		return structSchema(t, pkg, w)
	default:
		// Interfaces (including any) and anything else: free-form.
		return &Schema{}
	}
}

func structSchema(t reflect.Type, pkg string, w *walker) *Schema {
	// Anonymous structs have no package of their own: they belong to
	// whoever declares the field, so they are always expanded inline.
	if t.Name() != "" && t.PkgPath() != pkg {
		return &Schema{Type: "object", Description: t.String()}
	}
	if w.comps != nil && t.Name() != "" {
		// Register before walking the body so recursive types find
		// themselves and stop.
		ref := &Schema{}
		w.comps.pending = append(w.comps.pending, pendingRef{t, ref})
		if _, ok := w.comps.bodies[t]; !ok {
			body := &Schema{}
			w.comps.bodies[t] = body
			*body = *structBody(t, pkg, w)
		}
		return ref
	}
	return structBody(t, pkg, w)
}

// structBody expands the fields of t. It cuts type cycles that are not
// broken by a reference: all of them when inlining, and embedded ones
// otherwise.
func structBody(t reflect.Type, pkg string, w *walker) *Schema {
	if w.expanding[t] {
		return &Schema{Type: "object", Description: t.String()}
	}
	w.expanding[t] = true
	defer delete(w.expanding, t)

	s := &Schema{Type: "object"}
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if f.Anonymous && name == "" {
			// Embedded structs contribute their fields, per
			// encoding/json semantics, even when the embedded
			// type itself is unexported.
			emb := embeddedBody(f.Type, pkg, w)
			for k, v := range emb.Properties {
				if s.Properties == nil {
					s.Properties = map[string]*Schema{}
				}
				s.Properties[k] = v
			}
			for _, r := range emb.Required {
				s.addRequired(r)
			}
			continue
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		if s.Properties == nil {
			s.Properties = map[string]*Schema{}
		}
		s.Properties[name] = schemaOf(f.Type, pkg, w)
		if !strings.Contains(opts, "omitempty") {
			s.addRequired(name)
		}
	}
	return s
}

// addRequired appends name unless already listed, since JSON Schema
// requires the entries to be unique and an outer field can shadow an
// embedded one.
func (s *Schema) addRequired(name string) {
	if !slices.Contains(s.Required, name) {
		s.Required = append(s.Required, name)
	}
}

// embeddedBody returns the schema whose properties an embedded field
// flattens into its parent. Same-package structs are always expanded in
// place, never referenced, since a reference has no properties to merge.
func embeddedBody(t reflect.Type, pkg string, w *walker) *Schema {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() == reflect.Struct && t.PkgPath() == pkg {
		return structBody(t, pkg, w)
	}
	return schemaOf(t, pkg, w)
}
