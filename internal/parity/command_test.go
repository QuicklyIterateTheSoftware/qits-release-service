package parity

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The command reads the gated side in the worktree and the counterpart in
// its environment: 0 passes or tells the drift (never refused, qits-3721),
// 1 cannot read the fold, 2 is a wrong environment. A link out of the worktree is not followed.
func TestTheCommand(t *testing.T) {
	volume := t.TempDir()
	fold := filepath.Join(volume, "fold")
	write := func(path string, b []byte) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sha := strings.Repeat("e", 40)
	counterpart, err := Encode(cli(t, mirrorOf(landingApp, "pact-jvm", ""), map[string][]string{"qits-ci-service": {"listRuns"}}))
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"QITS_WORKTREE": fold, "QITS_CI_REPO_NAME": landingApp, "QITS_CI_SHA": sha, EnvCounterpart: counterpart}
	run := func() (int, string, string) {
		var out, errs bytes.Buffer
		code := Main(func(k string) string { return vars[k] }, &out, &errs)
		return code, out.String(), errs.String()
	}
	if err := os.MkdirAll(fold, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "release.yml is not in the worktree") {
		t.Fatalf("no release.yml: %d %q", code, errs)
	}
	write(filepath.Join(fold, ReleasePath), []byte("archetype: app\n"))
	if code, out, _ := run(); code != 0 || !strings.Contains(out, "declares no contracts.mirror") {
		t.Fatalf("no mirror: %d %q", code, out)
	}
	write(filepath.Join(fold, ReleasePath), []byte("contracts: x\n"))
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "contracts must be a mapping") {
		t.Fatalf("a bad release.yml: %d %q", code, errs)
	}
	write(filepath.Join(fold, ReleasePath), declaration(mirrorOf(cliRepo, "pact-js", ""), "qits-ci-service"))
	write(filepath.Join(fold, PactPath(landingApp, "qits-ci-service")), pact("qits-ci-service", "listRuns"))
	if code, out, _ := run(); code != 0 || !strings.Contains(out, "pact parity holds between qits-landing-app and qits-platform-access-monorepo") {
		t.Fatalf("in parity: %d %q", code, out)
	}
	write(filepath.Join(fold, PactPath(landingApp, "qits-ci-service")), pact("qits-ci-service", "listRuns", "getRun"))
	code, out, errs := run()
	// Drift is told and reported, never refused (qits-3721).
	if r, ok := ParseReport(out); !ok || len(r.Entries) != 1 || r.Entries[0].OperationID != "getRun" || r.Entries[0].Status != Unmatched {
		t.Fatalf("the report: %v %+v in %q", ok, r, out)
	}
	if code != 0 || errs != "" || strings.Contains(out, "pact parity holds") ||
		!strings.Contains(out, "\nqits-release: "+driftHeading+"\nqits-ci-service getRun: made by qits-landing-app") {
		t.Fatalf("drift: %d %q %q", code, out, errs)
	}
	// A pact of the fold that cannot be read whole still refuses it.
	write(filepath.Join(fold, PactPath(landingApp, "qits-ci-service")), []byte(`{"provider":{"name":"qits-ci-service"},"interactions":[{"description":"x"}]}`))
	if code, _, errs := run(); code != 1 || !strings.HasPrefix(errs, "qits-release: this fold is refused: pact parity between") {
		t.Fatalf("an unreadable pact: %d %q", code, errs)
	}
	write(filepath.Join(fold, PactPath(landingApp, "qits-ci-service")), pact("qits-ci-service", "listRuns", "getRun"))
	// A counterpart that declares no mirror: the note is said.
	vars[EnvCounterpart], _ = Encode(cli(t, "", map[string][]string{"qits-ci-service": {"listRuns"}}))
	if code, out, _ := run(); code != 0 || !strings.Contains(out, "is not checked") {
		t.Fatalf("a note: %d %q", code, out)
	}
	// A pact linked out of the worktree is refused, not read.
	write(filepath.Join(volume, "outside.json"), pact("qits-ci-service", "listRuns"))
	if err := os.Remove(filepath.Join(fold, PactPath(landingApp, "qits-ci-service"))); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(volume, "outside.json"), filepath.Join(fold, PactPath(landingApp, "qits-ci-service"))); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := run(); code != 1 || !strings.Contains(errs, "cannot read the fold") {
		t.Fatalf("a link out: %d %q", code, errs)
	}
	// A named pipe in a pact's or release.yml's place fails the check at
	// once: opening it would wait for a writer until the step's limit.
	for _, p := range []string{PactPath(landingApp, "qits-ci-service"), ReleasePath} {
		file := filepath.Join(fold, p)
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(file, 0o644); err != nil {
			t.Fatal(err)
		}
		done := make(chan string, 1)
		go func() { code, _, errs := run(); done <- fmt.Sprint(code, " ", errs) }()
		select {
		case got := <-done:
			if !strings.HasPrefix(got, "1 ") || !strings.Contains(got, p+" is not a file") {
				t.Fatalf("a pipe as %s: %s", p, got)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("a pipe as %s blocks the check", p)
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
		write(file, declaration(mirrorOf(cliRepo, "pact-js", ""), "qits-ci-service"))
	}
	for name, change := range map[string]func(){
		"no counterpart":      func() { vars[EnvCounterpart] = "" },
		"another counterpart": func() { vars[EnvCounterpart] = `{"repository":"qits-other-app"}` },
		"no repository":       func() { delete(vars, "QITS_CI_REPO_NAME") },
		"no commit":           func() { vars["QITS_CI_SHA"] = "HEAD" },
		"no worktree":         func() { vars["QITS_WORKTREE"] = "/etc" },
	} {
		vars = map[string]string{"QITS_WORKTREE": fold, "QITS_CI_REPO_NAME": landingApp, "QITS_CI_SHA": sha, EnvCounterpart: counterpart}
		change()
		if code, _, _ := run(); code != 2 {
			t.Fatalf("%s: %d", name, code)
		}
	}
}

// Pacts past a limit, one alone or all together, are a warning and never
// fail the fold (qits-4252); pacts of ten times today's largest pass.
func TestPactsPastALimitAreAWarning(t *testing.T) {
	sha := strings.Repeat("e", 40)
	providers := []string{"qits-a-service", "qits-b-service", "qits-c-service", "qits-d-service", "qits-e-service"}
	for name, c := range map[string]struct {
		mb      []int
		checked bool
	}{
		"within":             {[]int{7, 7, 7, 7, 2}, true},
		"one too large":      {[]int{9, 0, 0, 0, 0}, false},
		"too large together": {[]int{7, 7, 7, 7, 7}, false},
	} {
		fold := filepath.Join(t.TempDir(), "fold")
		if err := os.MkdirAll(filepath.Join(fold, filepath.Dir(ReleasePath)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fold, ReleasePath), declaration(mirrorOf(cliRepo, "pact-js", ""), providers...), 0o644); err != nil {
			t.Fatal(err)
		}
		made := map[string][]string{}
		for i, p := range providers {
			made[p] = []string{"op"}
			file := filepath.Join(fold, PactPath(landingApp, p))
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, append(bytes.Repeat([]byte(" "), c.mb[i]<<20), pact(p, "op")...), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		counterpart, err := Encode(cli(t, mirrorOf(landingApp, "pact-jvm", ""), made))
		if err != nil {
			t.Fatal(err)
		}
		vars := map[string]string{"QITS_WORKTREE": fold, "QITS_CI_REPO_NAME": landingApp, "QITS_CI_SHA": sha, EnvCounterpart: counterpart}
		var out, errs bytes.Buffer
		code := Main(func(k string) string { return vars[k] }, &out, &errs)
		_, reported := ParseReport(out.String())
		if warned := strings.Contains(errs.String(), "warning: pact parity is not checked"); code != 0 || warned == c.checked || reported != c.checked {
			t.Errorf("%s: %d, reported %v: %s %s", name, code, reported, out.String(), errs.String())
		}
	}
}
