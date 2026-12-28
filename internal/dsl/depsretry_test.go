package dsl

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// depsRun runs a dependency step's rendered text as a container would, its
// tries counted in <root>/runs, and answers its output and error.
func depsRun(t *testing.T, step PlanStep, env ...string) (string, int, error) {
	t.Helper()
	root := t.TempDir()
	wt := filepath.Join(root, "fold")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	step.Script = strings.ReplaceAll(step.Script, "RUNS", filepath.Join(root, "runs"))
	text := strings.ReplaceAll(Render(step), "/workspace", root)
	text = strings.ReplaceAll(text, "mkdir -p \"$HOME\"", "mkdir -p \"$HOME\" 2>/dev/null || true; :")
	cmd := exec.Command("bash", "-c", text)
	cmd.Env = append([]string{"QITS_DOMAIN=example.org", RootEnv + "=" + root, "QITS_WORKTREE=" + wt, "PATH=/usr/bin:/bin",
		DepsRetryFirstEnv + "=1"}, env...)
	out, err := cmd.CombinedOutput()
	b, _ := os.ReadFile(filepath.Join(root, "runs"))
	return string(out), strings.Count(string(b), "run"), err
}

// A dependency step that fails for a cause that may pass runs again
// (qits-3987): on 2026-12-16 a 401 window of the platform failed steps
// 77135 (go) and 77113 (maven) and rejected their requests.
func TestADependencyStepRunsAgainAfterATransientFailure(t *testing.T) {
	t.Parallel()
	// Fails twice as go printed it, then passes; every try's output is in the log.
	script := "echo run >> RUNS\n" +
		"n=$(grep -c run RUNS)\n" +
		"echo \"try $n output\"\n" +
		"if [ \"$n\" -le 2 ]; then echo 'go: example.org/m@v1.0.0: reading https://registry.qits.example.org/artifacts/go/go/m/@v/v1.0.0.mod: 401 Unauthorized' >&2; exit 1; fi\n"
	out, runs, err := depsRun(t, PlanStep{Phase: Dependencies, Owner: OwnerArchetype, Name: "go modules", Script: script},
		DepsRetrySecondsEnv+"=60")
	if err != nil || runs != 3 {
		t.Fatalf("%v, %d tries\n%s", err, runs, out)
	}
	for _, want := range []string{"try 1 output", "try 3 output",
		"qits-release: try 1 failed for a cause that may pass (go: example.org/m@v1.0.0: reading https://registry.qits.example.org/artifacts/go/go/m/@v/v1.0.0.mod: 401 Unauthorized); it runs again in 1s",
		"qits-release: try 2 failed for a cause that may pass", "it runs again in 2s"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
}

// One that lasts gives up once the time is up, its last line naming the cause.
func TestADependencyStepGivesUpOnALastingTransientFailureNamingTheCause(t *testing.T) {
	t.Parallel()
	script := "echo run >> RUNS\n" +
		"echo '[ERROR] Could not transfer artifact io.quarkus.platform:quarkus-bom:pom:3.40.1 from/to qits-central-proxy (https://mirror.qits.example.org/mirror/maven/central): status code: 401, reason phrase: Unauthorized (401)'\n" +
		"exit 1\n"
	out, runs, err := depsRun(t, PlanStep{Phase: Dependencies, Owner: OwnerRepository, Name: "maven dependencies", Script: script},
		DepsRetrySecondsEnv+"=2")
	var exit *exec.ExitError
	if err == nil || !errors.As(err, &exit) || exit.ExitCode() != 1 || runs != 2 {
		t.Fatalf("%v, %d tries\n%s", err, runs, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	last := lines[len(lines)-1]
	if !regexp.MustCompile(`^qits-release: it failed 2 times in [0-9]+s, the last time for a cause that may pass, which lasted: .*status code: 401`).MatchString(last) {
		t.Fatalf("last line %q", last)
	}
}

// A failure that names no such cause fails at once, with its own status,
// and the step's set -e holds inside the retried script.
func TestADependencyStepFailsAtOnceForAnyOtherCause(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"404":    "echo run >> RUNS\necho 'go: example.org/m@v9: reading https://x/@v/v9.mod: 404 Not Found' >&2\nexit 4\n",
		"set -e": "echo run >> RUNS\nfalse\necho 'reached after false: 503 Service Unavailable'\n",
	} {
		t.Run(name, func(t *testing.T) {
			out, runs, err := depsRun(t, PlanStep{Phase: Dependencies, Owner: OwnerArchetype, Name: "x", Script: script},
				DepsRetrySecondsEnv+"=60")
			if err == nil || runs != 1 || strings.Contains(out, "reached after false") || strings.Contains(out, "may pass") {
				t.Fatalf("%v, %d tries\n%s", err, runs, out)
			}
		})
	}
	_, _, err := depsRun(t, PlanStep{Phase: Dependencies, Owner: OwnerArchetype, Name: "x", Script: "echo run >> RUNS\nexit 4\n"})
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 4 {
		t.Fatalf("status %v, want 4", err)
	}
}

// A keyed step is retried too, and leaves its mark only once a try passed.
func TestAKeyedDependencyStepIsRetriedAndMarkedOnce(t *testing.T) {
	t.Parallel()
	script := "echo run >> RUNS\n" +
		"[ \"$(grep -c run RUNS)\" -gt 1 ] || { echo 'npm error code ECONNRESET' >&2; exit 1; }\n" +
		"mkdir -p node_modules/x\n"
	step := PlanStep{Phase: Dependencies, Owner: OwnerArchetype, Name: "npm packages", Key: []string{"package-lock.json"}, Script: script}
	out, runs, err := depsRun(t, step, DepsRetrySecondsEnv+"=60")
	if err != nil || runs != 2 || !strings.Contains(out, "ECONNRESET") {
		t.Fatalf("%v, %d tries\n%s", err, runs, out)
	}
}

// Only the archetype's and the repository's dependency steps are retried:
// the platform's hold a token they drop on the way, and other phases build.
func TestOnlyTheirDependencyStepsAreRetried(t *testing.T) {
	t.Parallel()
	for _, s := range []PlanStep{
		{Phase: Dependencies, Owner: OwnerPlatform, Name: "x", Script: "true"},
		{Phase: Build, Owner: OwnerArchetype, Name: "x", Script: "true"},
		{Phase: Checkout, Owner: OwnerRepository, Name: "x", Script: "true"},
	} {
		if DependencyRetried(s) || strings.Contains(Render(s), "qits_deps_try") {
			t.Errorf("%s/%s of %s is retried", s.Phase, s.Name, s.Owner)
		}
	}
	if !strings.Contains(Render(PlanStep{Phase: Dependencies, Owner: OwnerRepository, Name: "x", Script: "true"}), "qits_deps_try") {
		t.Error("a repository's dependency step is not retried")
	}
}

// The causes as the tools print them, and lines that look alike but are not.
func TestTransientCause(t *testing.T) {
	t.Parallel()
	re := regexp.MustCompile("(?i)" + TransientCause)
	for _, line := range []string{
		"go: m@v1: reading https://registry.qits.example.org/artifacts/go/go/m/@v/v1.mod: 401 Unauthorized",
		"Could not transfer artifact a:b:pom:1 from/to qits-central-proxy (https://mirror/x): status code: 401, reason phrase: Unauthorized (401)",
		"Could not transfer artifact a:b:pom:1 from/to central (https://x): status code: 502, reason phrase: Bad Gateway (502)",
		"npm error code E503",
		"npm error code ECONNRESET",
		"curl: (22) The requested URL returned error: 504",
		"dial tcp 172.21.0.1:47380: connect: connection refused",
		"net/http: TLS handshake timeout",
		"read tcp 10.0.0.2:5555->10.0.0.1:443: read: connection reset by peer",
		"Could not resolve host: registry.qits.example.org",
		"HTTP/1.1 429 Too Many Requests",
		"go: m@v1: reading https://x/@v/v1.zip: 503 Service Unavailable",
	} {
		if !re.MatchString(line) {
			t.Errorf("not transient: %s", line)
		}
	}
	for _, line := range []string{
		"go: m@v9: reading https://x/@v/v9.mod: 404 Not Found",
		"[ERROR] 'dependencies.dependency.version' for io.quarkus:quarkus-arc:jar is missing. @ line 503, column 21",
		"npm error code E404",
		"status code: 403, reason phrase: Forbidden (403)",
		"compiled 401 files in 5002 ms",
	} {
		if re.MatchString(line) {
			t.Errorf("transient: %s", line)
		}
	}
	if strings.Contains(TransientCause, "'") {
		t.Fatal("the pattern goes in single quotes")
	}
}
