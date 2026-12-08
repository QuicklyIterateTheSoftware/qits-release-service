package release

import (
	"strings"
	"testing"
)

// A package.json two parsers could read differently is never stamped.
func TestBumpRefusesAnAmbiguousPackageJSON(t *testing.T) {
	for _, doc := range []string{`{"name":"a","version":"1","Version":"2"}`, `{"name":"a","version":"1","version":"2"}`} {
		_, err := Bump([]string{"package.json"}, func(string) ([]byte, error) { return []byte(doc), nil }, "2026.1.1")
		if err == nil || !strings.Contains(err.Error(), "twice, or two that differ only by case") {
			t.Errorf("%s: %v", doc, err)
		}
	}
}
