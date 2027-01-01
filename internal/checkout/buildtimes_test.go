package checkout

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/failures"
)

// The tests of the times in an image build's log (qits-5234) run the text of
// OwnBuildScript in bash with a buildctl of their own.

const timesDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// ownBuildRun is one run of OwnBuildScript, whose buildctl is the bash text
// buildctl. It writes the metadata file itself.
type ownBuildRun struct {
	cmd    *exec.Cmd
	log    string // the file the output goes to, as on a target
	layout string
}

func newOwnBuildRun(t *testing.T, script, buildctl string, env ...string) *ownBuildRun {
	t.Helper()
	bin, root := t.TempDir(), t.TempDir()
	for name, body := range map[string]string{
		"rootlesskit": `while [ "${1#--}" != "$1" ]; do shift; done; exec "$@"`,
		"buildkitd":   `touch "$XDG_RUNTIME_DIR/buildkitd.sock"; exec sleep 300`,
		"newuidmap":   `exit 0`,
		"newgidmap":   `exit 0`,
		"buildctl": `if [ "$3" = debug ]; then
  if [ "$2" = "unix://$XDG_RUNTIME_DIR/buildkitd.sock" ]; then [ -e "$XDG_RUNTIME_DIR/buildkitd.sock" ]; exit; fi
  exit 0
fi
while [ "$1" != --metadata-file ]; do shift; done
printf '{"containerimage.digest": "` + timesDigest + `"}' > "$2"
` + buildctl,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const layout = ".qits-images/img-0123456789abcdef"
	r := &ownBuildRun{log: filepath.Join(t.TempDir(), "log"), layout: filepath.Join(root, layout)}
	if err := os.MkdirAll(filepath.Join(root, "fold"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "step")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := os.OpenFile(r.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = out.Close() })
	r.cmd = exec.Command("bash", file)
	r.cmd.Stdout, r.cmd.Stderr = out, out
	r.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	r.cmd.Env = append([]string{"PATH=" + bin + ":" + os.Getenv("PATH"), "HOME=" + root, "LANG=C.UTF-8", "LAYOUT=" + r.layout,
		"QITS_RELEASE_IMAGE_BUILDER=rootless-buildkit", "QITS_RELEASE_ROOT=" + root,
		ownWorktree + "=fold", ownDockerfile + "=Dockerfile", ownLayout + "=" + layout}, env...)
	return r
}

// end waits for the run and answers its exit code and its log.
func (r *ownBuildRun) end(t *testing.T) (int, string) {
	t.Helper()
	err := r.cmd.Wait()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	b, err := os.ReadFile(r.log)
	if err != nil {
		t.Fatal(err)
	}
	return r.cmd.ProcessState.ExitCode(), string(b)
}

func runOwnBuild(t *testing.T, buildctl string, env ...string) (int, string) {
	t.Helper()
	r := newOwnBuildRun(t, OwnBuildScript, buildctl, env...)
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return r.end(t)
}

const (
	builtFirst = "qits-release: building in this request's own BuildKit\n"
	builtLast  = "QITS_IMAGE_DIGEST=" + timesDigest + "\nQITS_IMAGE_LAYOUT=.qits-images/img-0123456789abcdef\n"
)

var timeInBrackets = regexp.MustCompile(`(?m)^\[\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ\] `)

// timed is what the build printed, each line with T for its time: the log
// without the script's own first and last lines, which have none.
func timed(t *testing.T, log, last string) string {
	t.Helper()
	body, first := strings.CutPrefix(log, builtFirst)
	body, end := strings.CutSuffix(body, last)
	if !first || !end {
		t.Fatalf("the log does not start with the script's first line and end with %q:\n%.2000s", last, log)
	}
	return timeInBrackets.ReplaceAllString(body, "T ")
}

// Every kind of line comes out whole, once, in order and with its time, and
// the lines read from their start stay as they are.
func TestABuildsLinesGetTheirTimes(t *testing.T) {
	for name, c := range map[string]struct{ buildctl, want string }{
		"lines, stderr too":   {`echo '#1 one'; echo '#2 two' >&2; echo '#3 three'`, "T #1 one\nT #2 two\nT #3 three\n"},
		"no output":           {`exit 0`, ""},
		"no line end":         {`printf '#1 one\n#2 par'`, "T #1 one\nT #2 par\n"},
		"empty lines":         {`printf '\n\n#1 one\n\n'`, "T \nT \nT #1 one\nT \n"},
		"spaces":              {`printf '  a  b\t\n'`, "T   a  b\t\n"},
		"percent, backslash":  {`printf '%s\n' '100%s %d %(%Y)T \n \\ \' '$(exit 9) "` + "`" + `'`, "T 100%s %d %(%Y)T \\n \\\\ \\\nT $(exit 9) \"`\n"},
		"carriage returns":    {`printf '10%%\r20%%\r\n30%%\r'`, "T 10%\r20%\r\nT 30%\r\n"},
		"no UTF-8":            {`printf '\xff\xfe\xc3\n\xe2\x82'`, "T \xff\xfe\xc3\nT \xe2\x82\n"},
		"a digest of its own": {`echo QITS_IMAGE_DIGEST=sha256:bad`, "T QITS_IMAGE_DIGEST=sha256:bad\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			code, log := runOwnBuild(t, c.buildctl)
			if got := timed(t, log, builtLast); code != 0 || got != c.want {
				t.Fatalf("exit %d, %q, want 0 and %q", code, got, c.want)
			}
		})
	}
	code, log := runOwnBuild(t, `echo '#1 one'`, "TZ=Asia/Tokyo")
	at, err := time.Parse("[2006-01-02T15:04:05Z]", strings.Fields(strings.TrimPrefix(log, builtFirst))[0])
	if code != 0 || err != nil || time.Since(at).Abs() > time.Minute {
		t.Fatalf("exit %d, %v: the time is not UTC now:\n%s", code, err, log)
	}
}

