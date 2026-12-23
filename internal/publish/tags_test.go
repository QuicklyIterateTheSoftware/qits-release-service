package publish

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// goldenRelease is the release ver of a repository whose golden masters,
// the same at every release, are published for all three ecosystems, staged;
// tags are the release tags its publish step is told.
func goldenRelease(t *testing.T, ver, goVer string, tags ...string) *fixture {
	t.Helper()
	vol := t.TempDir()
	wt := filepath.Join(vol, "rel", ver)
	write(t, filepath.Join(wt, "golden-masters/api/item.json"), `{"id":"1"}`)
	releaseYML := "contracts:\n  application: qits-x\n  golden-masters: { from: golden-masters/, packages: [maven, npm, go] }\n"
	m, blocked, err := DeclareWithRepo([]byte(releaseYML), []string{"golden-masters/api/item.json"}, "qits-x-goservice", ver, goVer, domain)
	if err != nil || len(blocked) != 0 || len(m.Artifacts) != 3 {
		t.Fatalf("%+v %+v %v", m, blocked, err)
	}
	if err := Bind(&m, func(p string) ([]byte, error) { return os.ReadFile(filepath.Join(wt, p)) }, nil); err != nil {
		t.Fatal(err)
	}
	m.Tags = tags
	raw, _ := json.Marshal(m)
	f := &fixture{vol: vol, wt: wt, m: m, env: map[string]string{EnvManifest: string(raw), "QITS_WORKTREE": wt,
		"QITS_DOMAIN": domain, "QITS_TOKEN": "step-token"}}
	f.stage(t)
	return f
}

// publishes runs f's publish step and holds every package to outcome, at
// f's own version, and an unchanged one to the release version since.
func (f *fixture) publishes(t *testing.T, s *store, outcome, since, goSince string) string {
	t.Helper()
	code, out, errs := f.publishNow(t)
	sum, ok := ParseSummary(out)
	if code != 0 || !ok || len(sum.Artifacts) < 3 {
		t.Fatalf("exit %d: %s\n%s", code, out, errs)
	}
	for _, p := range sum.Artifacts[:3] {
		v, from := f.m.Version, since
		if p.Type == TypeGo {
			v, from = f.m.GoVersion, goSince
		} else if p.Outcome == OutcomePublished {
			// The store records what this repository released.
			s.origins[p.Type+"/"+p.Name+"/-/"+v] = f.m.Repository
		}
		if p.Outcome != outcome || p.Version != v || p.Since != from {
			t.Fatalf("want %s %s since %q, got %+v\n%s", outcome, v, from, p, errs)
		}
	}
	return errs
}

// A package is unchanged only since a version whose release tag stands
// (qits-4831). Tags nothing keeps are collected, and the version has no
// source then: the package is published again, every ecosystem at the
// release's one version. The release after that finds that version's tag, so
// an unchanged package is published once and not at every release.
func TestUnchangedOnlySinceAVersionWithItsTag(t *testing.T) {
	const (
		first, goFirst   = "2026.1201.95021", "v0.20261201.95021"
		second, goSecond = "2026.1212.95021", "v0.20261212.95021"
		third, goThird   = "2026.1213.95021", "v0.20261213.95021"
	)
	s, _ := newStore(t)
	s.origins = map[string]string{}
	goldenRelease(t, first, goFirst, first).publishes(t, s, OutcomePublished, "", "")

	// The tag stands: unchanged.
	goldenRelease(t, second, goSecond, first, second).publishes(t, s, OutcomeUnchanged, first, goFirst)

	// It is gone: published, and a rerun finds its own version.
	f := goldenRelease(t, second, goSecond, second)
	if errs := f.publishes(t, s, OutcomePublished, "", ""); strings.Count(errs, "its release tag is not in this release's repository any more; publishing") != 3 {
		t.Fatal(errs)
	}
	f.publishes(t, s, OutcomePresent, "", "")

	// The next release: unchanged since the version published again.
	goldenRelease(t, third, goThird, second, third).publishes(t, s, OutcomeUnchanged, second, goSecond)
}

// A Go module whose newest version another repository released has no tag
// here, and the store records no origin to ask: it is published once more,
// and is this repository's own from then on, as Maven's and npm's are.
func TestAGoModuleTakenOverIsPublishedOnce(t *testing.T) {
	s, _ := newStore(t)
	s.origins = map[string]string{}
	old := goldenRelease(t, "2026.1201.1", "v0.20261201.1", "2026.1201.1")
	old.m.Repository = "qits-x-service"
	old.publishes(t, s, OutcomePublished, "", "")
	goldenRelease(t, "2026.1212.1", "v0.20261212.1", "2026.1212.1").publishes(t, s, OutcomePublished, "", "")
	goldenRelease(t, "2026.1213.1", "v0.20261213.1", "2026.1212.1", "2026.1213.1").publishes(t, s, OutcomeUnchanged, "2026.1212.1", "v0.20261212.1")
}

// A service from before qits-4831 tells no tags: the step says so and
// decides without them.
func TestAStepToldNoTagsSaysSo(t *testing.T) {
	s, _ := newStore(t)
	s.origins = map[string]string{}
	goldenRelease(t, "2026.1201.1", "v0.20261201.1").publishes(t, s, OutcomePublished, "", "")
	if errs := goldenRelease(t, "2026.1212.1", "v0.20261212.1").publishes(t, s, OutcomeUnchanged, "2026.1201.1", "v0.20261201.1"); !strings.Contains(errs, "was told no release tags") {
		t.Fatal(errs)
	}
}
