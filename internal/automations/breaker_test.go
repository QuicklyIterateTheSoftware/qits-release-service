package automations

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/store"
)

const (
	golib     = "qits.wohlben.eu/qits-integrations-golib"
	goPact    = "pacts/qits-onboarding_qits-idp.json"
	exposed   = "docs/entities.json"
	goRelease = "archetype: go-service\ncontracts:\n  entities: docs/entities.json\n  pacts:\n    qits-idp-service: {}\n"
)

// onboarding was a Go service that pinned golib at version (retired, qits-5483): the bump, pacts-go
// and entity-exposure applied.
func onboarding(version string) map[string]string {
	return map[string]string{
		"go.mod":                   "module qits.wohlben.eu/qits-onboarding-goservice\n\ngo 1.26\n\nrequire " + golib + " " + version + "\n",
		"go.sum":                   "",
		goPact:                     "{}",
		exposed:                    "{}",
		".config/qits/release.yml": goRelease,
	}
}

func golibTo(version string) Change {
	return chg(EcoGo, "go.mod", golib, "v0.20261222.105723", version, "")
}

// foldAt is the i-th fold's sha.
func foldAt(i int) string { return fmt.Sprintf("%040x", 0xf0000+i) }

// qonbs-rr-17 (qits-4721): qits-integrations-golib released .112237 while
// the bump to .110600 ran, so the ask was newer by the time that bump's
// commit (0e54fa4) was folded. The bump to .112237 (b101fee) and the pacts
// that follow it (a5725fe) came next, folded while the entity exposure still
// ran. The three folds were decided under one list and the breaker failed
// Entity exposure, which had changed nothing. They are two releases and what
// followed the second.
func TestTwoReleasesWhileFoldingConverge(t *testing.T) {
	const v1, v2, v3 = "v0.20261222.105723", "v0.20261222.110600", "v0.20261222.112237"
	w := bumpWorld(t, onboarding(v1), golibTo(v2))
	w.pass()
	if got := w.states(sha1Fold); got["dependency-bump"] != Running || got["pacts-go"] != Waiting || got["entity-exposure"] != Waiting {
		t.Fatalf("%v", got)
	}
	first, second, third := "0e54fa4"+strings.Repeat("0", 33), "b101fee"+strings.Repeat("0", 33), "a5725fe"+strings.Repeat("0", 33)

	// .112237 is asked for while the bump to .110600 runs.
	w.ask(golibTo(v3))
	w.commits("dependency-bump", sha1Fold, first, "go.mod", "go.sum")
	w.foldOutput(sha1Fold, "dependency-bump", first, onboarding(v2), "go.mod", "go.sum")
	if got := w.states(first); got["dependency-bump"] != Running || got["pacts-go"] != Waiting || got["entity-exposure"] != Waiting {
		t.Fatalf("0e54fa4: %v", got)
	}
	w.commits("dependency-bump", first, second, "go.mod", "go.sum")
	w.foldOutput(first, "dependency-bump", second, onboarding(v3), "go.mod", "go.sum")
	if got := w.states(second); got["dependency-bump"] != Fresh || got["pacts-go"] != Running || got["entity-exposure"] != Running {
		t.Fatalf("b101fee: %v", got)
	}
	w.commits("pacts-go", second, third, goPact)
	w.foldOutput(second, "pacts-go", third, onboarding(v3), goPact)

	// Every fold was decided under the newer list, as it was there.
	for _, sha := range []string{first, second, third} {
		f, err := w.q.GetAutomationFold(ctx, store.GetAutomationFoldParams{RequestID: "r", Sha: sha})
		if err != nil || !f.AutomationOnly || !strings.Contains(string(f.Ask), v3) {
			t.Fatalf("%s: %+v %s %v", short(sha), f, f.Ask, err)
		}
	}
	got := w.states(third)
	if got["dependency-bump"] != Fresh || got["pacts-go"] != Fresh || got["entity-exposure"] != Running {
		t.Fatalf("a5725fe: %v: %s", got, *w.row(third, "entity-exposure").Detail)
	}
}

