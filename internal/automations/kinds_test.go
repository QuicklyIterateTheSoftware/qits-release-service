package automations

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// Each kind runs its own script with its memory and no token, then the
// platform's publish step at 0 MB; the estate pins have no run step.
func TestStepsOfEachKind(t *testing.T) {
	for _, k := range Kinds {
		steps := Steps(k, "tools:1")
		publish := steps[len(steps)-1]
		if publish.Name != PublishStep(k.Name) || publish.Image != "tools:1" || publish.MemoryMB != 0 ||
			!strings.Contains(publish.Script, PublishCommand) || publish.Phase != dsl.Automation {
			t.Errorf("%s: %+v", k.Name, publish)
		}
		if kind, pub := KindOfStep(publish.Name); kind != k.Name || !pub {
			t.Errorf("%s: %s %v", k.Name, kind, pub)
		}
		if k.Script == "" {
			if len(steps) != 1 {
				t.Errorf("%s: %d steps", k.Name, len(steps))
			}
			continue
		}
		run := steps[0]
		if len(steps) != 2 || run.Name != RunStep(k.Name) || run.MemoryMB != k.MemoryMB || run.MemoryMB == 0 || run.Script != k.Script || run.Image != dsl.DefaultImage || run.User == "" {
			t.Errorf("%s: %+v", k.Name, run)
		}
		if kind, pub := KindOfStep(run.Name); kind != k.Name || pub {
			t.Errorf("%s: %s %v", k.Name, kind, pub)
		}
	}
	if _, ok := KindOf("nope"); ok {
		t.Fatal("an unknown kind")
	}
	npm, ok := KindOf("golden-recordings-npm")
	if !ok || npm.MemoryMB < 5000 {
		t.Fatalf("golden-recordings-npm memory %d MB, want >= 5000 MB", npm.MemoryMB)
	}
	for _, name := range []string{"golden-recordings-maven", "golden-recordings-npm"} {
		k, ok := KindOf(name)
		if !ok || !strings.Contains(k.Script, "checkout -- ':!pacts/*.json'") {
			t.Errorf("%s script must restore tracked files outside pacts/*.json", name)
		}
	}
}

// The entity map's path: release.yml's, when it is a plain, safe path.
func TestEntitiesPath(t *testing.T) {
	for in, want := range map[string]string{
		"contracts:\n  entities: docs/e.json\n": "docs/e.json",
		"contracts:\n  entities: ../e.json\n":   "",
		"contracts:\n  entities: {path: a}\n":   "",
		"contracts: [":                          "",
		"archetype: go-service\n":               "",
	} {
		if got := EntitiesPath([]byte(in)); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// Run passes until its context ends.
func TestRunPassesUntilCancelled(t *testing.T) {
	w := newWorld(t)
	w.gh.files[sha1Fold] = map[string]string{"tapes/prepare.sh": ""}
	sha := sha1Fold
	if err := w.q.UpdateRequest(ctx, updateTo(sha)); err != nil {
		t.Fatal(err)
	}
	c, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { w.s.Run(c, 10*time.Millisecond); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(w.states(sha1Fold)) != len(Kinds) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if len(w.states(sha1Fold)) != len(Kinds) {
		t.Fatal("never decided")
	}
}
