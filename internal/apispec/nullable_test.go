// Package apispec holds docs/openapi.yml to what the service actually answers.
// It reads only files: no pact-go, no cgo, so it runs wherever go test does.
package apispec

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	specFile   = "../../docs/openapi.yml"
	mastersDir = "../../golden-masters"
)

type index struct {
	States []struct {
		Slug       string `json:"slug"`
		Operations []struct {
			OperationID string `json:"operationId"`
			Status      int    `json:"status"`
			File        string `json:"file"`
		} `json:"operations"`
	} `json:"states"`
}

type schema = map[string]any

// TestGoldenMastersMatchNullability walks every provider golden master against
// the response schema its operation and status document, and fails for every
// field the master answers null whose schema does not admit null (qits-3943).
// The document is OpenAPI 3.1: null is admitted by `type: [x, "null"]` or by a
// oneOf/anyOf alternative of `type: "null"`; `nullable: true` is not a keyword
// there and counts for nothing. It also fails for a field a schema lists as
// required that a master omits.
func TestGoldenMastersMatchNullability(t *testing.T) {
	spec := loadSpec(t)
	ops := operations(spec)

	raw, err := os.ReadFile(filepath.Join(mastersDir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var idx index
	if err := json.Unmarshal(raw, &idx); err != nil {
		t.Fatalf("golden-masters/index.json: %v", err)
	}

	checked := 0
	for _, st := range idx.States {
		for _, op := range st.Operations {
			name := fmt.Sprintf("%s %d (%s)", op.OperationID, op.Status, op.File)
			// file: null is the recorder's mark for an answer with no JSON
			// body (a 403 the auth middleware answers in plain text): it has
			// no nullability to check, but its operation must still exist.
			var body []byte
			if op.File != "" {
				b, err := os.ReadFile(filepath.Join(mastersDir, op.File))
				if err != nil {
					t.Errorf("%s: %v", name, err)
					continue
				}
				body = b
			}
			o, ok := ops[op.OperationID]
			if !ok {
				t.Errorf("%s: no operation %s in docs/openapi.yml", name, op.OperationID)
				continue
			}
			s, documented := responseSchema(o, op.Status)
			if !documented {
				// Only a 2xx answer must carry a documented body; an error
				// status the document lists without content has nothing to
				// hold the master to.
				if op.Status >= 200 && op.Status < 300 && len(strings.TrimSpace(string(body))) > 0 {
					t.Errorf("%s: answers a body, but docs/openapi.yml documents no application/json schema for it", name)
				}
				continue
			}
			if len(strings.TrimSpace(string(body))) == 0 {
				continue
			}
			var v any
			if err := json.Unmarshal(body, &v); err != nil {
				t.Errorf("%s: not JSON: %v", name, err)
				continue
			}
			w := walker{spec: spec}
			w.check(v, s, "$")
			for _, p := range w.nulls {
				t.Errorf("%s: %s is null, but its schema does not admit null", name, p)
			}
			for _, p := range w.missing {
				t.Errorf("%s: %s is required by its schema, but the master omits it", name, p)
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no golden master was checked")
	}
}

func loadSpec(t *testing.T) schema {
	t.Helper()
	raw, err := os.ReadFile(specFile)
	if err != nil {
		t.Fatal(err)
	}
	var spec schema
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("docs/openapi.yml: %v", err)
	}
	return spec
}

// operations maps every operationId to its operation object.
func operations(spec schema) map[string]schema {
	out := map[string]schema{}
	paths, _ := spec["paths"].(schema)
	for _, item := range paths {
		methods, _ := item.(schema)
		for _, o := range methods {
			op, ok := o.(schema)
			if !ok {
				continue
			}
			if id, ok := op["operationId"].(string); ok {
				out[id] = op
			}
		}
	}
	return out
}

// responseSchema finds the application/json schema of a status, falling back
// to its range (2XX) and then default.
func responseSchema(op schema, status int) (schema, bool) {
	responses, _ := op["responses"].(schema)
	code := strconv.Itoa(status)
	for _, key := range []string{code, code[:1] + "XX", "default"} {
		r, ok := responses[key].(schema)
		if !ok {
			continue
		}
		content, _ := r["content"].(schema)
		media, _ := content["application/json"].(schema)
		s, ok := media["schema"].(schema)
		return s, ok
	}
	return nil, false
}

type walker struct {
	spec    schema
	nulls   []string
	missing []string
}

func (w *walker) deref(ref string) schema {
	if !strings.HasPrefix(ref, "#/") {
		panic("external $ref not supported: " + ref)
	}
	var cur any = w.spec
	for _, part := range strings.Split(ref[2:], "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		m, ok := cur.(schema)
		if !ok {
			panic("unresolvable $ref " + ref)
		}
		cur = m[part]
	}
	s, ok := cur.(schema)
	if !ok {
		panic("unresolvable $ref " + ref)
	}
	return s
}

func subschemas(s schema, key string) []schema {
	list, _ := s[key].([]any)
	out := make([]schema, 0, len(list))
	for _, e := range list {
		if m, ok := e.(schema); ok {
			out = append(out, m)
		}
	}
	return out
}

// admitsNull answers whether s accepts a JSON null. Every applicator present
// must accept it: the $ref target, every allOf member, some oneOf and some
// anyOf alternative, and the schema's own type.
func (w *walker) admitsNull(s schema) bool {
	if ref, ok := s["$ref"].(string); ok && !w.admitsNull(w.deref(ref)) {
		return false
	}
	for _, m := range subschemas(s, "allOf") {
		if !w.admitsNull(m) {
			return false
		}
	}
	for _, key := range []string{"oneOf", "anyOf"} {
		alts := subschemas(s, key)
		if len(alts) == 0 {
			continue
		}
		admits := false
		for _, a := range alts {
			if w.admitsNull(a) {
				admits = true
				break
			}
		}
		if !admits {
			return false
		}
	}
	switch t := s["type"].(type) {
	case string:
		return t == "null"
	case []any:
		for _, e := range t {
			if e == "null" {
				return true
			}
		}
		return false
	}
	if enum, ok := s["enum"].([]any); ok {
		for _, e := range enum {
			if e == nil {
				return true
			}
		}
		return false
	}
	// No type of its own: an object or array shape still says "not null" to
	// every generator, so only a schema that constrains nothing admits null.
	for _, k := range []string{"properties", "items", "additionalProperties", "required"} {
		if _, ok := s[k]; ok {
			return false
		}
	}
	return true
}

// check walks v against s, recording null fields s does not admit and required
// fields v omits.
func (w *walker) check(v any, s schema, path string) {
	if s == nil {
		return
	}
	if v == nil {
		if !w.admitsNull(s) {
			w.nulls = append(w.nulls, path)
		}
		return
	}
	if ref, ok := s["$ref"].(string); ok {
		w.check(v, w.deref(ref), path)
	}
	for _, m := range subschemas(s, "allOf") {
		w.check(v, m, path)
	}
	for _, key := range []string{"oneOf", "anyOf"} {
		if alts := subschemas(s, key); len(alts) > 0 {
			w.alternatives(v, alts, path)
		}
	}
	switch val := v.(type) {
	case map[string]any:
		props, _ := s["properties"].(schema)
		if req, ok := s["required"].([]any); ok {
			for _, r := range req {
				name, _ := r.(string)
				if _, present := val[name]; !present {
					w.missing = append(w.missing, path+"."+name)
				}
			}
		}
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if sub, ok := props[k].(schema); ok {
				w.check(val[k], sub, path+"."+k)
			} else if extra, ok := s["additionalProperties"].(schema); ok {
				w.check(val[k], extra, fmt.Sprintf("%s[%q]", path, k))
			}
		}
	case []any:
		if items, ok := s["items"].(schema); ok {
			for i, e := range val {
				w.check(e, items, fmt.Sprintf("%s[%d]", path, i))
			}
		}
	}
}

// alternatives holds a non-null v to the oneOf/anyOf alternative that fits it
// best: any alternative it passes clean settles it, else the findings of the
// alternative with the fewest stand.
func (w *walker) alternatives(v any, alts []schema, path string) {
	var best *walker
	for _, a := range alts {
		if t, ok := a["type"].(string); ok && t == "null" {
			continue
		}
		try := walker{spec: w.spec}
		try.check(v, a, path)
		if len(try.nulls)+len(try.missing) == 0 {
			return
		}
		if best == nil || len(try.nulls)+len(try.missing) < len(best.nulls)+len(best.missing) {
			best = &try
		}
	}
	if best != nil {
		w.nulls = append(w.nulls, best.nulls...)
		w.missing = append(w.missing, best.missing...)
	}
}
