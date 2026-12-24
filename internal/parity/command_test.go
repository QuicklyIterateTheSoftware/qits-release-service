package parity

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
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
	if r, ok := ParseReport(out); !ok || len(r.Entries) != 1 || r.Entries[0].OperationID != "getRun" || r.Entries[0].Status != apigen.ParityStatusUnmatched.String() {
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

// A pact past a limit, alone or with the others, fails the fold and is in
// its report, with its name, size and the limit, and hides nothing else
// that is wrong (qits-4252); pacts of ten times today's largest pass.
func TestAPactPastALimitIsRefused(t *testing.T) {
	sha := strings.Repeat("e", 40)
	providers := []string{"qits-a-service", "qits-b-service", "qits-c-service", "qits-d-service", "qits-e-service"}
	const invalid = `{"provider":{"name":"qits-b-service"},"interactions":[{"description":"x"}]}`
	size := func(mb int, provider string) int { return mb<<20 + len(pact(provider, "op")) }
	tooLarge := fmt.Sprintf("qits-landing-app's pacts/qits-landing-app_qits-a-service.json: the file is larger than this check reads (%d bytes, at most 8388608)", size(9, providers[0]))
	together := fmt.Sprintf("qits-landing-app's pacts/qits-landing-app_qits-e-service.json (%d bytes) is not read: the pacts are larger together than this check reads (at most 33554432 bytes)", size(7, providers[4]))
	const unread = "pacts/qits-landing-app_qits-b-service.json: interaction 'x' carries no comments.references.qits-call.operationId"
	for name, c := range map[string]struct {
		mb        []int
		framework string
		second    string // the second pact, when it is not a good one
		failures  []string
		refused   []string
	}{
		"within":                        {mb: []int{7, 7, 7, 7, 2}, framework: "pact-js"},
		"one too large":                 {mb: []int{9, 0, 0, 0, 0}, framework: "pact-js", failures: []string{tooLarge}, refused: []string{tooLarge}},
		"too large together":            {mb: []int{7, 7, 7, 7, 7}, framework: "pact-js", failures: []string{together}, refused: []string{together}},
		"too large and another invalid": {mb: []int{9, 0, 0, 0, 0}, framework: "pact-js", second: invalid, failures: []string{tooLarge, unread}, refused: []string{tooLarge, unread}},
		"too large and a bad framework": {mb: []int{9, 0, 0, 0, 0}, framework: "nonsense", failures: []string{tooLarge}, refused: []string{"contracts.mirror.framework is 'nonsense'"}},
		"together and a bad framework":  {mb: []int{7, 7, 7, 7, 7}, framework: "nonsense", failures: []string{together}, refused: []string{"contracts.mirror.framework is 'nonsense'"}},
	} {
		t.Run(name, func(t *testing.T) {
			fold := filepath.Join(t.TempDir(), "fold")
			if err := os.MkdirAll(filepath.Join(fold, filepath.Dir(ReleasePath)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(fold, ReleasePath), declaration(mirrorOf(cliRepo, c.framework, ""), providers...), 0o644); err != nil {
				t.Fatal(err)
			}
			made := map[string][]string{}
			for i, p := range providers {
				made[p] = []string{"op"}
				content := pact(p, "op")
				if i == 1 && c.second != "" {
					content = []byte(c.second)
				}
				file := filepath.Join(fold, PactPath(landingApp, p))
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, append(bytes.Repeat([]byte(" "), c.mb[i]<<20), content...), 0o644); err != nil {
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
			want := 0
			if len(c.refused) > 0 {
				want = 1
			}
			if code != want {
				t.Errorf("exit %d, want %d: %s", code, want, errs.String())
			}
			for _, w := range c.refused {
				if !strings.Contains(errs.String(), w) {
					t.Errorf("the refusal lacks %q:\n%s", w, errs.String())
				}
			}
			if r, ok := ParseReport(out.String()); !ok || !slices.Equal(r.Failures, prefixed(c.failures)) {
				t.Errorf("reported %v, failures %q", ok, r.Failures)
			}
		})
	}
}

// prefixed are the failures as a report names them, each with its owner.
func prefixed(failures []string) []string {
	var out []string
	for _, f := range failures {
		if !strings.HasPrefix(f, landingApp) {
			f = landingApp + "'s " + f
		}
		out = append(out, f)
	}
	return out
}
