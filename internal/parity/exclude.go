package parity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Ignoring an entry from the parity view (qits-3721): the exclusion goes
// into the release.yml of the app that lacks the operation, which is where
// the check reads it. It is inserted as text, so the file's comments,
// blank lines and quoting stay as they are and the diff is the new lines
// only; the result is read back and must differ from the original in that
// exclusion alone.

// MaxReasonLength is the longest reason an exclusion takes, in characters.
const MaxReasonLength = 500

// operationRule is an operationId the exclusion writes as a plain key.
var operationRule = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)

// The refusals of AddExclusion that are no fault of the file.
var (
	// ErrNoMirror: the file declares no contracts.mirror, so no check reads
	// an exclusion there.
	ErrNoMirror = errors.New("the release.yml declares no contracts.mirror")
	// ErrAlreadyExcluded: the operation, or its whole provider, is excluded.
	ErrAlreadyExcluded = errors.New("the operation is excluded already")
	// ErrNotEditable: the part of the file the exclusion goes into is
	// written in a form AddExclusion does not edit (flow style).
	ErrNotEditable = errors.New("the contracts.mirror of the release.yml is not in block style")
)

// CheckExclusion says whether provider, operation and reason make an
// exclusion AddExclusion writes, and answers the reason trimmed.
func CheckExclusion(provider, operation, reason string) (string, error) {
	if !providerRule.MatchString(provider) {
		return "", fmt.Errorf("provider %q is not a provider's repository name", provider)
	}
	if !operationRule.MatchString(operation) {
		return "", fmt.Errorf("operationId %q is not an operationId", operation)
	}
	reason = strings.TrimSpace(reason)
	switch {
	case reason == "":
		return "", errors.New("an exclusion needs its reason")
	case strings.ContainsAny(reason, "\r\n"):
		return "", errors.New("the reason is one line")
	case utf8.RuneCountInString(reason) > MaxReasonLength:
		return "", fmt.Errorf("the reason is at most %d characters", MaxReasonLength)
	case !utf8.ValidString(reason):
		return "", errors.New("the reason is not UTF-8")
	}
	return reason, nil
}

// AddExclusion answers content with contracts.mirror.excluded.<provider>.<operation>
// set to reason, inserted as text among its siblings (before the first one
// that sorts after it), with their indentation. A missing provider block
// or excluded key is added.
func AddExclusion(content []byte, provider, operation, reason string) ([]byte, error) {
	reason, err := CheckExclusion(provider, operation, reason)
	if err != nil {
		return nil, err
	}
	before, err := ReadContracts(content)
	if err != nil {
		return nil, err
	}
	if before == nil || before.Mirror == nil {
		return nil, ErrNoMirror
	}
	if before.Mirror.excludes(provider, operation) {
		return nil, ErrAlreadyExcluded
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, err
	}
	root := doc.Content[0]
	_, contracts := entry(root, "contracts")
	mirrorKey, mirrorNode := entry(contracts, "mirror")
	for _, n := range []*yaml.Node{root, contracts, mirrorNode} {
		if n.Style&yaml.FlowStyle != 0 {
			return nil, ErrNotEditable
		}
	}
	quoted, err := quote(reason)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(content), "\n")
	var at int
	var add []string
	exKey, ex := entry(mirrorNode, "excluded")
	switch {
	case ex == nil:
		// excluded goes last in the mirror.
		in := childIndent(mirrorKey, mirrorNode, 2)
		step := 2
		at = endOf(lines, mirrorNode.Content[len(mirrorNode.Content)-2], mirrorNode.Content[len(mirrorNode.Content)-1])
		add = []string{pad(in) + "excluded:", pad(in+step) + provider + ":", pad(in+2*step) + operation + ": " + quoted}
	case ex.Style&yaml.FlowStyle != 0:
		return nil, ErrNotEditable
	default:
		pKey, pv := entry(ex, provider)
		switch {
		case pv == nil:
			in := childIndent(exKey, ex, 2)
			step := stepOf(ex)
			at = insertionLine(lines, exKey, ex, provider)
			add = []string{pad(in) + provider + ":", pad(in+step) + operation + ": " + quoted}
		case pv.Kind != yaml.MappingNode:
			return nil, ErrAlreadyExcluded
		case pv.Style&yaml.FlowStyle != 0:
			return nil, ErrNotEditable
		default:
			at = insertionLine(lines, pKey, pv, operation)
			add = []string{pad(childIndent(pKey, pv, 2)) + operation + ": " + quoted}
		}
	}
	out := append(append(append([]string{}, lines[:at]...), add...), lines[at:]...)
	written := []byte(strings.Join(out, "\n"))
	if err := sameBut(before, written, provider, operation, reason); err != nil {
		return nil, err
	}
	return written, nil
}

