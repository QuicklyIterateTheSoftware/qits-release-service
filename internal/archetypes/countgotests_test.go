package archetypes

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/testcount"
)

// goModule is a repository of two Go modules with a go and a gotestsum of its
// own: gotestsum writes the events of testdata in two parts and ends as told.
// beat is the counter's pause in place of its ten seconds.
func goModule(t *testing.T, gotestsum string) (script, dir string, env []string) {
	t.Helper()
	plan, err := Plan([]byte("archetype: go-library\n"), nil, false)
	if err != nil {
		t.Fatal(err)
	}
	step, _ := planStep(t, plan, dsl.Build, "build and test")
	script = "set -eu\n" + step.Script
	for _, once := range []string{"sleep 10 &", "count_go_tests() {"} {
		if strings.Count(script, once) != 1 {
			t.Fatalf("the script has not one %q", once)
		}
	}
	dir = t.TempDir()
	bin := t.TempDir()
	// Every sleep says who it is, so the test can wait until all ended.
	script = strings.Replace(script, "sleep 10 &", "beat &", 1)
	for name, text := range map[string]string{
		"go":        "#!/bin/sh\nexit 0\n",
		"beat":      "#!/bin/sh\necho $$ >> \"$PIDS\"\nexec sleep ${BEAT:-0.05}\n",
		"gotestsum": "#!/bin/sh\necho $$ >> \"$PIDS\"\nwhile [ \"$1\" != --jsonfile ]; do shift; done\nevents=$2\n" + gotestsum,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range []string{"go.mod", "tool/go.mod"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, m)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, m), []byte("module x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	return script, dir, append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "DATA="+data, "PIDS="+filepath.Join(bin, "pids"))
}

// ended fails unless every process the script told its number is gone.
func ended(t *testing.T, env []string) {
	t.Helper()
	file := strings.TrimPrefix(env[len(env)-1], "PIDS=")
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			t.Fatal(err)
		}
		for start := time.Now(); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
			if state, err := os.ReadFile("/proc/" + f + "/stat"); err != nil || strings.Contains(string(state), ") Z ") {
				break // Ended; whoever took it over has not read that yet.
			}
			if time.Since(start) > 20*time.Second {
				t.Fatalf("process %d is left", pid)
			}
		}
	}
}

// twoParts writes the events in two parts and waits after each until the
// counter told it. Those of the second module end at once: the counter may not
// even have started when it is told to end.
const twoParts = `tell() { n=0; until grep -q "$1" "$OUT" || [ $n = 400 ]; do sleep 0.05; n=$((n + 1)); done; }
case "$events" in *go-tool.json) cp "$DATA/go-events-2.json" "$events"; exit 0 ;; esac
cat "$DATA/go-events-1.json" > "$events"
tell 'root 3 run'
cat "$DATA/go-events-2.json" >> "$events"
`

func TestGoTestsAreCountedWhileTheyRun(t *testing.T) {
	for _, shell := range []string{"bash", "sh"} {
		for _, exit := range []string{"0", "3"} {
			t.Run(shell+" "+exit, func(t *testing.T) {
				script, dir, env := goModule(t, twoParts+"exit "+exit+"\n")
				// An earlier attempt's events do not count.
				if err := os.MkdirAll(filepath.Join(dir, ".qits-reports"), 0o755); err != nil {
					t.Fatal(err)
				}
				old, err := os.ReadFile("testdata/go-events-1.json")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, ".qits-reports", "go-root.json"), old, 0o644); err != nil {
					t.Fatal(err)
				}
				out := filepath.Join(t.TempDir(), "log")
				log, err := os.Create(out)
				if err != nil {
					t.Fatal(err)
				}
				defer log.Close()
				cmd := exec.Command(shell, "-c", script)
				cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, append([]string{"OUT=" + out}, env...), log, log
				err = cmd.Run()
				if got := cmd.ProcessState.ExitCode(); (got == 0) != (exit == "0") {
					t.Fatalf("the script ended with %d (%v)", got, err)
				}
				ended(t, env)
				b, err := os.ReadFile(out)
				if err != nil {
					t.Fatal(err)
				}
				want := []string{
					`root failed example.com/x/a TestA/a \"b\" <1>`,
					"root failed example.com/x/a TestA",
					"root 3 run, 2 failed, 0 skipped",
					"root failed example.com/x/b TestMain",
					"root 6 run, 3 failed, 1 skipped",
					// The second module's log has the package of the first's failed
					// tests end, which says it failed.
					"tool failed example.com/x/a TestMain",
					"tool failed example.com/x/b TestMain",
					"tool 4 run, 2 failed, 1 skipped",
				}
				var got []string
				for line := range strings.Lines(string(b)) {
					if own, ok := strings.CutPrefix(line, testcount.Prefix); ok {
						got = append(got, strings.TrimSpace(own))
					}
				}
				if !slices.Equal(got, want) {
					t.Errorf("it told\n%s\nwant\n%s\nin\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"), b)
				}
				c, _ := testcount.Of(string(b)).Count(1, nil, strings.TrimSpace)
				if c.Run != 10 || c.Failed != 5 || c.Skipped != 2 || len(c.FailedTests) != 5 || c.FailedTests[0] != `example.com/x/a TestA/a "b" <1>` {
					t.Errorf("counted %+v", c)
				}
			})
		}
	}
}

