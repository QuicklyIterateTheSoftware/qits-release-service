package coverage

import (
	"regexp"
	"strings"
)

// call is one call the golden-master index records; "" is a member it has
// not.
type call struct{ id, method, path string }

// variable is a {name} of a path template.
var variable = regexp.MustCompile(`\{[^/{}]*\}`)

// uncovered are the operations no call covers, in document order. A call
// covers an operation when it has its operationId, or its method and a path
// that is a server's prefix followed by the operation's path. There a
// {name} stands for one or more characters of one segment, and all else is
// literal. The call's query and one trailing "/" are ignored.
func (d document) uncovered(calls []call) []operation {
	ids := map[string]bool{}
	// The paths called, once each, by method.
	paths := map[string]map[string]bool{}
	for _, c := range calls {
		if c.id != "" {
			ids[c.id] = true
		}
		if c.method == "" || c.path == "" {
			continue
		}
		method := strings.ToUpper(c.method)
		if paths[method] == nil {
			paths[method] = map[string]bool{}
		}
		p, _, _ := strings.Cut(c.path, "?")
		p, _, _ = strings.Cut(p, "#")
		paths[method][trimmed(p)] = true
	}
	var out []operation
	for _, o := range d.operations {
		if !ids[o.id] && !d.called(o, paths[o.method]) {
			out = append(out, o)
		}
	}
	return out
}

func (d document) called(o operation, paths map[string]bool) bool {
	for _, server := range d.servers {
		template := trimmed(server + o.path)
		if !variable.MatchString(template) {
			if paths[template] {
				return true
			}
			continue
		}
		rule := pattern(template)
		for p := range paths {
			if rule.MatchString(p) {
				return true
			}
		}
	}
	return false
}

// pattern is a template as an expression of the whole path.
func pattern(template string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString(`\A`)
	literal := 0
	for _, v := range variable.FindAllStringIndex(template, -1) {
		b.WriteString(regexp.QuoteMeta(template[literal:v[0]]) + `[^/]+`)
		literal = v[1]
	}
	return regexp.MustCompile(b.String() + regexp.QuoteMeta(template[literal:]) + `\z`)
}

// trimmed is a path without one trailing "/", but for "/" itself.
func trimmed(p string) string {
	if len(p) > 1 {
		return strings.TrimSuffix(p, "/")
	}
	return p
}
