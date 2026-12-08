// Package strict refuses repository documents that two parsers could read
// differently: JSON with a key twice in one object, or two keys that differ
// only by case (encoding/json matches a struct field case-insensitively and
// takes the last); YAML with a key twice, an anchor, an alias or a merge
// key. A decision on a repository file is made only on a document that
// passes.
package strict

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"
)

// The kinds of refusal; an error wraps one, and is matched with errors.Is,
// never by its text.
var (
	ErrDuplicate = errors.New("a key twice")
	ErrKey       = errors.New("a key that is not plain printable ASCII")
	ErrAnchor    = errors.New("an anchor, an alias or a merge key")
)

// printableASCII says whether key is only bytes 0x20-0x7e: encoding/json
// matches a struct field with Unicode case folding (U+212A KELVIN SIGN is
// "k", U+017F LONG S is "s"), so any other key could bind to a field
// under a name no check compared.
func printableASCII(key string) bool {
	for i := 0; i < len(key); i++ {
		if key[i] < 0x20 || key[i] > 0x7e {
			return false
		}
	}
	return true
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// JSON says what makes raw ambiguous, or nil: it must be one JSON value,
// with no key twice in an object, not even in another case.
func JSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := value(d, "$"); err != nil {
		return err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("it holds more than one JSON value")
	}
	return nil
}

func value(d *json.Decoder, at string) error {
	tok, err := d.Token()
	if err != nil {
		return fmt.Errorf("it is not JSON: %v", err)
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '[':
		for i := 0; d.More(); i++ {
			if err := value(d, fmt.Sprintf("%s[%d]", at, i)); err != nil {
				return err
			}
		}
	case '{':
		seen := map[string]string{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return fmt.Errorf("it is not JSON: %v", err)
			}
			key, _ := k.(string)
			if !printableASCII(key) {
				return fmt.Errorf("%w: %s holds the key %q, which is not plain printable ASCII", ErrKey, at, key)
			}
			folded := asciiLower(key)
			if first, dup := seen[folded]; dup {
				return fmt.Errorf("%w: %s holds the key %q and %q: one key twice, or two that differ only by case", ErrDuplicate, at, first, key)
			}
			seen[folded] = key
			if err := value(d, at+"."+key); err != nil {
				return err
			}
		}
	}
	_, err = d.Token() // the closing delimiter
	return err
}

// YAML says what makes content ambiguous, or nil: no key twice in a
// mapping, no anchor, no alias, no merge key.
func YAML(content []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return fmt.Errorf("it is not YAML: %v", err)
	}
	return node(&doc)
}

func node(n *yaml.Node) error {
	switch {
	case n.Kind == yaml.AliasNode:
		return fmt.Errorf("%w: line %d: an alias; write the value out", ErrAnchor, n.Line)
	case n.Anchor != "":
		return fmt.Errorf("%w: line %d: an anchor; write the value out", ErrAnchor, n.Line)
	case n.Tag == "!!merge":
		return fmt.Errorf("%w: line %d: a merge key (<<); write the keys out", ErrAnchor, n.Line)
	}
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind == yaml.ScalarNode {
				if seen[k.Value] {
					return fmt.Errorf("%w: line %d: a key twice in one mapping", ErrDuplicate, k.Line)
				}
				seen[k.Value] = true
			}
		}
	}
	for _, c := range n.Content {
		if err := node(c); err != nil {
			return err
		}
	}
	return nil
}
