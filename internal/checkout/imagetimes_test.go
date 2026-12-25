package checkout_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// qits-5243: rewrite-timestamp: false of release.yml reaches the push build of
// its image, and no check, no export and no other image of the release.
func TestRewriteTimestampReachesThePushOfItsImageAlone(t *testing.T) {
	f := newFixture(t)
	r, rel := f.declaredRelease("artifacts:\n" +
		"  - { type: docker, name: qits/x, sbom: out/sbom.json, build: { rewrite-timestamp: false, check: [check], sbom-target: sbom } }\n" +
		"  - { type: docker, name: qits/y, build: { rewrite-timestamp: true } }\n" +
		"  - { type: docker, name: qits/z }\n")
	b := &routedImages{}
	f.s.Builds = b
	if out, err := f.s.Publish(f.ctx, r, rel, release.Plan{}); err != nil || out.State != requests.PhasePassed {
		t.Fatalf("%+v %v", out, err)
	}
	if got := b.keys(); !slices.Equal(got, []string{"qits/x check check", "qits/x", "qits/x export out", "qits/y", "qits/z"}) {
		t.Fatal(got)
	}
	for _, ib := range b.builds {
		if want := buildKey(ib) == "qits/x"; ib.KeepTimestamps != want {
			t.Errorf("%s: KeepTimestamps %v, want %v", buildKey(ib), ib.KeepTimestamps, want)
		}
	}
}

// qits-5243: an image that keeps its times keeps them in the run again with
// more memory too: neither run's buildctl rewrites, both have the epoch.
func TestAnImageThatKeepsItsTimesKeepsThemWithMoreMemory(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	dir := fakeBuilder(t, tgt, false, 0)
	cg := fakeCgroup(t)
	tgt.Env = append(tgt.Env, "QITS_MEMORY_CGROUP="+cg, "QITS_MEMORY_PROC="+t.TempDir())
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	b := ownImage(f, r)
	b.KeepTimestamps = true
	b.MemoryMB, b.DeclaredMB = 1408, checkout.NativeImageBuildMB
	if err := os.WriteFile(filepath.Join(dir, "oom-once"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	builtBy(t, f, ownBuilds(f), b)
	args := builds(t, dir, "args")
	if len(args) != 2 {
		t.Fatalf("%d builds, want one out of memory and one after it", len(args))
	}
	for _, a := range args {
		if strings.Contains(a, "rewrite-timestamp") || !strings.Contains(a, checkout.ImageLayout(ownerRefOf(t, f))+",tar=false\n") ||
			!strings.Contains(a, "build-arg:SOURCE_DATE_EPOCH=0\n") {
			t.Fatalf("buildctl was given\n%s", a)
		}
	}
}

// qits-5243: on the node's shared builder the build is asked with nothing
// new, which an older qits-system or runner could refuse.
func TestTheSharedBuilderIsAskedNothingNew(t *testing.T) {
	f := newFixture(t)
	tgt := ownPipeline(t, f)
	fakeBuilder(t, tgt, true, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	b := ownImage(f, r)
	b.KeepTimestamps = true
	sb := ownBuilds(f)
	f.until("the build takes the shared builder", func() bool {
		if st, err := sb.Build(f.ctx, b); err != nil || st.State != checkout.ImageBuilding {
			t.Fatalf("%+v %v", st, err)
		}
		return len(f.imageLeases()) == 1
	})
	l := f.imageLeases()[0]
	if len(l.Env) != 1 || l.Env[checkout.RegistryAuthEnv] == "" || !l.ImageBuild.Push {
		t.Fatalf("the lease carries %d variables, want the registry auth alone, and pushes: %v", len(l.Env), l.ImageBuild.Push)
	}
}