// The tests may end while the counter is counting: what they wrote after it had
// read is counted still.
func TestTestsThatEndDuringACountAreCounted(t *testing.T) {
	awk, err := exec.LookPath("awk")
	if err != nil {
		t.Fatal(err)
	}
	for _, shell := range []string{"bash", "sh"} {
		t.Run(shell, func(t *testing.T) {
			script, dir, env := goModule(t, `case "$events" in *go-tool.json) exit 0 ;; esac
cat "$DATA/go-events-1.json" > "$events"
until [ -e "$READ" ]; do sleep 0.01; done
cat "$DATA/go-events-2.json" >> "$events"
`)
			// The first count lasts on after its read, until the tests have ended.
			bin := strings.TrimSuffix(strings.TrimPrefix(env[len(env)-1], "PIDS="), "pids")
			slow := "#!/bin/sh\n\"$AWK\" \"$@\" || exit\n[ -e \"$READ\" ] || { : > \"$READ\"; sleep 0.3; }\n"
			if err := os.WriteFile(filepath.Join(bin, "awk"), []byte(slow), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(shell, "-c", script)
			cmd.Dir, cmd.Env = dir, append([]string{"AWK=" + awk, "READ=" + filepath.Join(t.TempDir(), "read")}, env...)
			out, err := cmd.CombinedOutput()
			if err != nil || !strings.Contains(string(out), testcount.Prefix+"root 6 run, 3 failed, 1 skipped\n") {
				t.Errorf("%v: %s", err, out)
			}
			ended(t, env)
		})
	}
}

// A step that is cancelled leaves none of the counter's processes: the runner
// tells its whole group to end, or the script alone.
func TestTheGoTestCounterEndsWithItsStep(t *testing.T) {
	for _, shell := range []string{"bash", "sh"} {
		for _, group := range []bool{true, false} {
			t.Run(shell+" group "+strconv.FormatBool(group), func(t *testing.T) {
				script, dir, env := goModule(t, "cat \"$DATA/go-events-1.json\" > \"$events\"\necho ready\nexec sleep 1\n")
				cmd := exec.Command(shell, "-c", script)
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
				var log bytes.Buffer
				read, write, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer read.Close()
				cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, env, write, write
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				write.Close()
				b := make([]byte, 4096)
				for !strings.Contains(log.String(), "root 3 run") {
					n, err := read.Read(b)
					if err != nil {
						t.Fatalf("%v: %s", err, log.String())
					}
					log.Write(b[:n])
				}
				pid := cmd.Process.Pid
				if group {
					pid = -pid
				}
				if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				var exit *exec.ExitError
				if err := cmd.Wait(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
					t.Errorf("the script ended with %v, not by the signal", err)
				}
				ended(t, env)
			})
		}
	}
}

// Whatever keeps the counter from counting, the step goes on as without it.
func TestAStepWithoutItsTestCounterGoesOn(t *testing.T) {
	script, dir, env := goModule(t, "cat \"$DATA/go-events-1.json\" > \"$events\"\nsleep 0.3\nexit 0\n")
	bin := strings.TrimSuffix(strings.TrimPrefix(env[len(env)-1], "PIDS="), "pids")
	if err := os.WriteFile(filepath.Join(bin, "awk"), []byte("#!/bin/sh\necho no >&2\nexit 2\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), testcount.Prefix) || strings.Contains(string(out), "no\n") {
		t.Fatalf("%v: %s", err, out)
	}
	ended(t, env)
}

// Every script that runs gotestsum counts its tests.
func TestEveryGoArchetypeCountsItsTests(t *testing.T) {
	for _, name := range Names() {
		a, err := Load(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range a.Steps[dsl.Build] {
			runs := strings.Count(s.Script, "&& gotestsum ")
			if got := strings.Count(s.Script, "\"$tag\" 2>/dev/null &\n"); got != runs || strings.Contains(s.Script, "@count") ||
				runs > 0 && !strings.Contains(s.Script, "\ncount_go_tests() {\n") {
				t.Errorf("%s/%s runs gotestsum %d times and counts %d", name, s.Name, runs, got)
			}
		}
	}
}
