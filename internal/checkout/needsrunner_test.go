package checkout

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// buildOf runs an image build of dockerfile. In the request's own builder and in one of
// this service it can only fail, when it needs a network of its own.
func buildOf(t *testing.T, dockerfile, builder string, env ...string) (code int, log, calls string) {
	t.Helper()
	calls = filepath.Join(t.TempDir(), "calls")
	r := newOwnBuildRun(t, OwnBuildScript, `echo built >> "$CALLS"`, append([]string{"QITS_IMAGE_BUILD_BUILDKIT_HOST=" + builder, "CALLS=" + calls}, env...)...)
	root := strings.TrimPrefix(r.cmd.Env[1], "HOME=")
	if err := os.WriteFile(filepath.Join(root, "fold", "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	code, log = r.end(t)
	b, _ := os.ReadFile(calls)
	return code, log, string(b)
}

const (
	ourBuilder     = "tcp://nodes-1:1234"
	runnersBuilder = "tcp://qits-system-runner-buildkitd-1:1234"
)

// qits-5760: neither the request's own builder nor one of this service may make a network,
// so such a build goes to the runner's, and never starts elsewhere.
func TestABuildThatNeedsANetworkOfItsOwn(t *testing.T) {
	t.Parallel()
	const net, syntax = "RUN --network=none", "# syntax="
	for name, c := range map[string]struct {
		dockerfile string
		line       string // "" when any builder can
		what       string
	}{
		"plain":                       {"FROM x\nRUN make\n", "", ""},
		"no network":                  {"FROM x\nRUN --network=none make\n", "2", net},
		"another case, no last line":  {"from x\n  run --Network=NONE make", "2", net},
		"after another flag":          {"FROM x\nRUN --mount=type=cache,target=/c --network=none make\n", "2", net},
		"in quotes":                   {"FROM x\nRUN --network=\"none\" make\n", "2", net},
		"over several lines":          {"FROM x\n\nRUN --mount=type=cache,target=/c \\\n  # why\n\n  --network=none \\\n  make\n", "3", net},
		"with a blank after the cut":  {"FROM x\nRUN \\  \n--network=none make\n", "2", net},
		"with another escape":         {"# escape=`\nFROM x\nRUN `\n--network=none make\n", "3", net},
		"in a file of another system": {"FROM x\r\nRUN \\\r\n--network=none make\r\n", "2", net},
		"after a heredoc":             {"FROM x\nCOPY <<-EOF /x\n\tRUN a\n\tEOF\nRUN --network=none make\n", "5", net},
		"another network":             {"FROM x\nRUN --network=default make\n", "", ""},
		"an argument of the command":  {"FROM x\nRUN docker run --network=none y\n", "", ""},
		"a comment":                   {"FROM x\n# RUN --network=none make\n#RUN --network=none make\n", "", ""},
		"in a heredoc":                {"FROM x\nCOPY <<'EOF' <<B /x\nRUN --network=none make\nEOF\nRUN --network=none make\nB\nRUN make\n", "", ""},
		"a line of a command":         {"FROM x\nRUN echo \\\nRUN --network=none make\n", "", ""},
		"a frontend image":            {"# syntax=docker/dockerfile:1\nFROM x\n", "1", syntax + "docker/dockerfile:1"},
		"a frontend image, spelled otherwise": {"\xef\xbb\xbf#!/bin/x\n#check=skip=all\n#  Syntax = docker/dockerfile:1.7  \r\nFROM x\n", "3",
			syntax + "docker/dockerfile:1.7"},
		"no directive after a comment":      {"# our image\n# syntax=docker/dockerfile:1\nFROM x\n", "", ""},
		"no directive after a blank line":   {"\n# syntax=docker/dockerfile:1\nFROM x\n", "", ""},
		"no directive after an instruction": {"FROM x\n# syntax=docker/dockerfile:1\n", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, builder := range []string{"", ourBuilder, "unix:///builder/buildkitd.sock", runnersBuilder} {
				code, log, calls := buildOf(t, c.dockerfile, builder)
				if c.line == "" || builder == runnersBuilder {
					if code != 0 || calls != "built\n" || strings.Contains(log, "network of its own") {
						t.Errorf("on %q: exit %d, %q:\n%s", builder, code, calls, log)
					}
					continue
				}
				if code != OwnBuildNeedsRunner || calls != "" || strings.Count(log, "\n") != 1 ||
					!strings.HasPrefix(log, "qits-release: ./Dockerfile line "+c.line+" has ") || !strings.Contains(log, c.what+")") ||
					!strings.HasSuffix(log, "; this image builds on the node's shared builder\n") {
					t.Errorf("on %q: exit %d, %q:\n%s", builder, code, calls, log)
				}
			}
		})
	}
}

// A container of nodes-control has no runner's builder beside it.
func TestABuildThatNeedsANetworkOfItsOwnFailsWithoutARunner(t *testing.T) {
	t.Parallel()
	for dockerfile, want := range map[string]string{
		"FROM x\nRUN --network=none make\n": "qits-release: ./Dockerfile line 2 has a step with a network of its own (RUN --network=none), which the image builders of this node cannot run: take --network=none out, ",
		"# syntax=x/y:1\nFROM x\n":          "qits-release: ./Dockerfile line 1 has a frontend image of its own (# syntax=x/y:1), which the image builders of this node cannot run: take the line out, ",
	} {
		for _, builder := range []string{"", ourBuilder} {
			code, log, calls := buildOf(t, dockerfile, builder, NoRunnerBuilderEnv+"=1")
			if code != 1 || calls != "" || !strings.HasPrefix(log, want) || strings.Contains(log, "runner") {
				t.Errorf("on %q: exit %d, %q:\n%s", builder, code, calls, log)
			}
		}
	}
	if code, log, calls := buildOf(t, "FROM x\nRUN make\n", "", NoRunnerBuilderEnv+"=1"); code != 0 || calls != "built\n" {
		t.Errorf("a plain one: exit %d:\n%s", code, log)
	}
}

// The runner's builder went away, and the own one cannot take the build either.
func TestABuildThatNeedsANetworkDoesNotFallBackToItsOwnBuilder(t *testing.T) {
	t.Parallel()
	r := newOwnBuildRun(t, OwnBuildScript, "", "QITS_IMAGE_BUILD_BUILDKIT_HOST="+runnersBuilder)
	bin := strings.TrimPrefix(strings.SplitN(r.cmd.Env[0], ":", 2)[0], "PATH=")
	for name, body := range map[string]string{"buildctl": "exit 1", "sleep": `[ "$1" = 1 ] || exec /bin/sleep "$@"`} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(strings.TrimPrefix(r.cmd.Env[1], "HOME="), "fold", "Dockerfile"), []byte("FROM x\nRUN --network=none make\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if code, log := r.end(t); code != OwnBuildNeedsRunner || strings.Contains(log, "own BuildKit") {
		t.Errorf("exit %d:\n%s", code, log)
	}
}

// A frontend image that no line of the Dockerfile names, as with the argument
// BUILDKIT_SYNTAX: the builder refuses it, and the own one could not run it.
func TestAFrontendImageThatIsRefusedGoesToTheRunner(t *testing.T) {
	t.Parallel()
	const refused = `echo "#1 on $on"; echo "error: failed to solve: 'some/frontend:1' is not an allowed gateway source" >&2; exit 1`
	code, log, calls, _ := runOnBuilder(t, refused, builderKeys...)
	if code != OwnBuildNeedsRunner || strings.Count(calls, " build --progress") != 1 || !strings.Contains(log, "frontend image") {
		t.Errorf("exit %d:\n%s", code, log)
	}
	if code, log, _, _ = runOnBuilder(t, refused, append([]string{NoRunnerBuilderEnv + "=1"}, builderKeys...)...); code != 1 || !strings.Contains(log, "build without it") {
		t.Errorf("without a runner: exit %d:\n%s", code, log)
	}
}

// How long a builder that does not answer is asked. The pauses take no time here, and are
// counted: until it has started, up to 20 seconds, it refuses each call at once. A call may
// cross into the next second here, and then counts for two.
func TestABuilderThatIsStartingIsWaitedFor(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, starting string) (log string, asked int, took time.Duration) {
		t.Helper()
		out := t.TempDir()
		r := newOwnBuildRun(t, OwnBuildScript, "", "QITS_IMAGE_BUILD_BUILDKIT_HOST="+ourBuilder, "OUT="+out)
		bin := strings.TrimPrefix(strings.SplitN(r.cmd.Env[0], ":", 2)[0], "PATH=")
		for name, body := range map[string]string{
			"sleep":   `[ "$1" = 1 ] || exec /bin/sleep "$@"`,
			"timeout": `if [ "$1" = 10 ]; then shift; exec /usr/bin/timeout 2 "$@"; fi; exec /usr/bin/timeout "$@"`,
			"buildctl": `if [ "$3" = debug ]; then
  case "$2" in unix:*) exit 0 ;; esac
  echo x >> "$OUT/asked"
  ` + starting + `
fi
while [ "$1" != --metadata-file ]; do shift; done
printf '{"containerimage.digest": "` + timesDigest + `"}' > "$2"`,
		} {
			if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		began := time.Now()
		if err := r.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		code, log := r.end(t)
		took = time.Since(began)
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, log)
		}
		b, _ := os.ReadFile(filepath.Join(out, "asked"))
		return log, strings.Count(string(b), "x"), took
	}
	const own = "qits-release: building in this request's own BuildKit"
	if log, asked, _ := run(t, `[ "$(wc -l < "$OUT/asked")" -gt 12 ]; exit`); asked != 13 || strings.Contains(log, own) {
		t.Errorf("one that starts meanwhile was asked %d times:\n%s", asked, log)
	}
	if log, asked, _ := run(t, "exit 1"); asked < 15 || asked > 25 || !strings.Contains(log, "does not answer\n"+own) {
		t.Errorf("one that never answers was asked %d times:\n%s", asked, log)
	}
	// Each call hangs for 2 seconds here, for 10 outside.
	if log, asked, took := run(t, "exec /bin/sleep 300"); asked > 9 || took > 40*time.Second || !strings.Contains(log, "does not answer\n"+own) {
		t.Errorf("one that hangs was asked %d times in %s:\n%s", asked, took, log)
	}
}
