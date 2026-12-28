package archetypes

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/failures"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// goArchetypes are the archetypes whose build and test runs gotestsum.
var goArchetypes = []string{"android-library", "daemon", "go-library", "go-service"}

// qits-5594: every Go archetype prints the failed assertions that go test
// marked, and ends as it did without them: red, green, with a build that failed
// before any event, with a Go that marks nothing, and where awk fails.
// The script without the call is the measure.
func TestEveryGoArchetypePrintsTheFailedAssertions(t *testing.T) {
	const call = "print_go_errors \"$reports/go-$tag.json\"\n"
	events, err := os.ReadFile("testdata/go-events-errors.json")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for line := range strings.Lines(string(events)) {
		if strings.Contains(line, `"OutputType":"error`) {
			want = append(want, failures.GoErrorPrefix+line)
		}
	}
	if len(want) != 12 {
		t.Fatalf("the events have %d marked lines", len(want))
	}
	var many strings.Builder
	for i := range 2000 {
		many.WriteString(strings.Replace(strings.TrimPrefix(want[0], failures.GoErrorPrefix), "TestRoot", "TestRoot"+strconv.Itoa(i), 1))
	}
	for _, name := range goArchetypes {
		t.Run(name, func(t *testing.T) {
			plan, err := Plan([]byte("archetype: "+name+"\n"), nil, false)
			if err != nil {
				t.Fatal(err)
			}
			step, _ := planStep(t, plan, dsl.Build, "build and test")
			if strings.Count(step.Script, call) != 1 || strings.Count(step.Script, "print_go_errors() {\n") != 1 || strings.Contains(step.Script, "@print") {
				t.Fatal("the script does not print the failed assertions once")
			}
			before := step
			before.Script = strings.Replace(step.Script, call, "", 1)
			for _, c := range []struct {
				name, events string
				exit         int
				awk          string
				want         string
			}{
				{"red", string(events), 1, "", strings.Join(want, "")},
				{"green", strings.ReplaceAll(string(events), `"OutputType":"error`, `"OutputType":"frame`), 0, "", ""},
				{"build error", "", 2, "", ""},
				{"an older Go", strings.NewReplacer(`,"OutputType":"error-continue"`, "", `,"OutputType":"error"`, "", `,"OutputType":"frame"`, "").Replace(string(events)), 1, "", ""},
				{"no awk", string(events), 1, "#!/bin/sh\necho broken >&2\nexit 2\n", ""},
				{"green, no awk", "", 0, "#!/bin/sh\nexit 2\n", ""},
				{"too many", many.String(), 1, "", "64 KiB"},
			} {
				run := func(step dsl.PlanStep) (string, int) {
					dir, bin := repoDir(t, "archetype: "+name+"\n", name == "daemon"), t.TempDir()
					write := func(path, text string) {
						t.Helper()
						if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
							t.Fatal(err)
						}
					}
					write(filepath.Join(dir, "go.mod"), "module example.com/team/x\n")
					write(filepath.Join(bin, "go"), "#!/bin/sh\nexit 0\n")
					write(filepath.Join(bin, "events"), c.events)
					// A build that fails before any event leaves no file.
					write(filepath.Join(bin, "gotestsum"), "#!/bin/sh\n[ ! -s '"+bin+"/events' ] || cp '"+bin+"/events' \"$4\"\nexit "+strconv.Itoa(c.exit)+"\n")
					if c.awk != "" {
						write(filepath.Join(bin, "awk"), c.awk)
					}
					out, _, err := tryStep(t, step, dir, bin, "QITS_CI_REPO_NAME=qits-x", "QITS_CI_SHA="+strings.Repeat("a", 40), dsl.RootEnv+"="+t.TempDir())
					var exit *exec.ExitError
					if err != nil && !errors.As(err, &exit) {
						t.Fatal(err)
					}
					if err != nil {
						return out, exit.ExitCode()
					}
					return out, 0
				}
				out, code := run(step)
				old, codeBefore := run(before)
				if code != codeBefore || (code == 0) != (c.exit == 0) {
					t.Errorf("%s: it ends with %d, before with %d:\n%s", c.name, code, codeBefore, out)
				}
				var got strings.Builder
				for line := range strings.Lines(out) {
					if strings.HasPrefix(line, failures.GoErrorPrefix) {
						got.WriteString(line)
					}
				}
				if c.want == "64 KiB" {
					if n := got.Len(); n > 64<<10 || n < 63<<10 || !strings.HasSuffix(got.String(), "}\n") {
						t.Errorf("%s: it printed %d bytes", c.name, n)
					}
				} else if got.String() != c.want {
					t.Errorf("%s: it printed\n%s\nwant\n%s", c.name, got.String(), c.want)
				}
				if rest := failures.DropGoErrors(out); rest != old {
					t.Errorf("%s: the rest of the log is\n%s\nbefore\n%s", c.name, rest, old)
				}
			}
		})
	}
}