// sameBut holds the written file to the original plus the one exclusion.
func sameBut(before *Contracts, written []byte, provider, operation, reason string) error {
	after, err := ReadContracts(written)
	if err != nil {
		return fmt.Errorf("the edited release.yml does not read back: %w", err)
	}
	want := *before.Mirror
	want.Excluded = maps.Clone(before.Mirror.Excluded)
	if want.Excluded == nil {
		want.Excluded = map[string]Exclusion{}
	}
	e := want.Excluded[provider]
	ops := maps.Clone(e.Operations)
	if ops == nil {
		ops = map[string]string{}
	}
	ops[operation] = reason
	want.Excluded[provider] = Exclusion{Reason: e.Reason, Operations: ops}
	if after == nil || after.Mirror == nil || !reflect.DeepEqual(after.Pacts, before.Pacts) || !reflect.DeepEqual(*after.Mirror, want) {
		return errors.New("the edited release.yml reads back as more than the one exclusion; nothing is written")
	}
	return nil
}

// entry is the key and value nodes of key in mapping m; nils when absent.
func entry(m *yaml.Node, key string) (*yaml.Node, *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i], m.Content[i+1]
		}
	}
	return nil, nil
}

// childIndent is the indentation of m's keys, or the key's plus def for an
// empty m.
func childIndent(key, m *yaml.Node, def int) int {
	if len(m.Content) > 0 {
		return m.Content[0].Column - 1
	}
	return key.Column - 1 + def
}

// stepOf is how far the providers of excluded indent their operations,
// read off the first provider block; 2 when there is none.
func stepOf(ex *yaml.Node) int {
	for i := 0; i+1 < len(ex.Content); i += 2 {
		if v := ex.Content[i+1]; v.Kind == yaml.MappingNode && len(v.Content) > 0 && v.Content[0].Column > ex.Content[i].Column {
			return v.Content[0].Column - ex.Content[i].Column
		}
	}
	return 2
}

// insertionLine is the index into lines a new key of m goes before: after
// the entry preceding the first key that sorts after name, or after key's
// own line when that is m's first.
func insertionLine(lines []string, key, m *yaml.Node, name string) int {
	idx := len(m.Content) / 2
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value > name {
			idx = i / 2
			break
		}
	}
	if idx == 0 {
		return key.Line
	}
	return endOf(lines, m.Content[2*idx-2], m.Content[2*idx-1])
}

// endOf is the 1-based last line of the entry key: value, which is also
// the index into lines just past it: the last line any node of it starts
// on, then every line after that is indented deeper than key (the rest of
// a scalar that runs over several lines).
func endOf(lines []string, key, v *yaml.Node) int {
	end := lastLine(v)
	if key.Line > end {
		end = key.Line
	}
	for end < len(lines) {
		next := lines[end]
		if strings.TrimSpace(next) == "" || indentOf(next) <= key.Column-1 {
			break
		}
		end++
	}
	return end
}

// lastLine is the last line any node of n starts on.
func lastLine(n *yaml.Node) int {
	end := n.Line
	for _, c := range n.Content {
		if l := lastLine(c); l > end {
			end = l
		}
	}
	return end
}

func indentOf(line string) int { return len(line) - len(strings.TrimLeft(line, " ")) }

func pad(n int) string { return strings.Repeat(" ", n) }

// quote is s as a YAML double-quoted scalar: JSON's string, which YAML
// reads the same, without the HTML escapes.
func quote(s string) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return "", err
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}
