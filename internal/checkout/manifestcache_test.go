package checkout_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// countedGithost is the fixture's githost that counts the files read, by
// path, and can refuse the files under one prefix.
type countedGithost struct {
	*gitGithost
	mu     sync.Mutex
	reads  map[string]int
	refuse string
}

func (g *countedGithost) File(ctx context.Context, repoID, rev, path string) (string, error) {
	g.mu.Lock()
	if g.reads == nil {
		g.reads = map[string]int{}
	}
	g.reads[path]++
	refused := g.refuse != "" && strings.HasPrefix(path, g.refuse)
	g.mu.Unlock()
	if refused {
		return "", errors.New("githost: connection refused")
	}
	return g.gitGithost.File(ctx, repoID, rev, path)
}

// count is how often path was read; a path ending in "/" counts every file
// under it.
func (g *countedGithost) count(path string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for p, c := range g.reads {
		if p == path || strings.HasSuffix(path, "/") && strings.HasPrefix(p, path) {
			n += c
		}
	}
	return n
}

func (g *countedGithost) reset(refuse string) {
	g.mu.Lock()
	g.reads, g.refuse = nil, refuse
	g.mu.Unlock()
}

// qits-4216: the publish step held for its images reads only what the
// release declares, never a file the manifest binds, however many passes
// run. Before, every pass bound the whole manifest: every golden master of
// a large service, read again about every second.
func TestAHeldPublishStepBindsNothing(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	id := f.untilImageLease(r, rel, "")
	f.sys.set(id, system.Running, nil, false)
	f.assertHeld(r)

	g := &countedGithost{gitGithost: f.gh}
	f.s.Githost = g
	checkout.ForgetManifests(f.s)
	for range 3 {
		f.pass()
	}
	f.assertHeld(r)
	if st := f.publishStep(r); !strings.Contains(*st.Detail, "the image qits/x is building") {
		t.Fatalf("%+v", st)
	}
	if g.count(".config/qits/release.yml") == 0 {
		t.Fatal("the passes did not read the release's declaration: the wait did not run")
	}
	if n := g.count("golib/"); n != 0 {
		t.Fatalf("the held publish step read %d file(s) the manifest binds: %v", n, g.reads)
	}
}

// qits-4216: a release commit's manifest is bound once and kept, as its
// files never change; a bind that fails is not kept, so the next one reads
// again.
func TestAReleaseManifestIsBoundOnce(t *testing.T) {
	f := newFixture(t)
	r, rel := imageAndPackageRelease(t, f)
	g := &countedGithost{gitGithost: f.gh}
	f.s.Githost = g

	g.reset("golib/")
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil || out.State != requests.PhasePending || !strings.Contains(out.Detail, "golib/") {
		t.Fatalf("a failed bind waits for the githost: %+v %v", out, err)
	}

	g.reset("")
	for range 3 {
		if out, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil || out.State == requests.PhaseFailed {
			t.Fatalf("%+v %v\n%s", out, err, f.describe())
		}
	}
	// One bind reads each of the module's two files once.
	if n := g.count("golib/"); n != 2 {
		t.Fatalf("three publishes after a failed bind read the bound files %d times, not once each: %v", n, g.reads)
	}

	// Another version of the same commit is bound anew.
	g.reset("")
	other := rel
	other.Version = "2026.1208.2"
	if _, _, _, err := checkout.Manifest(f.s, f.ctx, r, other); err != nil {
		t.Fatal(err)
	}
	if n := g.count("golib/"); n != 2 {
		t.Fatalf("another version read the bound files %d times: %v", n, g.reads)
	}
}