// A long diff of one test leaves room for the others; sh runs it as bash does.
func TestOneTestsLongDiffLeavesRoomForTheOthers(t *testing.T) {
	event := func(test, kind string) string {
		indent := "    x_test.go:2: "
		if kind == "error-continue" {
			indent = "        "
		}
		return `{"Action":"output","Package":"p","Test":"` + test + `","Output":"` + indent + `an \"Output\": x\n","OutputType":"` + kind + `"}` + "\n"
	}
	file := filepath.Join(t.TempDir(), "events")
	if err := os.WriteFile(file, []byte(event("TestA", "error")+strings.Repeat(event("TestA", "error-continue"), 5000)+event("TestB", "error")), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, shell := range []string{"sh", "bash"} {
		out, err := exec.Command(shell, "-c", "set -eu\n"+printGoErrors+"print_go_errors '"+file+"'\nprint_go_errors '"+file+".none'\n").CombinedOutput()
		if err != nil || strings.Count(string(out), `"TestA"`) != 10 || strings.Count(string(out), "\n") != 11 || !strings.HasSuffix(string(out), event("TestB", "error")) {
			t.Errorf("%s: %v\n%s", shell, err, out)
		}
	}
}

// go test splits a long line into several events. The script prints it as one,
// so that whoever redacts the log, the running step's too, sees a token in it
// whole, wherever it was split and whatever stands between the pieces; a line
// it cuts ends before a token, not in one.
func TestALineInPiecesIsPrintedAsOne(t *testing.T) {
	event := func(pkg, test, kind, output string) string {
		b, err := json.Marshal(struct{ Action, Package, Test, Output, OutputType string }{"output", pkg, test, output, kind})
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	run := func(shell, events string) string {
		file := filepath.Join(t.TempDir(), "events")
		if err := os.WriteFile(file, []byte(events), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(shell, "-c", "set -eu\n"+printGoErrors+"print_go_errors '"+file+"'\n").CombinedOutput()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	printed := func(events ...string) string {
		return failures.GoErrorPrefix + strings.Join(events, failures.GoErrorPrefix)
	}
	const secret = "Secret7Secret7Secret7"
	for name, token := range map[string]string{"commissioned": "qits_tok_" + secret, "jwt": "eyJhbGciOmade.up" + secret + "." + secret} {
		line := "    x_test.go:2: \"got\" " + token + ` C:\n end` + "\n"
		first := strings.Index(line, token)
		for from := first; from <= first+len(token); from += 10 {
			// Ten places in one run, each in packages of its own.
			var events, want strings.Builder
			for at := from; at < min(from+10, first+len(token)+1); at++ {
				p, q := "p"+strconv.Itoa(at), "q"+strconv.Itoa(at)
				events.WriteString(event(p, "TestA", "error", line[:at]) +
					event(p, "TestB", "error", "    b\n") +
					event(q, "TestA", "error", line[:at]) +
					event(p, "TestA", "error-continue", line[at:at+1]) +
					event(p, "TestA", "error-continue", line[at+1:]) +
					event(p, "TestA", "error-continue", "        want\n") +
					event(q, "TestA", "error-continue", line[at:]))
				want.WriteString(printed(event(p, "TestB", "error", "    b\n"), event(p, "TestA", "error", line),
					event(p, "TestA", "error-continue", "        want\n"), event(q, "TestA", "error", line)))
			}
			for _, shell := range []string{"sh", "bash"} {
				if got := run(shell, events.String()); got != want.String() {
					t.Fatalf("%s, %s split from %d on:\n%s\nwant\n%s", shell, name, from, got, want.String())
				}
			}
		}
		// The 4 KiB end at every place in the token and beside it.
		for from := 4096 - len(token) - 30; from <= 4096; from += 10 {
			var events strings.Builder
			for before := from; before < from+10; before++ {
				p := "p" + strconv.Itoa(before)
				long := "    x_test.go:2: " + strings.Repeat("x ", before/2-9) + strings.Repeat(" ", before%2) + token + strings.Repeat(" y", 2000) + "\n"
				events.WriteString(event(p, "TestA", "error", long[:1024]) + event(p, "TestA", "error-continue", long[1024:5000]) +
					event(p, "TestA", "error-continue", long[5000:]))
			}
			got := run("sh", events.String())
			if strings.Contains(tool.Redact(got), "Secret7") || strings.Contains(tool.Redact(got), "eyJ") || strings.Count(got, "\n") != 10 {
				t.Fatalf("%s behind %d bytes and more:\n%s", name, from, got)
			}
			for line := range strings.Lines(got) {
				var e struct{ Output string }
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, failures.GoErrorPrefix)), &e); err != nil || !strings.HasSuffix(e.Output, "…\n") || len(e.Output) < 3900 {
					t.Fatalf("%s behind %d bytes and more: %v\n%s", name, from, err, line)
				}
			}
		}
	}
	// The line end alone may come without a mark: the next message starts a line
	// of its own, and what is open at the end is printed.
	if got, want := run("sh", event("p", "TestA", "error", "one")+event("p", "TestA", "error", "two")), printed(event("p", "TestA", "error", "one"), event("p", "TestA", "error", "two")); got != want {
		t.Errorf("without a line end:\n%s\nwant\n%s", got, want)
	}
	// The pieces of a line past the tenth are left out with it.
	many := strings.Repeat(event("p", "TestA", "error", "a\n"), 10) + event("p", "TestA", "error", "qits_") + event("p", "TestA", "error-continue", "tok_"+secret+"\n")
	if got := run("sh", many); strings.Count(got, "\n") != 10 || strings.Contains(got, "tok_") {
		t.Errorf("past ten lines:\n%s", got)
	}
	// Nor does the 64 KiB limit cut inside a line.
	wide := ""
	for i := range 40 {
		wide += event("p", "Test"+strconv.Itoa(i), "error", strings.Repeat("w ", 1500)+"qits_") + event("p", "Test"+strconv.Itoa(i), "error-continue", "tok_"+secret+"\n")
	}
	if got := run("sh", wide); len(got) > 64<<10 || len(got) < 60<<10 || strings.Contains(tool.Redact(got), "Secret7") || !strings.HasSuffix(got, "}\n") {
		t.Errorf("the 64 KiB: %d bytes", len(got))
	}
}

// qits-5630: go test marks lines of parallel tests wrongly, or not at all. The
// script prints each test's own error lines, and ReadGoErrors has them from the
// script and from the marked events as they are. The file is recorded by
// testdata/go-events-parallel/x_test.go; its lines say what they are.
func TestParallelTestsHaveTheirOwnErrorLines(t *testing.T) {
	const file = "testdata/go-events-parallel.json"
	events, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	type event struct{ Action, Package, Test, Output, OutputType string }
	// parse has the test with its package.
	parse := func(line string) event {
		t.Helper()
		var e event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("%v: %s", err, line)
		}
		if e.Test != "" {
			e.Test = e.Package + " " + e.Test
		}
		return e
	}

	var asIs strings.Builder
	var tests []string
	want, output, seen := map[string][]string{}, map[string]string{}, map[string]bool{}
	for line := range strings.Lines(string(events)) {
		e := parse(line)
		if strings.HasPrefix(e.OutputType, "error") {
			asIs.WriteString(failures.GoErrorPrefix + line)
		}
		if e.Action == "run" && !strings.HasSuffix(e.Test, " TestP") {
			tests = append(tests, e.Test)
		}
		if e.Action != "output" || e.Test == "" || e.OutputType == "frame" {
			continue
		}
		output[e.Test] += e.Output
		own := strings.Join(want[e.Test], "")
		if strings.Contains(e.Output, "ERR") {
			want[e.Test] = append(want[e.Test], e.Output)
			if e.OutputType == "" {
				seen["a line of the assertion without a mark"] = true
			}
		} else if e.OutputType != "" {
			place := "inside a message"
			switch {
			case strings.HasSuffix(e.Test, " TestPanics"), strings.HasSuffix(e.Test, " TestFails"):
				place = "in" + e.Test[strings.Index(e.Test, " "):]
			case own == "":
				place = "before the first"
			case strings.HasSuffix(own, "ERR2.1 got 1\n"):
				place = "after the last"
			case strings.HasSuffix(own, "ERR0.2 want 2\n"), strings.HasSuffix(own, "ERR1.0 one line\n"):
				place = "between two"
			}
			if strings.HasSuffix(e.Test, " TestOutputInside") && strings.HasPrefix(e.Output, "    ") && !strings.HasSuffix(own, "ERR0.2 want 2\n") {
				place += ", like a new one"
			}
			kind := "log"
			if strings.Contains(e.Output, "OUT") {
				kind = "stdout or stderr"
			}
			seen[kind+" marked "+place] = true
		}
	}
	for _, shape := range []string{
		"a line of the assertion without a mark", "log marked before the first", "log marked between two", "log marked after the last",
		"stdout or stderr marked inside a message", "stdout or stderr marked inside a message, like a new one", "log marked in TestFails", "log marked in TestPanics",
	} {
		if !seen[shape] {
			t.Errorf("the recorded events have no %s", shape)
		}
	}
	out, err := exec.Command("sh", "-c", "set -eu\n"+printGoErrors+"print_go_errors '"+file+"'\n").CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	printed := map[string][]string{}
	for line := range strings.Lines(string(out)) {
		e := parse(strings.TrimPrefix(line, failures.GoErrorPrefix))
		if !strings.HasPrefix(e.OutputType, "error") {
			t.Errorf("printed without a mark: %s", line)
		}
		printed[e.Test] = append(printed[e.Test], e.Output)
	}
	if !reflect.DeepEqual(printed, want) {
		t.Errorf("the script printed\n%q\nwant\n%q", printed, want)
	}

	for name, log := range map[string]string{"the script's lines": string(out), "the marked events": asIs.String()} {
		marked := failures.ReadGoErrors(log)
		for _, id := range tests {
			got := failures.SummarizeWith("=== Failed\n=== FAIL: "+id+" (0.00s)\n"+output[id]+"\nDONE 1 tests, 1 failure in 0.01s\n", marked)
			if len(got.Failures) != 1 || got.Failures[0].Name != id {
				t.Fatalf("%s: the failures of %s are %+v", name, id, got.Failures)
			}
			lines := strings.Join(got.Failures[0].Lines, "\n")
			var ok bool
			switch {
			case strings.HasSuffix(id, " TestPanics"):
				ok = strings.HasPrefix(lines, "panic: boom")
			case strings.HasSuffix(id, " TestFails"): // It has no error line, so its first log lines are shown.
				ok = strings.Count(lines, ": LOG two lines") == failures.MaxLines
			case strings.HasSuffix(id, " TestLogBehindOutput"), strings.HasSuffix(id, " TestIndentedOutput"):
				ok = strings.HasSuffix(lines, ": ERR1.0 wrong body") && strings.Count(lines, "\n") == 1 && strings.Contains(lines, ": ERR0.0 wrong status\n")
			case name == "the script's lines", strings.HasSuffix(id, " TestOutputInside"):
				ok = strings.HasSuffix(lines, ": ERR0.0 values differ:\nERR0.1 got 1\nERR0.2 want 2")
			default: // What had no mark is lost here.
				ok = strings.Contains(lines, ": ERR0.0 values differ:") && !strings.Contains(lines, "LOG") && !strings.Contains(lines, "OUT")
			}
			if !ok {
				t.Errorf("%s: %s shows\n%s", name, id, lines)
			}
		}
	}
}

