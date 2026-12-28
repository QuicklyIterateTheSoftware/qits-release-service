package archetypes

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/failures"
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
		return `{"Action":"output","Package":"p","Test":"` + test + `","Output":"an \"Output\": x\n","OutputType":"` + kind + `"}` + "\n"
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
