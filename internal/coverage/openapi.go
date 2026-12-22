package coverage

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// operation is one method under a path of the document.
type operation struct {
	id     string // operationId, "" when it has none
	method string // upper case
	path   string // the path template, without a server's prefix
}

// name is its operationId, else "METHOD /path".
func (o operation) name() string {
	if o.id != "" {
		return o.id
	}
	return o.method + " " + o.path
}

// document is what the check reads of an OpenAPI 3 document.
type document struct {
	// servers are the path prefixes of its servers, without a trailing
	// "/"; "" alone when it names none.
	servers    []string
	operations []operation // in document order
}

// methods are the members of a path that are operations.
var methods = []string{"get", "put", "post", "delete", "patch", "head", "options", "trace"}

// origin is the scheme and host of a server's url.
var origin = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://[^/]*`)

func readDocument(raw []byte) (document, error) {
	// The node tree expands no alias, so a small file stays small.
	var file yaml.Node
	if err := yaml.Unmarshal(raw, &file); err != nil {
		return document{}, err
	}
	if len(file.Content) == 0 || file.Content[0].Kind != yaml.MappingNode {
		return document{}, errors.New("not an OpenAPI document: not an object")
	}
	top := file.Content[0]
	version := member(top, "openapi")
	if v := scalar(version); !strings.HasPrefix(v, "3.") {
		if version == nil {
			v = "missing"
		} else {
			v = plain(version.Value)
		}
		return document{}, fmt.Errorf("not an OpenAPI 3 document: openapi is %s", v)
	}
	doc := document{servers: servers(member(top, "servers"))}
	paths := member(top, "paths")
	if paths == nil || paths.ShortTag() == "!!null" {
		return doc, nil
	}
	if paths.Kind != yaml.MappingNode {
		return document{}, errors.New("not an OpenAPI document: paths is not an object")
	}
	for _, p := range members(paths) {
		for _, m := range members(p.value) {
			if !slices.Contains(methods, strings.ToLower(m.key)) || m.value.Kind != yaml.MappingNode {
				continue
			}
			id := scalar(member(m.value, "operationId"))
			if strings.TrimSpace(id) == "" {
				id = ""
			}
			doc.operations = append(doc.operations, operation{id: id, method: strings.ToUpper(m.key), path: p.key})
		}
	}
	return doc, nil
}

func servers(list *yaml.Node) []string {
	var prefixes []string
	if list != nil && list.Kind == yaml.SequenceNode {
		for _, s := range list.Content {
			url := member(s, "url")
			if url == nil || !isText(url) {
				continue
			}
			prefix := strings.TrimSuffix(origin.ReplaceAllString(strings.TrimSpace(url.Value), ""), "/")
			if !slices.Contains(prefixes, prefix) {
				prefixes = append(prefixes, prefix)
			}
		}
	}
	if prefixes == nil {
		return []string{""}
	}
	return prefixes
}

type pair struct {
	key   string
	value *yaml.Node
}

// members are a mapping's members in document order; of a key twice the
// last value counts, at the first one's place. None for any other node.
func members(n *yaml.Node) []pair {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	out := make([]pair, 0, len(n.Content)/2)
	at := make(map[string]int, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, value := n.Content[i].Value, n.Content[i+1]
		if j, twice := at[key]; twice {
			out[j].value = value
			continue
		}
		at[key] = len(out)
		out = append(out, pair{key, value})
	}
	return out
}

// member is a mapping's value of key, or nil.
func member(n *yaml.Node, key string) *yaml.Node {
	for _, p := range members(n) {
		if p.key == key {
			return p.value
		}
	}
	return nil
}

// isText says whether n is a string: not a number, a boolean or null. A
// date is one too, as JSON has none.
func isText(n *yaml.Node) bool {
	return n.Kind == yaml.ScalarNode && slices.Contains([]string{"!!str", "!!timestamp"}, n.ShortTag())
}

// scalar is n's text, "" when it is none.
func scalar(n *yaml.Node) string {
	if n == nil || !isText(n) {
		return ""
	}
	return n.Value
}