// buildctl's exit code is the build's, and a failed build says its last
// lines, no digest, and leaves no layout.
func TestABuildsExitCodeIsBuildctls(t *testing.T) {
	for name, c := range map[string]struct {
		buildctl string
		env      []string
		want     int
	}{
		"1":       {`exit 1`, nil, 1},
		"75":      {`exit 75`, nil, 75},
		"KILL":    {`kill -KILL $$`, nil, 137},
		"TERM":    {`kill -TERM $$`, nil, 143},
		"timeout": {`exec sleep 60`, []string{ownTimeout + "=1"}, 124},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newOwnBuildRun(t, OwnBuildScript, `mkdir -p "$LAYOUT"; echo '#1 one'; printf '#2 ERROR: last'; `+c.buildctl, c.env...)
			if err := r.cmd.Start(); err != nil {
				t.Fatal(err)
			}
			code, log := r.end(t)
			// bash may say "Killed" between them.
			said := regexp.MustCompile(`(?s)\nT #1 one\n.*T #2 ERROR: last\n`).MatchString(timeInBrackets.ReplaceAllString(log, "T "))
			if code != c.want || !said || strings.Contains(log, "QITS_IMAGE_") {
				t.Fatalf("exit %d, want %d:\n%s", code, c.want, log)
			}
			if _, err := os.Stat(r.layout); !os.IsNotExist(err) {
				t.Fatalf("a failed build left its layout: %v", err)
			}
		})
	}
}

// A silent build says so, with the whole time of the silence, and starts
// anew after a line; a part of a line is shown, not held.
func TestASilentBuildSaysSo(t *testing.T) {
	t.Parallel()
	code, log := runOwnBuild(t, `echo '#1 one'; sleep 2.5; echo '#2 two'; sleep 1.5; printf '#3 par'; sleep 1; echo t; printf '#4 par'; sleep 4.5; echo t`, "QITS_IMAGE_BUILD_QUIET_SECONDS=1")
	got := timed(t, log, builtLast)
	want := regexp.MustCompile(`^T #1 one\nT qits-release: no output for 1 s\nT qits-release: no output for 2 s\nT #2 two\n` +
		`T qits-release: no output for 1 s\nT #3 part\nT #4 par\n(T qits-release: no output for \d s\n)+T t\n$`)
	if code != 0 || !want.MatchString(got) {
		t.Fatalf("exit %d:\n%s", code, got)
	}
}