// A long line of stdout comes in pieces. What a later one starts with neither
// belongs to the message around it nor ends it.
func TestALongLineOfStdoutInsideAMessage(t *testing.T) {
	event := func(output, kind string) string {
		if kind != "" {
			kind = `,"OutputType":"` + kind + `"`
		}
		return `{"Action":"output","Package":"p","Test":"TestA","Output":"` + output + `"` + kind + "}\n"
	}
	// Another test's assertion takes the marks away, not the end of this one.
	other := strings.Replace(event(`    x_test.go:3: other\n`, "error"), "TestA", "TestB", 1)
	first, second, third := event(`    x_test.go:2: wrong:\n`, "error"), event(`        got 1\n`, "error-continue"), `        want 2\n`
	fail := `{"Action":"fail","Package":"p","Test":"TestA","Elapsed":0}` + "\n"
	file := filepath.Join(t.TempDir(), "events")
	events := first + event("OUT start", "error-continue") + event("        OUT middle", "error-continue") + event(`    OUT end\n`, "error-continue") +
		second + other + event("OUT start", "") + event(`        OUT end\n`, "") + event(third, "") + fail + event(`        OUT after the test\n`, "")
	if err := os.WriteFile(file, []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("sh", "-c", "set -eu\n"+printGoErrors+"print_go_errors '"+file+"'\n").CombinedOutput()
	want := failures.GoErrorPrefix + first + failures.GoErrorPrefix + second + failures.GoErrorPrefix + other + failures.GoErrorPrefix + event(third, "error-continue")
	if err != nil || string(out) != want {
		t.Errorf("%v\n%s\nwant\n%s", err, out, want)
	}
}

// A message ends in the last marked event before one without a mark. Where the
// message of another test hides that, the test's next log line ends it, also
// behind output without a line end; output that only has its indent does not.
func TestWhereAMessageEnds(t *testing.T) {
	event := func(test, output, kind string) string {
		if kind != "" {
			kind = `,"OutputType":"` + kind + `"`
		}
		return `{"Action":"output","Package":"p","Test":"` + test + `","Output":"` + output + `"` + kind + "}\n"
	}
	first, other := event("TestA", `    x_test.go:2: wrong:\n`, "error"), event("TestB", `    x_test.go:3: other\n`, "error")
	further := func(kind string) string { return event("TestA", `        got 1\n`, kind) }
	log := event("TestA", `        LOG second\n`, "")
	for _, c := range []struct {
		name, events string
		want         []string
	}{
		{"seen", first + further("error-continue") + event("TestA", `{\n`, "") + log, []string{first, further("error-continue")}},
		{"seen in another test's event", first + event("TestB", `OUT\n`, "") + log, []string{first}},
		{"seen in the package's event", first + `{"Action":"output","Package":"p","Output":"OUT\n"}` + "\n" + log, []string{first}},
		{"another package's event says nothing", first + strings.Replace(event("TestA", `OUT\n`, ""), `"p"`, `"q"`, 1) + further("error-continue"), []string{first, further("error-continue")}},
		{"the line end comes without a mark", event("TestA", "    x_test.go:2: wrong", "error") + event("TestB", `OUT\n`, "") + event("TestA", `\n`, "") + log,
			[]string{strings.Replace(first, "wrong:", "wrong", 1)}},
		{"hidden, a log line", first + other + event("TestA", `    x_test.go:4: LOG first\n`, "") + log, []string{first, other}},
		{"hidden, a log line behind output", first + other + event("TestA", `OUT progress... x    x_test.go:4: LOG first\n`, "") + log, []string{first, other}},
		{"hidden, output of 4 spaces", first + other + event("TestA", `    \"OUT\": 1\n`, "") + further(""), []string{first, other, further("error-continue")}},
	} {
		file := filepath.Join(t.TempDir(), "events")
		if err := os.WriteFile(file, []byte(c.events), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("sh", "-c", "set -eu\n"+printGoErrors+"print_go_errors '"+file+"'\n").CombinedOutput()
		if want := failures.GoErrorPrefix + strings.Join(c.want, failures.GoErrorPrefix); err != nil || string(out) != want {
			t.Errorf("%s: %v\n%s\nwant\n%s", c.name, err, out, want)
		}
	}
}