// The newer ask can also land once the bump committed, while its commit is
// being folded: its row is owed again with the newer list and loses its
// result, and the fold still takes in the older list's commit. That commit
// is not read as the newer list's, whose own starts the count.
func TestAnAskWhileTheCommitIsFoldedConverges(t *testing.T) {
	const v2, v3 = "v0.20261222.110600", "v0.20261222.112237"
	w := bumpWorld(t, onboarding("v0.20261222.105723"), golibTo(v2))
	w.pass()
	w.commits("dependency-bump", sha1Fold, foldAt(1), "go.mod", "go.sum")
	w.reask(sha1Fold, golibTo(v3))
	sha := foldAt(1)
	if err := w.q.SetAutomationFolded(ctx, store.SetAutomationFoldedParams{ID: w.row(sha1Fold, "dependency-bump").ID, FoldedSha: &sha, UpdatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	w.fold(sha, onboarding(v2), "go.mod", "go.sum")
	w.commits("dependency-bump", foldAt(1), foldAt(2), "go.mod", "go.sum")
	w.foldOutput(foldAt(1), "dependency-bump", foldAt(2), onboarding(v3), "go.mod", "go.sum")
	w.commits("pacts-go", foldAt(2), foldAt(3), goPact)
	w.foldOutput(foldAt(2), "pacts-go", foldAt(3), onboarding(v3), goPact)
	if got := w.states(foldAt(3)); got["pacts-go"] != Fresh || got["entity-exposure"] != Running {
		t.Fatalf("%v: %s", got, *w.row(foldAt(3), "entity-exposure").Detail)
	}
}

// The commits after a bump to a new release are its consequence only so
// long: pacts that keep changing under it still stop at the third commit
// that has the same inputs, and the kind that wrote nothing says who did.
func TestACircleAfterABumpNamesWhatChanged(t *testing.T) {
	w := bumpWorld(t, onboarding("v0.20261222.105723"), golibTo("v0.20261222.110600"))
	w.pass()
	files := onboarding("v0.20261222.110600")
	w.foldOutput(sha1Fold, "dependency-bump", foldAt(1), files, "go.mod", "go.sum")
	w.foldOutput(foldAt(1), "pacts-go", foldAt(2), files, goPact)
	if got := w.states(foldAt(2)); got["pacts-go"] == Failed || got["entity-exposure"] == Failed {
		t.Fatalf("the second commit: %v", got)
	}
	w.foldOutput(foldAt(2), "pacts-go", foldAt(3), files, goPact)
	got := w.states(foldAt(3))
	if got["pacts-go"] != Failed || got["entity-exposure"] != Failed {
		t.Fatalf("the third commit: %v", got)
	}
	why := "not converging after 3 commits from the same inputs: Pacts (go) changed " + goPact + " (2 times), Dependency bump changed go.mod and go.sum"
	if d := *w.row(foldAt(3), "pacts-go").Detail; d != why {
		t.Fatal(d)
	}
	if d := *w.row(foldAt(3), "entity-exposure").Detail; d != why+"; Entity exposure itself changed nothing" {
		t.Fatal(d)
	}
}

// qprgs-rr-142 (qits-4976): the bump, the entity diagram and the entity exposure
// each committed once. That is no circle, so the pacts still get their run. The
// first kind that commits again makes it one.
func TestKindsThatEachCommitOnceConverge(t *testing.T) {
	before := onboarding("v0.20261222.105723")
	before["docs/database/onboarding.md"] = diagramMarker + " -->"
	w := bumpWorld(t, before, golibTo("v0.20261222.110600"))
	w.pass()
	files := onboarding("v0.20261222.110600")
	files["docs/database/onboarding.md"] = diagramMarker + " -->"
	w.foldOutput(sha1Fold, "dependency-bump", foldAt(1), files, "go.mod", "go.sum")
	w.foldOutput(foldAt(1), "entity-diagram", foldAt(2), files, "docs/database/onboarding.md")
	w.foldOutput(foldAt(2), "entity-exposure", foldAt(3), files, exposed)
	if got := w.states(foldAt(3)); got["pacts-go"] == Failed || got["entity-exposure"] == Failed {
		t.Fatalf("%v: %s", got, *w.row(foldAt(3), "pacts-go").Detail)
	}
	w.foldOutput(foldAt(3), "entity-exposure", foldAt(4), files, exposed)
	if got := w.states(foldAt(4)); got["pacts-go"] != Failed {
		t.Fatalf("a circle goes on: %v", got)
	}
}

// A library bump whose generator writes other code (qits-4859): openapigen waits
// for the bump, runs on its fold and carries once its commit is folded. The
// pacts read the generated code, so they run once more, and that is no circle.
func TestALibraryBumpGeneratesTheAPIAgain(t *testing.T) {
	const generated = "internal/apigen/openapi.gen.go"
	with := func(version string) map[string]string {
		files := onboarding(version)
		files[generated], files["docs/openapi.yml"] = "", ""
		return files
	}
	w := bumpWorld(t, with("v0.20261222.105723"), golibTo("v0.20261222.110600"))
	w.pass()
	if got := w.states(sha1Fold); got["dependency-bump"] != Running || got["openapigen"] != Waiting {
		t.Fatalf("%v", got)
	}
	files := with("v0.20261222.110600")
	w.commits("dependency-bump", sha1Fold, foldAt(1), "go.mod", "go.sum")
	w.foldOutput(sha1Fold, "dependency-bump", foldAt(1), files, "go.mod", "go.sum")
	if got := w.states(foldAt(1)); got["openapigen"] != Running || got["pacts-go"] != Running {
		t.Fatalf("the bump's fold: %v", got)
	}
	w.commits("pacts-go", foldAt(1), foldAt(2), goPact)
	w.foldOutput(foldAt(1), "pacts-go", foldAt(2), files, goPact)
	w.commits("openapigen", foldAt(2), foldAt(3), generated)
	w.foldOutput(foldAt(2), "openapigen", foldAt(3), files, generated)
	if got := w.states(foldAt(3)); got["openapigen"] != Fresh || got["pacts-go"] != Running || got["entity-exposure"] != Running {
		t.Fatalf("the generated code's fold: %v: %s", got, *w.row(foldAt(3), "pacts-go").Detail)
	}
}

// A bump that flips between two versions, or goes back to an older one, is
// a circle and no new release, although every ask is another list.
func TestAFlippingBumpTripsTheBreaker(t *testing.T) {
	const a, b = "2026.1214.110000", "2026.1214.120000"
	// The commits are to .100000, a (new), b (new), a, b: b's, the flip back
	// and the flip again are three commits from one input.
	got := bumpFolds(t, a, b, a, b, a)
	if !slices.Equal(got, []string{Running, Running, Running, Running, Failed}) {
		t.Fatal(got)
	}
	// The commits are to .100000, then older ones.
	got = bumpFolds(t, "2026.1214.090000", "2026.1214.080000", "2026.1214.070000")
	if !slices.Equal(got, []string{Running, Running, Failed}) {
		t.Fatal(got)
	}
}

// An ask that was there already does not hold the breaker back when its
// bump had nothing to commit: only a release no fold was decided under yet
// does.
func TestAnAskWithoutACommitHoldsTheBreakerOnce(t *testing.T) {
	got := bumpFolds(t, "", "", "2026.1214.110000")
	if !slices.Equal(got, []string{Running, Running, Running}) {
		t.Fatal(got)
	}
	w := bumpWorld(t, map[string]string{"Dockerfile": olderArg, "tapes/prepare.sh": ""}, releaseArg("2026.1214.100000"))
	w.pass()
	files := w.gh.files[sha1Fold]
	prev := sha1Fold
	for i := range 4 {
		if i == 2 {
			w.ask(releaseArg("2026.1214.110000"))
		}
		w.foldOutput(prev, "cli-tapes", foldAt(i), files, "tapes/golden/a.txt")
		prev = foldAt(i)
		if state := w.states(prev)["dependency-bump"]; (state == Failed) != (i == 3) {
			t.Fatalf("commit %d: %s", i+1, state)
		}
	}
}

// Releases that keep coming do not keep a request folding for ever: the
// fifteenth automation commit in a row stops it, and says why.
func TestEndlessReleasesStop(t *testing.T) {
	files := map[string]string{"Dockerfile": olderArg}
	w := bumpWorld(t, files, releaseArg("2026.1214.100000"))
	w.pass()
	prev := sha1Fold
	for i := 1; i <= upstreamBreaker; i++ {
		w.ask(releaseArg(fmt.Sprintf("2026.1214.%d", 100000+i)))
		w.foldOutput(prev, "dependency-bump", foldAt(i), files, "Dockerfile")
		prev = foldAt(i)
		if state := w.row(prev, "dependency-bump").State; (state == Failed) != (i == upstreamBreaker) {
			t.Fatalf("commit %d: %s", i, state)
		}
	}
	if d := *w.row(prev, "dependency-bump").Detail; d != "stopped after 15 automation commits in a row: upstreams keep releasing while this request folds "+
		"(last: qits/qits-release 2026.1214.100014); run it again once they are quiet" {
		t.Fatal(d)
	}
	// A source that moves starts both counts again.
	w.fold(foldAt(20), files, "src/A.java")
	if state := w.row(foldAt(20), "dependency-bump").State; state != Running {
		t.Fatal(state)
	}
}

func TestTargets(t *testing.T) {
	list := func(changes ...Change) []byte {
		raw, _ := json.Marshal(changes)
		return raw
	}
	seen := targets{}
	npm := func(to string) Change { return chg(EcoNpm, "package.json", "@qits/ui", "", to, "") }
	for i, c := range []struct {
		list []byte
		want string
	}{
		{nil, ""},
		{[]byte(`{"a":1}`), ""},
		{list(npm("1.9.0")), "@qits/ui 1.9.0"},
		{list(npm("1.9.0")), ""},
		{list(npm("1.10.0")), "@qits/ui 1.10.0"},
		{list(npm("1.9.5")), ""},
		// A dependency that joins the list is new, one that leaves it is not.
		{list(npm("1.10.0"), golibTo("2026.1222.110600")), golib + " v0.20261222.110600"},
		{list(golibTo("v0.20261222.110600")), ""},
		// A version that does not compare is new once.
		{list(npm("2.0.0-rc.1")), "@qits/ui 2.0.0-rc.1"},
		{list(npm("2.0.0-rc.1")), ""},
	} {
		if got := strings.Join(seen.add(c.list), ","); got != c.want {
			t.Errorf("%d: %q, want %q", i, got, c.want)
		}
	}
}

// A detail stays short: two paths, each cut at its start.
func TestSome(t *testing.T) {
	long := "a/" + strings.Repeat("é", 80)
	for want, names := range map[string][]string{
		"a":                           {"a"},
		"a and b":                     {"a", "b"},
		"a, b and 2 more":             {"a", "b", "c", "d"},
		"…" + strings.Repeat("é", 59): {long},
	} {
		if got := some(names); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}
