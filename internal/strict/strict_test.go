package strict

import (
	"errors"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestJSON(t *testing.T) {
	for raw, bad := range map[string]string{
		`{"name":"a","version":"1"}`:               "",
		`{"name":"a","Name":"b"}`:                  "differ only by case",
		`{"version":"1","version":"2"}`:            "one key twice",
		`{"a":{"x":1,"x":2}}`:                      "$.a holds",
		`[{"a":1},{"a":1}]`:                        "",
		`[{"a":1,"A":1}]`:                          "$[0] holds",
		`{"a":1} {"b":2}`:                          "more than one",
		`{"a":`:                                    "not JSON",
		`{"dependencies":{"x":"1","y":"2"},"b":3}`: "",
	} {
		err := JSON([]byte(raw))
		if bad == "" && err != nil || bad != "" && (err == nil || !strings.Contains(err.Error(), bad)) {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestYAML(t *testing.T) {
	for doc, bad := range map[string]string{
		"a: 1\nb: [x, y]\n":                "",
		"a: 1\na: 2\n":                     "twice",
		"a: &x {b: 1}\nc: *x\n":            "anchor",
		"base: {b: 1}\nc:\n  <<: {b: 2}\n": "merge key",
		"a: [\n":                           "not YAML",
		"artifacts:\n  - {type: go}\n  - {type: go}\n": "",
	} {
		err := YAML([]byte(doc))
		if bad == "" && err != nil || bad != "" && (err == nil || !strings.Contains(err.Error(), bad)) {
			t.Errorf("%q: %v", doc, err)
		}
	}
	if err := node(&yamlAlias); err == nil {
		t.Fatal("an alias node passed")
	}
}

var yamlAlias = func() yaml.Node { return yaml.Node{Kind: yaml.AliasNode, Value: "x"} }()

// Keys encoding/json folds into a field's name, and a key that differs
// only by case, are refused, by kind.
func TestJSONKeysThatFold(t *testing.T) {
	for raw, want := range map[string]error{
		"{\"\u212aind\":\"x\"}":                ErrKey,
		"{\"name\":\"a\",\"\u017fcripts\":{}}": ErrKey,
		`{"kind":"a","KIND":"b"}`:              ErrDuplicate,
		`{"a":{"b\u0001":1}}`:                  ErrKey,
	} {
		if err := JSON([]byte(raw)); !errors.Is(err, want) {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

// Every anchor, alias and merge key is refused, with a duplicate key in
// the same document too; no document text steers the error.
func TestYAMLKinds(t *testing.T) {
	for doc, want := range map[string]error{
		"twice: 1\ntwice: 2\nb: &x 1\nc: *x\n": nil,
		"b: &x 1\nc: *x\ntwice: 1\ntwice: 2\n": nil,
		"twice: &twice 1\n":                    ErrAnchor,
		"x: &twice 1\na:\n  twice: *twice\n":   ErrAnchor,
	} {
		err := YAML([]byte(doc))
		if want == nil && !errors.Is(err, ErrDuplicate) && !errors.Is(err, ErrAnchor) || want != nil && !errors.Is(err, want) {
			t.Errorf("%q: %v", doc, err)
		}
	}
}
