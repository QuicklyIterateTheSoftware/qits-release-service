// Package steptmp moves a step's /tmp files into a directory of the test.
package steptmp

import (
	"os"
	"strings"
)

// Replace replaces from, a path below /tmp such as /tmp/qits-, by to in text.
// A path below this process's own temporary directory stays as it is: in a
// release step that directory is itself /tmp/qits-step-<tag> (qits-5884), so
// the paths the test put into text begin with /tmp/qits- too.
func Replace(text, from, to string) string {
	return replace(text, from, to, os.TempDir())
}

func replace(text, from, to, own string) string {
	own = strings.TrimSuffix(own, "/") + "/"
	if !strings.HasPrefix(own, from) {
		return strings.ReplaceAll(text, from, to)
	}
	return strings.NewReplacer(own, own, from, to).Replace(text)
}
