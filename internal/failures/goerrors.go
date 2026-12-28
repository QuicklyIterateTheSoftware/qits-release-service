package failures

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// GoErrorPrefix starts the lines of the archetypes' script print-go-errors.sh:
// the events of go test -json that are a failed assertion (qits-5594). A test's
// t.Log and t.Errorf lines look the same in gotestsum's text; go test itself
// marks the latter from Go 1.27 on. The lines are for this service alone: what
// is stored of a log leaves them out (DropGoErrors).
const GoErrorPrefix = "qits-release-go-error: "

// furtherIndent is the indent the package testing gives the second and each
// further line of a message, of t.Log and t.Errorf alike.
const furtherIndent = "        "

// callSite is in the first line of a message, behind an indent of 4 and any
// output that had no line end.
var callSite = regexp.MustCompile(`(^|[^ ]) {4,7}[^ :]+\.go:[0-9]+: `)

// goTestID is a Go test and its package.
type goTestID struct{ pkg, name string }

// GoErrors are the first error lines of each Go test that has a marked one, at
// most MaxLines of them, by the test with its whole package path.
type GoErrors map[goTestID][]string

// goErrorLine is the event of a marked line; a lease's own log leads the line
// with its time.
func goErrorLine(line string) (event string, ok bool) {
	i := strings.Index(line, GoErrorPrefix)
	if i < 0 || stamp.ReplaceAllString(line[:i], "") != "" {
		return "", false
	}
	return line[i+len(GoErrorPrefix):], true
}

// ReadGoErrors reads the marked lines of a log, nil without one. A line that is
// no event is left out: the log is whatever the repository's code printed.
//
// go test splits a long line into several events, and the script joins them
// again. Where it did not, the first piece stands for the line: the log is
// redacted by now, and the half of a token that a later piece may start with
// was not recognised as one.
//
// With parallel tests only the mark "error", the start of a message, is right:
// go test also puts "error-continue" on lines of other tests (qits-5630). The
// further lines of a message are told by their indent, and the test's next log
// line by its call site, as the script does. The lines are looked at here too, as
// a repository's own steps may print every marked event. The events without a
// mark, which tell the script where most messages end, are not in the log.
func ReadGoErrors(log string) GoErrors {
	if !strings.Contains(log, GoErrorPrefix) {
		return nil
	}
	g := GoErrors{}
	// The tests whose last event did not end its line.
	open := map[goTestID]bool{}
	// The tests inside a message.
	message := map[goTestID]bool{}
	for line := range strings.Lines(log) {
		raw, ok := goErrorLine(line)
		if !ok {
			continue
		}
		var e struct{ Package, Test, Output, OutputType string }
		if json.Unmarshal([]byte(raw), &e) != nil || e.Test == "" || !strings.HasPrefix(e.OutputType, "error") {
			continue
		}
		id := goTestID{e.Package, e.Test}
		text, ended := strings.CutSuffix(e.Output, "\n")
		rest := open[id] && e.OutputType != "error" // "error" starts a message
		open[id] = !ended
		if rest {
			continue
		}
		if e.OutputType == "error" {
			message[id] = true
		} else if !strings.HasPrefix(text, furtherIndent) {
			// A log line ends the message; stdout and stderr may stand inside it.
			if callSite.MatchString(text) {
				message[id] = false
			}
			continue
		} else if !message[id] {
			continue
		}
		text = ansi.ReplaceAllString(text, "")
		if !ended {
			text = tool.RedactCut(text)
		}
		if l := shownLine(text); strings.TrimSpace(l) != "" && len(g[id]) < MaxLines {
			g[id] = append(g[id], strings.Clone(l))
		}
	}
	return g
}

// DropGoErrors is log without the lines of print-go-errors.sh.
func DropGoErrors(log string) string {
	if !strings.Contains(log, GoErrorPrefix) {
		return log
	}
	var b strings.Builder
	for line := range strings.Lines(log) {
		if _, ok := goErrorLine(line); !ok {
			b.WriteString(line)
		}
	}
	return b.String()
}

// of finds the marked lines of each block of gotestsum's. gotestsum shows a
// package without its module's path, and the module's root as ".", so a block's
// package is the end of the whole path. Where a test's name is in several
// packages, the longest shown one takes its lines first, and "." what is left.
func (g GoErrors) of(blocks []goBlock) GoErrors {
	if len(g) == 0 {
		return nil
	}
	whole := map[string][]string{}
	for id := range g {
		whole[id.name] = append(whole[id.name], id.pkg)
	}
	for _, pkgs := range whole {
		slices.SortFunc(pkgs, func(a, b string) int { return cmp.Or(cmp.Compare(len(a), len(b)), cmp.Compare(a, b)) })
	}
	var shown []goTestID
	for _, b := range blocks {
		shown = append(shown, b.goTestID)
	}
	length := func(id goTestID) int { return len(strings.TrimPrefix(id.pkg, ".")) }
	slices.SortStableFunc(shown, func(a, b goTestID) int { return length(b) - length(a) })
	found := GoErrors{}
	for _, id := range shown {
		if _, ok := found[id]; ok {
			continue
		}
		pkgs := whole[id.name]
		i := slices.IndexFunc(pkgs, func(p string) bool { return id.pkg == "." || p == id.pkg || strings.HasSuffix(p, "/"+id.pkg) })
		if i >= 0 {
			found[id] = g[goTestID{pkgs[i], id.name}]
			whole[id.name] = slices.Delete(pkgs, i, i+1)
		}
	}
	return found
}
