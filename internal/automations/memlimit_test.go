package automations

import (
	"context"
	"errors"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

// fakeLimits answers qits-maintenance's decisions per repository.
type fakeLimits struct {
	decisions map[string][]MemoryDecision
	err       error
	asked     []string
}

func (f *fakeLimits) MemoryLimits(_ context.Context, repository string) ([]MemoryDecision, error) {
	f.asked = append(f.asked, repository)
	return f.decisions[repository], f.err
}

const deploymentsYml = "# The service.\nhost: x\n\n# Measured.\nmemory: 256m   # the ceiling\n\nresources: postgresql:db\n"

func i64(v int64) *int64 { return &v }

// raise is the live decision of qits-artifacts-goservice on 2026-12-20, for
// the test's repository.
func raise() MemoryDecision {
	return MemoryDecision{Repository: "qits-x", File: DeploymentsPath, Application: "qits-x", Current: ptr("256m"), Proposed: ptr("384m"),
		Step: ptr("384m"), Reason: "RAISE_OOM", Explanation: "OOM-killed at 256m within 2026-12-11..2026-12-20: a peak at the limit +10% asks for 384m",
		PeakBytes: i64(286011392), WorkingSetPeakBytes: i64(47624192), EffectivePeakBytes: i64(268435456), OOMKills: 2, LimitHits: 1694693,
		Window: MemoryWindow{From: "2026-12-11", Until: "2026-12-20"}, Version: ptr("2026.1220.123909")}
}

func TestMemoryLines(t *testing.T) {
	if v, err := MemoryOf(deploymentsYml); err != nil || v != "256m" {
		t.Fatalf("%q %v", v, err)
	}
	got, err := EditMemory(deploymentsYml, "256m", "384m")
	if err != nil || got != strings.Replace(deploymentsYml, "memory: 256m   #", "memory: 384m   #", 1) {
		t.Fatalf("%q %v", got, err)
	}
	if got, err := EditMemory("a: 1\r\nmemory:512m\r\n", "512m", "384m"); err != nil || got != "a: 1\r\nmemory:384m\r\n" {
		t.Fatalf("%q %v", got, err)
	}
	for name, c := range map[string]struct{ content, want string }{
		"none":        {"host: x\n  memory: 256m\n# memory: 256m\n", "no memory: line"},
		"two":         {"memory: 256m\nmemory: 256m\n", "more than one"},
		"another one": {"memory: 512m\n", "declares memory: 512m, not 256m"},
	} {
		if _, err := EditMemory(c.content, "256m", "384m"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := MemoryOf("memory: 1g\nmemory: 2g\n"); err == nil {
		t.Fatal("two lines read as one")
	}
}

// The subject names the application, the limits, the reason, the peak, the
// window and the step, and it is one the publish step admits for this kind
// alone.
func TestMemoryMessage(t *testing.T) {
	d := raise()
	e := MemoryEdit{Path: d.File, Application: d.Application, From: "256m", To: "384m", Reason: d.Reason, Step: "384m", Explanation: d.Explanation,
		PeakBytes: d.PeakBytes, WorkingSetPeakBytes: d.WorkingSetPeakBytes, EffectivePeakBytes: d.EffectivePeakBytes, OOMKills: 2, LimitHits: 1694693,
		Window: d.Window, Version: "2026.1220.123909"}
	msg := MemoryMessage("platform", []MemoryEdit{e})
	subject, body, _ := strings.Cut(msg, "\n\n")
	if subject != "chore(platform): memory limit qits-x 256m -> 384m (RAISE_OOM): peak 256.0 MiB +10% in 2026-12-11..2026-12-20, step 384m" {
		t.Fatal(subject)
	}
	for _, want := range []string{"working set 45.4 MiB", "memory.peak 272.8 MiB", "2 OOM kills, 1694693 limit hits", "version 2026.1220.123909", "OOM-killed at 256m"} {
		if !strings.Contains(body, want) {
			t.Errorf("the body lacks %q: %s", want, body)
		}
	}
	if !subjectRule.MatchString(subject) || !memoryRuleSub.MatchString(subject) || bumpRule.MatchString(subject) {
		t.Fatal("the subject is refused")
	}
	two := MemoryMessage("qits-12", []MemoryEdit{e, {Path: ".config/qits/deployments.private.yml", Application: "qits-x-private", From: "512m",
		To: "384m", Reason: "LOWER", Step: "384m", Window: d.Window}})
	if s, _, _ := strings.Cut(two, "\n"); s != "chore(qits-12): memory limits of 2 applications: qits-x 256m -> 384m (RAISE_OOM), qits-x-private 512m -> 384m (LOWER)" ||
		!memoryRuleSub.MatchString(s) {
		t.Fatal(s)
	}
	if memoryRuleSub.MatchString(Subject(MemoryLimitKind, "qits-12")) {
		t.Fatal("the chore update subject reads as a memory limit")
	}
}

// memoryWorld is a request of the deployable repository qits-x.
func memoryWorld(t *testing.T) (*world, *fakeLimits) {
	w := newWorld(t)
	limits := &fakeLimits{decisions: map[string][]MemoryDecision{}}
	w.s.MemoryLimits = limits
	w.gh.log = []string{"feat(qits-12): y"}
	return w, limits
}

func (w *world) askMemory() {
	w.t.Helper()
	if _, err := w.q.UpsertAutomationAsk(ctx, store.UpsertAutomationAskParams{RequestID: "r", Kind: MemoryLimitKind, AskedBy: "tester", AskedAt: clock}); err != nil {
		w.t.Fatal(err)
	}
}

// The kind applies only to a fold that deploys, of a request asked for it.
func TestMemoryLimitAppliesWhenAsked(t *testing.T) {
	w, limits := memoryWorld(t)
	w.fold(sha1Fold, map[string]string{"README.md": "x"})
	if a := w.row(sha1Fold, MemoryLimitKind); a.State != NotApplicable || *a.Detail != memoryLimitNoDeployments {
		t.Fatalf("%+v", a)
	}
	w.fold(sha2Fold, map[string]string{DeploymentsPath: deploymentsYml})
	if a := w.row(sha2Fold, MemoryLimitKind); a.State != NotApplicable || *a.Detail != MemoryLimitUnasked {
		t.Fatalf("%+v", a)
	}
	if len(limits.asked) != 0 {
		t.Fatal("qits-maintenance read for a request nobody asked")
	}
	w.askMemory()
	const sha3 = "3333333333333333333333333333333333333333"
	limits.decisions["qits-x"] = []MemoryDecision{raise()}
	w.fold(sha3, map[string]string{DeploymentsPath: deploymentsYml})
	w.pass()
	a := w.row(sha3, MemoryLimitKind)
	if a.State != Running || w.run.runs[MemoryLimitKind] != 1 {
		t.Fatalf("%+v %v", a, w.run.runs)
	}
	r, _ := w.q.GetRequest(ctx, "r")
	rules, err := w.s.Rules(ctx, r, a)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules.Edits) != 1 || rules.Edits[0].From != "256m" || rules.Edits[0].To != "384m" || len(rules.Paths) != 1 || rules.Paths[0] != DeploymentsPath ||
		!strings.HasPrefix(rules.Message, "chore(qits-12): memory limit qits-x 256m -> 384m (RAISE_OOM)") {
		t.Fatalf("%+v", rules)
	}
	back, err := rulesFrom(func(k string) string { return rules.Env()[k] })
	if err != nil || len(back.Edits) != 1 || back.Edits[0].Path != DeploymentsPath || back.Message != rules.Message {
		t.Fatalf("%+v %v", back, err)
	}
	// The proof admits the deployment file alone.
	w.pushed(MemoryLimitKind, "cccccccccccccccccccccccccccccccccccccccc", sha3, DeploymentsPath, "README.md")
	commit := "cccccccccccccccccccccccccccccccccccccccc"
	w.run.outcomes[MemoryLimitKind] = Outcome{Done: true, Summary: &Summary{Kind: MemoryLimitKind, Commit: &commit}}
	w.pass()
	if a := w.row(sha3, MemoryLimitKind); a.State != Failed || !strings.Contains(*a.Detail, "README.md, which is outside") {
		t.Fatalf("%+v", a)
	}
}

// What qits-maintenance answers decides the run: no change, a held one, a
// fold that declares the target or another limit is fresh; a value the
// deployer does not read fails it; an unreadable qits-maintenance waits.
func TestMemoryLimitDecisions(t *testing.T) {
	held := raise()
	held.HeldBecause = ptr("the summed limits would pass the budget")
	keep := raise()
	keep.Proposed, keep.Reason = ptr("256m"), "KEEP"
	other := raise()
	other.Repository = "qits-y"
	bad := raise()
	bad.Proposed = ptr("384 m")
	file := raise()
	file.File = "../deployments.yml"
	for name, c := range map[string]struct {
		decisions []MemoryDecision
		yml       string
		err       error
		state     string
		detail    string
	}{
		"keep":          {[]MemoryDecision{keep}, deploymentsYml, nil, Fresh, "qits-maintenance proposes no change"},
		"held":          {[]MemoryDecision{held}, deploymentsYml, nil, Fresh, "qits-x held at 256m (the summed limits would pass the budget)"},
		"another repo":  {[]MemoryDecision{other}, deploymentsYml, nil, Fresh, "proposes no change"},
		"already":       {[]MemoryDecision{raise()}, "memory: 384m\n", nil, Fresh, "qits-x already at 384m"},
		"moved by hand": {[]MemoryDecision{raise()}, "memory: 320m\n", nil, Fresh, "the fold declares 320m, qits-maintenance decided on 256m"},
		"no line":       {[]MemoryDecision{raise()}, "host: x\n", nil, Fresh, "declares no memory: line"},
		"bad value":     {[]MemoryDecision{bad}, deploymentsYml, nil, Failed, "no limit the deployer reads"},
		"bad file":      {[]MemoryDecision{file}, deploymentsYml, nil, Failed, "no deployment file"},
		"down":          {nil, deploymentsYml, errors.New("503"), Requested, "owed a run"},
	} {
		t.Run(name, func(t *testing.T) {
			w, limits := memoryWorld(t)
			limits.decisions["qits-x"], limits.err = c.decisions, c.err
			w.askMemory()
			w.fold(sha1Fold, map[string]string{DeploymentsPath: c.yml})
			w.pass()
			a := w.row(sha1Fold, MemoryLimitKind)
			if a.State != c.state || !strings.Contains(*a.Detail, c.detail) || w.run.runs[MemoryLimitKind] != 0 {
				t.Fatalf("%s %q %v", a.State, *a.Detail, w.run.runs)
			}
		})
	}
}

// The publish step sets the one memory: line from the fold's blob, keeps
// the rest, and commits under the service's message.
func TestTheMemoryLimitEdit(t *testing.T) {
	msg := "chore(qits-12): memory limit qits-x 256m -> 384m (RAISE_OOM): peak 256.0 MiB +10% in 2026-12-11..2026-12-20, step 384m\n\n- body\n"
	f := newFixture(t, MemoryLimitKind, []string{DeploymentsPath}, DeploymentsPath, deploymentsYml)
	f.env[EnvMessage] = msg
	f.refused(2, "names no edit")
	f.env[EnvEdits] = DeploymentsPath + " 256m 384m"
	if code := f.publish(); code != 0 {
		t.Fatalf("%d %s", code, f.stderr.String())
	}
	commit := f.pushed(MemoryLimitKind, DeploymentsPath)
	if got := f.server("show", commit+":"+DeploymentsPath); got+"\n" != strings.Replace(deploymentsYml, "256m", "384m", 1) {
		t.Fatalf("%q", got)
	}
	if got := f.server("log", "-1", "--format=%B", commit); got != strings.TrimRight(msg, "\n") {
		t.Fatalf("%q", got)
	}

	// Another limit at the fold than the edit's, or a worktree changed by
	// anyone, is refused.
	g := newFixture(t, MemoryLimitKind, []string{DeploymentsPath}, DeploymentsPath, "memory: 512m\n")
	g.env[EnvMessage], g.env[EnvEdits] = msg, DeploymentsPath+" 256m 384m"
	g.refused(1, "declares memory: 512m, not 256m")
	h := newFixture(t, MemoryLimitKind, []string{DeploymentsPath}, DeploymentsPath, deploymentsYml)
	h.env[EnvMessage], h.env[EnvEdits] = msg, DeploymentsPath+" 256m 384m"
	h.write(h.wt, DeploymentsPath, "memory: 2g\n")
	h.refused(1, "runs no step, yet the worktree changed")

	// The environment holds the kind to deployment files and limits, and to
	// its own subject.
	for _, c := range []struct{ edits, message, want string }{
		{"README.md 256m 384m", msg, "no `<deployment file> <from> <to>` line"},
		{DeploymentsPath + " 256m 384 m", msg, "no `<deployment file> <from> <to>` line"},
		{DeploymentsPath + " 256m 384m", "chore(qits-12): update memory limit\n", "no commit message the publish step writes for memory-limit"},
	} {
		k := newFixture(t, MemoryLimitKind, []string{DeploymentsPath}, DeploymentsPath, deploymentsYml)
		k.env[EnvMessage], k.env[EnvEdits] = c.message, c.edits
		k.refused(2, c.want)
	}
	e := newFixture(t, "entity-diagram", []string{"docs/database/**"})
	e.env[EnvEdits] = DeploymentsPath + " 256m 384m"
	e.refused(2, "no `<deployment file> <from> <to>` line of memory-limit")
	m := newFixture(t, "entity-diagram", []string{"docs/database/**"})
	m.env[EnvMessage] = msg
	m.refused(2, "no commit message the publish step writes for entity-diagram")
}
