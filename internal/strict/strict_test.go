package strict

import (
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
