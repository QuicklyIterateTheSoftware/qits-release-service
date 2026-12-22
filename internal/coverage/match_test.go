package coverage

import (
	"strings"
	"testing"
)

// The cases of the CLI's GoldenMasterMatchTest: when a recorded call covers
// an operation.
func TestACallCoversAnOperation(t *testing.T) {
	bare := []string{""}
	for _, c := range []struct {
		name    string
		servers []string
		op      operation
		call    call
		want    bool
	}{
		{"the same operationId, whatever the path", bare, operation{"getWork", "GET", "/work/{id}"}, call{"getWork", "POST", "/elsewhere"}, true},
		{"another operationId", bare, operation{"getWork", "GET", "/work/{id}"}, call{"listWork", "POST", "/elsewhere"}, false},
		{"no operationId is not the same as none", bare, operation{"", "GET", "/a"}, call{"", "GET", "/b"}, false},

		{"a variable is a segment", bare, operation{"", "GET", "/work/{id}/comments"}, call{"", "GET", "/work/qits-9/comments"}, true},
		{"a recorded template", bare, operation{"", "GET", "/work/{id}/comments"}, call{"", "GET", "/work/{qualifiedId}/comments"}, true},
		{"an empty segment", bare, operation{"", "GET", "/work/{id}/comments"}, call{"", "GET", "/work//comments"}, false},
		{"two segments", bare, operation{"", "GET", "/work/{id}/comments"}, call{"", "GET", "/work/a/b/comments"}, false},
		{"a shorter path", bare, operation{"", "GET", "/work/{id}/comments"}, call{"", "GET", "/work/qits-9"}, false},

		{"a literal", bare, operation{"", "GET", "/work/mine"}, call{"", "GET", "/work/mine"}, true},
		{"another literal", bare, operation{"", "GET", "/work/mine"}, call{"", "GET", "/work/qits-9"}, false},
		{"a recorded template is literal", bare, operation{"", "GET", "/work/mine"}, call{"", "GET", "/work/{id}"}, false},
		{"another case", bare, operation{"", "GET", "/work/mine"}, call{"", "GET", "/Work/mine"}, false},
		{"a dot", bare, operation{"", "GET", "/work.{id}"}, call{"", "GET", "/work.mine"}, true},
		{"a dot is no wildcard", bare, operation{"", "GET", "/work.{id}"}, call{"", "GET", "/workXmine"}, false},

		{"part of a segment", bare, operation{"", "GET", "/files/{name}.json"}, call{"", "GET", "/files/report.json"}, true},
		{"another part", bare, operation{"", "GET", "/files/{name}.json"}, call{"", "GET", "/files/report.xml"}, false},

		{"the method in any case", bare, operation{"", "POST", "/work"}, call{"", "post", "/work"}, true},
		{"another method", bare, operation{"", "POST", "/work"}, call{"", "GET", "/work"}, false},
		{"no method", bare, operation{"", "POST", "/work"}, call{"", "", "/work"}, false},

		{"a query", bare, operation{"", "GET", "/work"}, call{"", "GET", "/work?project=qits&state=all"}, true},
		{"a query after a slash", bare, operation{"", "GET", "/work"}, call{"", "GET", "/work/?project=qits"}, true},
		{"a fragment", bare, operation{"", "GET", "/work"}, call{"", "GET", "/work#a?b"}, true},

		{"a recorded trailing slash", bare, operation{"", "GET", "/work"}, call{"", "GET", "/work/"}, true},
		{"a trailing slash of the document", bare, operation{"", "GET", "/work/"}, call{"", "GET", "/work"}, true},
		{"the root", bare, operation{"", "GET", "/"}, call{"", "GET", "/"}, true},
		{"the root is not every path", bare, operation{"", "GET", "/"}, call{"", "GET", "/work"}, false},

		{"a server's prefix", []string{"", "/c/{id}"}, operation{"", "GET", "/commands/{commandId}"}, call{"", "GET", "/c/abc/commands/xyz"}, true},
		{"the server at /", []string{"", "/c/{id}"}, operation{"", "GET", "/commands/{commandId}"}, call{"", "GET", "/commands/xyz"}, true},
		{"a longer prefix", []string{"", "/c/{id}"}, operation{"", "GET", "/commands/{commandId}"}, call{"", "GET", "/c/abc/def/commands/xyz"}, false},
		{"without the server's prefix", []string{"/api"}, operation{"", "GET", "/work"}, call{"", "GET", "/work"}, false},
		{"with it", []string{"/api"}, operation{"", "GET", "/work"}, call{"", "GET", "/api/work"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := document{servers: c.servers, operations: []operation{c.op}}
			if got := len(d.uncovered([]call{c.call})) == 0; got != c.want {
				t.Fatalf("covered %v, want %v", got, c.want)
			}
		})
	}
}

func TestTheUncoveredKeepTheirOrder(t *testing.T) {
	d := document{servers: []string{""}, operations: []operation{
		{"listWork", "GET", "/work"}, {"", "DELETE", "/work/{id}"}, {"getWork", "GET", "/work/{id}"}, {"", "PUT", "/work/{id}"}}}
	var names []string
	for _, o := range d.uncovered([]call{{"getWork", "GET", "/work/qits-9"}, {"", "PUT", "/work/qits-9"}}) {
		names = append(names, o.name())
	}
	if got := strings.Join(names, ","); got != "listWork,DELETE /work/{id}" {
		t.Fatal(got)
	}
}