// The script ends when buildctl did, also while a process it left behind
// holds its output open.
func TestABuildEndsWithBuildctl(t *testing.T) {
	t.Parallel()
	start := time.Now()
	code, log := runOwnBuild(t, `sleep 20 & echo '#1 one'; printf '#2 par'`)
	if got := timed(t, log, builtLast); code != 0 || got != "T #1 one\nT #2 par\n" {
		t.Fatalf("exit %d, %q", code, got)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the script lived on for %s", took)
	}
}

// A cancel signals the whole process group: what buildctl says last is still
// in the log, the build fails, and nothing of it lives on.
func TestACancelledBuildKeepsItsLastLines(t *testing.T) {
	t.Parallel()
	r := newOwnBuildRun(t, OwnBuildScript, `trap 'sleep 0.3; echo "#9 CANCELED"; echo $$ > "$HOME/ended"; exit 1' TERM
mkdir -p "$LAYOUT"; echo '#1 one'; echo $$ > "$HOME/pid"; while :; do sleep 0.1; done`)
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	home := filepath.Dir(filepath.Dir(r.layout))
	file := func(name string) string {
		for range 200 {
			if b, err := os.ReadFile(filepath.Join(home, name)); err == nil && len(b) > 1 {
				return strings.TrimSpace(string(b))
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("no %s", name)
		return ""
	}
	pid := file("pid")
	// The runner signals the group, and each process outside it (timeout
	// makes a group of its own).
	_ = syscall.Kill(-r.cmd.Process.Pid, syscall.SIGTERM)
	_ = exec.Command("kill", "-TERM", pid).Run()
	code, _ := r.end(t)
	file("ended")
	for range 100 {
		b, _ := os.ReadFile(r.log)
		if strings.Contains(timeInBrackets.ReplaceAllString(string(b), "T "), "T #1 one\nT #9 CANCELED\n") {
			if code == 0 {
				t.Fatal("a cancelled build succeeded")
			}
			// Nothing holds the group's id any more once all of it ended.
			for range 100 {
				if errors.Is(syscall.Kill(-r.cmd.Process.Pid, 0), syscall.ESRCH) {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
			t.Fatal("a process of the cancelled build lives on")
		}
		time.Sleep(50 * time.Millisecond)
	}
	b, _ := os.ReadFile(r.log)
	t.Fatalf("exit %d, the last line is lost:\n%s", code, b)
}

// Where the loop that writes the times ends early, the rest of the output
// comes without them; where bash cannot print times, all of it does, as
// before qits-5234. The build's result is the same.
func TestABuildWithoutTimesBuildsAllTheSame(t *testing.T) {
	const lines = `for i in 1 2 3; do echo "#$i"; sleep 0.2; done; exit "${FAKE_EXIT:-0}"`
	noTimes := filepath.Join(t.TempDir(), "no-times")
	// Without the builtin, printf is coreutils', which knows no -v and no times.
	if err := os.WriteFile(noTimes, []byte("enable -n printf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, log := runOwnBuild(t, lines, "BASH_ENV="+noTimes)
	if code != 0 || log != builtFirst+"#1\n#2\n#3\n"+builtLast {
		t.Fatalf("exit %d:\n%s", code, log)
	}
	if code, log = runOwnBuild(t, lines, "BASH_ENV="+noTimes, "FAKE_EXIT=3"); code != 3 || log != builtFirst+"#1\n#2\n#3\n" {
		t.Fatalf("exit %d:\n%s", code, log)
	}
	broken := strings.Replace(OwnBuildScript, "      quiet=0\n", "      [ \"$line\" != '#2' ] || kill -KILL $BASHPID\n      quiet=0\n", 1)
	if broken == OwnBuildScript {
		t.Fatal("the loop was not broken")
	}
	for _, want := range []string{"0", "3"} {
		r := newOwnBuildRun(t, broken, lines, "FAKE_EXIT="+want)
		if err := r.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		code, log := r.end(t)
		if code != int(want[0]-'0') || !strings.Contains(timeInBrackets.ReplaceAllString(log, "T "), "T #1\n") || !strings.Contains(log, "\n#3\n") {
			t.Fatalf("exit %d, want %s:\n%s", code, want, log)
		}
	}
}

// Many lines and a very long one come out whole.
func TestABuildsManyAndLongLines(t *testing.T) {
	t.Parallel()
	start := time.Now()
	code, log := runOwnBuild(t, `seq -f '#7 12.34 a line of the build with a number %.0f' 20000`)
	t.Logf("20000 lines took %s", time.Since(start))
	lines := strings.Split(strings.TrimSuffix(timed(t, log, builtLast), "\n"), "\n")
	if code != 0 || len(lines) != 20000 || lines[19999] != "T #7 12.34 a line of the build with a number 20000" {
		t.Fatalf("exit %d, %d lines", code, len(lines))
	}
	start = time.Now()
	code, log = runOwnBuild(t, `head -c 1048576 /dev/zero | tr '\0' x; echo; printf after`)
	t.Logf("a line of 1 MiB took %s", time.Since(start))
	if want := "T " + strings.Repeat("x", 1<<20) + "\nT after\n"; code != 0 || timed(t, log, builtLast) != want {
		t.Fatalf("exit %d, a log of %d bytes", code, len(log))
	}
}

// Measured's peak stays the log's last line, and the line of a container
// without a builder keeps its form.
func TestTheLinesReadFromABuildsLogStay(t *testing.T) {
	cg := t.TempDir()
	for name, text := range map[string]string{"memory.current": "104857600\n", "memory.stat": "active_file 0\ninactive_file 0\n"} {
		if err := os.WriteFile(filepath.Join(cg, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := newOwnBuildRun(t, Measured(OwnBuildScript), `echo '#1 one'; echo 'java.lang.OutOfMemoryError: Java heap space'`, "QITS_MEMORY_CGROUP="+cg,
		"QITS_MEMORY_PROC="+t.TempDir()) // not the processes of a release that runs this test
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	code, log := r.end(t)
	if peak, ok := PeakOf(log); code != 0 || !ok || peak != 100 || !strings.Contains(log, "\n"+builtLast) || !OutOfMemory(log) {
		t.Fatalf("exit %d, peak %d %v:\n%s", code, peak, ok, log)
	}
	code, log = runOwnBuild(t, "exit 0", ImageBuilderEnv+"=")
	if code != 1 || log != "qits-release: this container has no image builder of its own, and this node has no other image builder for it\n" {
		t.Fatalf("exit %d:\n%s", code, log)
	}
}

// qits-5447: a build runs on the shared builder where the runner gives its
// address; one that went away for good leaves it to the request's own builder,
// and a build that failed for its own reasons is never built twice.
func TestABuildUsesTheSharedBuilderAndSurvivesItsLoss(t *testing.T) {
	const (
		address = "QITS_IMAGE_BUILD_BUILDKIT_HOST=tcp://shared:1234"
		onNode  = "qits-release: building on the node's shared builder\n"
		marker  = "\nQITS_IMAGE_SHARED_BUILD=1\n"
	)
	run := func(t *testing.T, shared, build string) (int, string) {
		t.Helper()
		t.Parallel()
		gone := filepath.Join(t.TempDir(), "gone")
		r := newOwnBuildRun(t, OwnBuildScript, build, address, "GONE="+gone)
		bin := strings.TrimPrefix(strings.SplitN(r.cmd.Env[0], ":", 2)[0], "PATH=")
		b, err := os.ReadFile(filepath.Join(bin, "buildctl"))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Replace(string(b), "#!/bin/bash\n", "#!/bin/bash\nif [ \"$2 $3\" = 'tcp://shared:1234 debug' ]; then "+shared+"; fi\non=$2\n", 1)
		if err := os.WriteFile(filepath.Join(bin, "buildctl"), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
		// The waits are cut short here, while still letting a delayed fake buildkitd come up.
		if err := os.WriteFile(filepath.Join(bin, "sleep"), []byte("#!/bin/bash\n[ \"$1\" = 1 ] && set -- 0.05\nexec /bin/sleep \"$@\"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := r.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return r.end(t)
	}
	t.Run("it builds there", func(t *testing.T) {
		code, log := run(t, "exit 0", `echo "#1 on $on"`)
		if code != 0 || !strings.HasPrefix(log, onNode) || !strings.Contains(log, "#1 on tcp://shared:1234\n") ||
			strings.Contains(log, builtFirst) || !strings.Contains(log, marker) || !strings.HasSuffix(log, builtLast) {
			t.Fatalf("exit %d:\n%s", code, log)
		}
	})
	t.Run("a failed build is not built again", func(t *testing.T) {
		code, log := run(t, "exit 0", `echo "#1 broken"; exit 1`)
		if code != 1 || strings.Count(log, "#1 broken") != 1 || !strings.Contains(log, marker) {
			t.Fatalf("exit %d:\n%s", code, log)
		}
	})
	t.Run("no answer", func(t *testing.T) {
		code, log := run(t, "exit 1", `echo "#1 on ${on%%:*}"`)
		if code != 0 || !strings.Contains(log, builtFirst) || !strings.Contains(log, "#1 on unix\n") || strings.Contains(log, marker) {
			t.Fatalf("exit %d:\n%s", code, log)
		}
	})
	t.Run("gone and back", func(t *testing.T) {
		code, log := run(t, `if [ -e "$GONE" ]; then n=$(cat "$GONE"); echo $((n - 1)) > "$GONE"; [ "$n" -le 0 ]; exit; fi; exit 0`,
			`if [ ! -e "$GONE" ]; then echo 3 > "$GONE"; echo '#1 lost'; exit 1; fi; echo "#1 on $on"`)
		if code != 0 || !strings.Contains(log, "is back; building again\n") || !strings.Contains(log, "#1 on tcp://shared:1234\n") || strings.Contains(log, builtFirst) {
			t.Fatalf("exit %d:\n%s", code, log)
		}
	})
	t.Run("back at once", func(t *testing.T) {
		code, log := run(t, "exit 0", `if [ ! -e "$GONE" ]; then : > "$GONE"
echo 'error: failed to receive status: rpc error: code = Unavailable desc = error reading from server: EOF' >&2; exit 1; fi; echo "#1 on $on"`)
		if code != 0 || !strings.Contains(log, "is back; building again\n") || !strings.Contains(log, "#1 on tcp://shared:1234\n") {
			t.Fatalf("exit %d:\n%s", code, log)
		}
	})
	t.Run("a killed step is built again without a shared memory limit", func(t *testing.T) {
		t.Parallel()
		r := newOwnBuildRun(t, OwnBuildScript, `echo "#1 on ${on%%:*}"; [ "${on%%:*}" = unix ] ||
{ echo 'error: failed to solve: process "/bin/sh -c go build" did not complete successfully: exit code: 137' >&2; exit 1; }`,
			"QITS_IMAGE_BUILD_BUILDKIT_HOST=tcp://nodes-1:1234")
		bin := strings.TrimPrefix(strings.SplitN(r.cmd.Env[0], ":", 2)[0], "PATH=")
		b, err := os.ReadFile(filepath.Join(bin, "buildctl"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "buildctl"), []byte(strings.Replace(string(b), "#!/bin/bash\n", "#!/bin/bash\non=$2\n", 1)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := r.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		code, log := r.end(t)
		if code != 0 || strings.Count(log, "#1 on") != 2 || !strings.Contains(log, "#1 on unix\n") || strings.Contains(log, marker) {
			t.Fatalf("exit %d:\n%s", code, log)
		}
	})
	t.Run("gone for good", func(t *testing.T) {
		code, log := run(t, `[ ! -e "$GONE" ]; exit`, `if [ ! -e "$GONE" ]; then : > "$GONE"; exit 1; fi; echo "#1 on ${on%%:*}"`)
		if code != 0 || !strings.Contains(log, "shared builder went away\n"+builtFirst) || !strings.Contains(log, "#1 on unix\n") || strings.Contains(log, marker) {
			t.Fatalf("exit %d:\n%s", code, log)
		}
	})
}

// A failure quotes a build's last lines without their times, and a long
// silence as one line; what failed is read from it as without times.
func TestAFailureQuotesABuildWithoutItsTimes(t *testing.T) {
	const at = "[2026-12-25T00:13:21Z] "
	var b bytes.Buffer
	b.WriteString(at + "#6 RUN make\n" + at + "#6 1.2 [ERROR] no space\n")
	for _, s := range []string{"60", "120", "180"} {
		b.WriteString(at + buildQuiet + s + " s\n")
	}
	b.WriteString("qits-release: memory peak 100 MB\n")
	if got, want := lastLines(b.String(), 4), "#6 RUN make\n#6 1.2 [ERROR] no space\n"+buildQuiet+"180 s\nqits-release: memory peak 100 MB"; got != want {
		t.Fatalf("%q, want %q", got, want)
	}
	if note, sum := failureNote(b.String(), nil); sum != nil || strings.Contains(note, "2026-") {
		t.Fatalf("%q %v", note, sum)
	}
	const goTest = "--- FAIL: TestX (0.00s)\n    x_test.go:3: no\nFAIL\n"
	plain := failures.Summarize(goTest)
	if got := failures.Summarize(at + strings.ReplaceAll(strings.TrimSuffix(goTest, "\n"), "\n", "\n"+at)); plain.Empty() || got.Text(0) != plain.Text(0) {
		t.Fatalf("%q, want %q", got.Text(0), plain.Text(0))
	}
}

// qits-6111: OwnBuildScript clears its EXIT trap around launching background
// rootlesskit/buildkitd so killing $bk before child execve never runs cleanup()
// in the child and leaks "wait_for: No record of process" into the step log.
func TestABuildDoesNotLeakExitTrapToBuildkitd(t *testing.T) {
	t.Parallel()
	// Padding PATH with /dev/null entries before slow/rootlesskit keeps the
	// forked child inside bash's pre-redirection/pre-execve PATH lookup while
	// the parent finishes and cleanup() sends SIGTERM to $bk.
	pad := strings.Repeat("/dev/null:", 10000)
	for range 5 {
		r := newOwnBuildRun(t, OwnBuildScript, `echo '#1 one'`)
		bin := strings.TrimPrefix(strings.SplitN(r.cmd.Env[0], ":", 2)[0], "PATH=")
		slow := t.TempDir()
		if err := os.Rename(filepath.Join(bin, "rootlesskit"), filepath.Join(slow, "rootlesskit")); err != nil {
			t.Fatal(err)
		}
		for _, tool := range []string{"seq", "rm", "timeout", "sed", "head"} {
			p, err := exec.LookPath(tool)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(p, filepath.Join(bin, tool)); err != nil {
				t.Fatal(err)
			}
		}
		// Let debug succeed immediately here so cleanup() races pre-exec $bk,
		// exercising the production trap - EXIT guard directly.
		buildctl := `#!/bin/bash
[ "$3" != debug ] || exit 0
while [ "$1" != --metadata-file ]; do shift; done
printf '{"containerimage.digest": "` + timesDigest + `"}' > "$2"
echo '#1 one'
`
		if err := os.WriteFile(filepath.Join(bin, "buildctl"), []byte(buildctl), 0o755); err != nil {
			t.Fatal(err)
		}
		r.cmd.Env[0] = "PATH=" + bin + ":" + pad + slow + ":" + os.Getenv("PATH")
		if err := r.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		code, log := r.end(t)
		if got := timed(t, log, builtLast); code != 0 || got != "T #1 one\n" {
			t.Fatalf("exit %d, %q, want 0 and %q\nfull log:\n%s", code, got, "T #1 one\n", log)
		}
	}
}
