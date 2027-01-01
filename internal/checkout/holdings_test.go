package checkout_test

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// everyKind is a release.yml that names every kind of artifact a release
// publishes: images, packages with and without if-changed, docs, a daemon,
// an APK, golden masters, pacts and the contract docs.
const everyKind = `artifacts:
  - { type: docker, name: qits/x }
  - { type: maven, name: "eu.wohlben.qits:x", path: javalib, sbom: target/bom.json, publish: always }
  - { type: npm, name: "@qits/x", path: jslib, sbom: dist/bom.json, publish: always }
  - { type: go, name: qits-x, path: golib, sbom: golib/bom.json, publish: always }
  - { type: go, name: qits-y, path: golib2 }
  - { type: daemon, name: x-daemon, path: target/x, sbom: target/sbom.json }
  - { type: docs, name: "@guides/x", path: docs/guides }
  - { type: apk, name: x-app, path: app/x.apk }
contracts:
  application: qits-x
  golden-masters: { from: golden-masters, packages: [go] }
  entities: docs/entities.json
  pacts:
    qits-idp-service: { packages: [go] }
`

// everyItem are the items of everyKind that every release of it publishes.
var everyItem = []string{
	"docker qits/x " + relVersion,
	"maven eu.wohlben.qits:x " + relVersion, "the SBOM of maven eu.wohlben.qits:x " + relVersion,
	"npm @qits/x " + relVersion, "the SBOM of npm @qits/x " + relVersion,
	"go qits.example.org/qits-x " + relGo, "the SBOM of go qits-x " + relVersion,
	"daemon x-daemon " + relVersion, "the SBOM of daemon x-daemon " + relVersion,
	"docs @guides/x " + relVersion, "apk x-app " + relVersion,
	"docs @contracts/qits-x " + relVersion,
}

// unreadPublish is a release of everyKind whose publish step exited 0 and
// whose log qits-system does not answer, its patience for the log gone.
func unreadPublish(t *testing.T) (f *fixture, c *clock, r store.ReleaseRequest, rel store.ReleaseRelease) {
	t.Helper()
	f = newFixture(t)
	c = f.clock()
	f.s.Builds = &fakeImages{state: checkout.ImageState{State: checkout.ImageBuilt, Digest: fakeDigest}}
	r, rel = releaseOf(f, dsl.PublishArtifactsStep, func(r store.ReleaseRequest) string {
		for p, text := range map[string]string{
			".config/qits/release.yml":           everyKind,
			"docker/Dockerfile":                  "FROM scratch\n",
			"javalib/pom.xml":                    "<project><modelVersion>4.0.0</modelVersion><groupId>eu.wohlben.qits</groupId><artifactId>x</artifactId><version>1</version></project>",
			"golib/go.mod":                       "module qits.example.org/qits-x\n\ngo 1.27\n",
			"golib2/go.mod":                      "module qits.example.org/qits-y\n\ngo 1.27\n",
			"docs/guides/index.md":               "# x\n",
			"docs/entities.json":                 "{}",
			"golden-masters/a.json":              "{}",
			"pacts/qits-x_qits-idp-service.json": "{}",
		} {
			f.repo.Commit(r.FoldBranch, p, text)
		}
		return f.fold(r, requests.Released, map[string]string{"golib/x.go": "package x\n"})
	})
	f.sys.logErr = targetGone
	f.exit(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep, 0, false)
	return f, c, r, rel
}

// publishRun is the newest run of the release's publish step.
func (f *fixture) publishRun(r store.ReleaseRequest) store.ReleaseStepRun {
	f.t.Helper()
	return f.run(f.step(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep))
}

func (f *fixture) publishState(r store.ReleaseRequest, rel store.ReleaseRelease) requests.PublishOutcome {
	f.t.Helper()
	out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

// qits-5285: a publish step that exited 0 and whose log never comes back
// passes because the registry holds every artifact of the release, and what
// it holds is announced: an if-changed package at this version too, and not
// one that is unchanged.
func TestAnUnreadPublishPassesWhenTheRegistryHoldsTheRelease(t *testing.T) {
	f, c, r, rel := unreadPublish(t)
	f.held.lacks(nil, "go qits.example.org/qits-y "+relGo)
	c.add(11 * time.Minute)
	f.pass()
	s := f.publishRun(r)
	if s.State != apigen.ReleaseStepStateSucceeded.String() || !strings.HasPrefix(text(s.Detail), checkout.HeldNote) || !strings.Contains(text(s.Detail), "TARGET_UNAVAILABLE") ||
		!strings.HasPrefix(text(s.LogTail), checkout.UnreadLogPrefix) {
		t.Fatalf("%s %q %q", s.State, text(s.Detail), text(s.LogTail))
	}
	out := f.publishState(r, rel)
	var announced []string
	for _, p := range out.Published {
		if p.Outcome != publish.OutcomeUnchanged {
			announced = append(announced, p.Type+" "+p.Name+" "+p.Version)
		}
	}
	slices.Sort(announced)
	want := []string{"apk x-app " + relVersion, "daemon x-daemon " + relVersion, "docker qits/x " + relVersion, "docs @contracts/qits-x " + relVersion,
		"docs @guides/x " + relVersion, "go qits-x " + relGo, "go qits-x-golden-masters " + relGo, "go qits-x-pacts-qits-idp-service " + relGo,
		"maven eu.wohlben.qits:x " + relVersion, "npm @qits/x " + relVersion}
	if out.State != requests.PhasePassed || !slices.Equal(announced, want) || !strings.Contains(out.Detail, "go qits-y "+relGo+": unchanged") {
		t.Fatalf("%s %q\n%q\n%q", out.State, out.Detail, announced, want)
	}
	for _, it := range everyItem {
		if !slices.Contains(f.held.asked, it) {
			t.Errorf("%s was not asked for", it)
		}
	}
}

// qits-5285: one artifact missing, whichever its kind, fails the step, and
// the detail names it.
func TestAnUnreadPublishFailsNamingWhatTheRegistryLacks(t *testing.T) {
	f, c, r, rel := unreadPublish(t)
	c.add(11 * time.Minute)
	started := f.publishRun(r)
	state := f.worktree(r.ID, apigen.ReleaseWorktreeKindRelease.String()).State.String()
	for _, it := range everyItem {
		f.held.lacks(nil, it)
		f.pass()
		s := f.publishRun(r)
		if s.State != apigen.ReleaseStepStateFailed.String() || !strings.HasSuffix(text(s.Detail), "qits-artifacts does not hold: "+it) {
			t.Fatalf("without %s: %s %q", it, s.State, text(s.Detail))
		}
		if out := f.publishState(r, rel); out.State != requests.PhaseFailed || !strings.Contains(out.Detail, it) {
			t.Fatalf("without %s: %+v", it, out)
		}
		// The same exit again, for the next kind.
		f.sys.set(*started.LeaseID, system.Exited, new(int), false)
		if _, err := f.s.DB.Exec(f.ctx, "update release_step_run set state = $2, detail = null, finished_at = null, exit_code = null, log_tail = null, exited_at = $3 where id = $1",
			s.ID, started.State, started.ExitedAt); err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.DB.Exec(f.ctx, "update release_worktree set state = $2, detail = null where id = $1", s.WorktreeID, state); err != nil {
			t.Fatal(err)
		}
	}
	f.held.lacks(nil)
	f.pass()
	if s := f.publishRun(r); s.State != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("with everything: %s %q", s.State, text(s.Detail))
	}
}

// qits-5285: with only an if-changed package missing and nothing published
// after it, nothing says whether it is unchanged: the step runs again.
func TestAnUnreadPublishOfIfChangedArtifactsAloneRunsAgain(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := releaseAtPublish(f) // one go module, if-changed
	f.held.lacks(nil, "go qits.example.org/qits-x "+relGo)
	f.sys.logErr = targetGone
	f.exit(r.ID, apigen.ReleaseWorktreeKindRelease.String(), dsl.PublishArtifactsStep, 0, false)
	c.add(11 * time.Minute)
	f.pass()
	s := f.publishRun(r)
	if s.Attempt != 2 || s.State == apigen.ReleaseStepStateFailed.String() || !strings.Contains(text(s.Detail), "go qits-x "+relGo) {
		t.Fatalf("%d %s %q", s.Attempt, s.State, text(s.Detail))
	}
}

// qits-5285: a registry that does not answer decides nothing: the step
// waits, its lease held, and is settled in the pass that gets an answer.
func TestAnUnreadPublishWaitsForTheRegistry(t *testing.T) {
	f, c, r, rel := unreadPublish(t)
	away := errors.New("GET /artifacts/content-hashes answered 503")
	f.held.lacks(away)
	lease := *f.publishRun(r).LeaseID
	c.add(11 * time.Minute)
	for range 3 {
		f.pass()
		s := f.publishRun(r)
		if s.FinishedAt != nil || !strings.HasPrefix(text(s.Detail), "Not decided: ") || !strings.Contains(text(s.Detail), away.Error()) || f.sys.endCount(lease) != 0 {
			t.Fatalf("%s %q", s.State, text(s.Detail))
		}
		if out := f.publishState(r, rel); out.State != requests.PhasePending {
			t.Fatalf("%+v", out)
		}
		c.add(5 * time.Minute)
	}
	f.held.lacks(nil)
	f.pass()
	if s := f.publishRun(r); s.State != apigen.ReleaseStepStateSucceeded.String() || f.sys.endCount(lease) != 1 {
		t.Fatalf("%s %q", s.State, text(s.Detail))
	}
	if out := f.publishState(r, rel); out.State != requests.PhasePassed {
		t.Fatalf("%+v", out)
	}
}

// qits-5285: a registry that stays away fails the step at the bound, half
// an hour after it exited. It never passes by itself.
func TestAnUnreadPublishFailsWhenTheRegistryStaysAway(t *testing.T) {
	f, c, r, rel := unreadPublish(t)
	f.held.lacks(errors.New("no answer"))
	c.add(29 * time.Minute)
	f.pass()
	if s := f.publishRun(r); s.FinishedAt != nil {
		t.Fatalf("%s %q", s.State, text(s.Detail))
	}
	c.add(2 * time.Minute)
	f.pass()
	if s := f.publishRun(r); s.State != apigen.ReleaseStepStateFailed.String() || !strings.Contains(text(s.Detail), "run the publish phase again") {
		t.Fatalf("%s %q", s.State, text(s.Detail))
	}
	if out := f.publishState(r, rel); out.State != requests.PhaseFailed {
		t.Fatalf("%+v", out)
	}
}

// qits-5285: a step that a service from before settled on its exit code
// alone does not pass the phase any more, and does not stand in for the
// step of a later run.
func TestAPublishSettledOnItsExitCodeAloneDoesNotPass(t *testing.T) {
	f := newFixture(t)
	r, rel := releaseAtPublish(f)
	if _, err := f.s.DB.Exec(f.ctx, "update release_step_run set state = 'SUCCEEDED', exit_code = 0, detail = $1 where step = $2",
		checkout.LogUnreadNote+"gone", dsl.PublishArtifactsStep); err != nil {
		t.Fatal(err)
	}
	out := f.publishState(r, rel)
	if out.State != requests.PhaseFailed || !strings.Contains(out.Detail, "run the publish phase again") || len(out.Published) != 0 {
		t.Fatalf("%+v", out)
	}
}

// pushOf is a request whose image is built and pushed by the target's
// preparer, up to what the registry says of it.
func pushOf(t *testing.T) (f *fixture, c *clock, dir string, b checkout.ImageBuild, builder func() *checkout.SystemImageBuilds) {
	t.Helper()
	f, _, dir, b = ownUnread(t, func() bool { return false })
	c = f.clock()
	return f, c, dir, b, func() *checkout.SystemImageBuilds {
		sb := ownBuilds(f)
		sb.Now = c.now
		return sb
	}
}

// qits-5285: a push that exits 0 with a readable log makes its image BUILT
// only when the registry holds it, at the digest it pushed.
func TestAPushedImageTheRegistryLacksFails(t *testing.T) {
	parallel(t)
	for name, c := range map[string]struct {
		lacks  []string
		digest string
		want   string
	}{
		"missing":        {[]string{"docker qits/x " + relVersion}, "", "the registry holds no image qits/x:" + relVersion},
		"another digest": {nil, "sha256:" + strings.Repeat("ab", 32), "and the registry holds the image qits/x:" + relVersion + " at sha256:abab"},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, _, b, builder := pushOf(t)
			f.held.lacks(nil, c.lacks...)
			f.held.digest = c.digest
			if st := doneBy(t, f, builder(), b); st.State != checkout.ImageFailed || !strings.Contains(st.Detail, c.want) {
				t.Fatalf("%+v", st)
			}
		})
	}
}

// qits-5285: while the registry does not answer, a pushed image is not
// decided; it is BUILT once the registry answers, and FAILED at the bound.
func TestAPushedImageWaitsForTheRegistry(t *testing.T) {
	parallel(t)
	for _, tc := range []struct {
		name string
		back bool
	}{{"recovers", true}, {"times out", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f, c, dir, b, builder := pushOf(t)
			f.held.lacks(errors.New("HEAD answered 503"))
			sb := builder()
			f.until("the registry is asked for the pushed image", func() bool {
				st, err := sb.Build(f.ctx, b)
				if err != nil || st.State != checkout.ImageBuilding {
					t.Fatalf("%+v %v", st, err)
				}
				return strings.Contains(st.Detail, "the registry is asked again")
			})
			if tc.back {
				f.held.lacks(nil)
				builtBy(t, f, sb, b)
			} else {
				c.add(31 * time.Minute)
				if st, err := sb.Build(f.ctx, b); err != nil || st.State != checkout.ImageFailed || !strings.Contains(st.Detail, "run the publish phase again") {
					t.Fatalf("%+v %v", st, err)
				}
			}
			if n, _ := filepath.Glob(filepath.Join(dir, "skopeo-args.*")); len(n) != 1 {
				t.Fatalf("%d pushes, want 1", len(n))
			}
		})
	}
}

// qits-5285: an image an earlier move of the release worktree built is
// built again when the registry no longer holds it, and not decided while
// the registry does not say.
func TestABuiltImageTheRegistryLacksIsBuiltAgain(t *testing.T) {
	f, _, dir, b, builder := pushOf(t)
	builtBy(t, f, builder(), b)
	b.Generation = 2
	f.held.lacks(errors.New("HEAD answered 503"))
	if st, err := builder().Build(f.ctx, b); err == nil || !strings.Contains(err.Error(), "whether the registry still holds the image qits/x:"+relVersion) {
		t.Fatalf("%+v %v", st, err)
	}
	f.held.lacks(nil, "docker qits/x "+relVersion)
	sb := builder()
	if st, err := sb.Build(f.ctx, b); err != nil || st.State != checkout.ImageBuilding {
		t.Fatalf("%+v %v", st, err)
	}
	f.held.lacks(nil)
	builtBy(t, f, sb, b)
	if n, _ := filepath.Glob(filepath.Join(dir, "skopeo-args.*")); len(n) != 2 {
		t.Fatalf("%d pushes, want 2", len(n))
	}
	b.Generation = 3
	builtBy(t, f, builder(), b)
	if n, _ := filepath.Glob(filepath.Join(dir, "skopeo-args.*")); len(n) != 2 {
		t.Fatalf("%d pushes of an image the registry holds, want 2", len(n))
	}
}

// qits-5285: a release whose publish passed is published again when the
// registry lacks what it published: from the tag, on the volume it stands on
// or on a new one, with the publish step run again (its earlier success is
// not taken) and only the missing image built again.
func TestAPassedPublishRunsAgainForMissingArtifacts(t *testing.T) {
	parallel(t)
	for name, purged := range map[string]bool{"on its volume": false, "on a new volume": true} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c := f.clock()
			r, rel := imageAndPackageRelease(t, f)
			first := f.untilImageLease(r, rel, "")
			code0 := 0
			f.sys.set(first, system.Exited, &code0, false)
			if out := f.publishUntil(r, rel); out.State != requests.PhasePassed {
				t.Fatalf("%+v\n%s", out, f.describe())
			}
			if missing, err := f.s.MissingArtifacts(f.ctx, r, rel); err != nil || len(missing) != 0 {
				t.Fatalf("%q %v", missing, err)
			}
			f.held.lacks(errors.New("HEAD answered 503"))
			if missing, err := f.s.MissingArtifacts(f.ctx, r, rel); err == nil {
				t.Fatalf("a silent registry answered %q", missing)
			}
			image := "docker qits/x " + relVersion
			f.held.lacks(nil, image)
			if missing, err := f.s.MissingArtifacts(f.ctx, r, rel); err != nil || !slices.Equal(missing, []string{image}) {
				t.Fatalf("%q %v", missing, err)
			}
			publishes := f.publishLeases()
			if purged {
				f.sys.lose(f.view(r.ID).Volume.WorkKey)
				c.add(time.Minute)
				f.until("held on target-2", f.heldOnTarget2(r.ID))
			}
			if err := f.s.PublishAgain(f.ctx, r.ID, rel.Version); err != nil {
				t.Fatal(err)
			}
			second := f.untilImageLease(r, rel, first)
			f.assertPublishes(publishes)
			f.held.lacks(nil)
			f.sys.set(second, system.Exited, &code0, false)
			out := f.publishUntil(r, rel)
			if out.State != requests.PhasePassed || len(out.Published) != 2 {
				t.Fatalf("%+v\n%s", out, f.describe())
			}
			f.assertPublishes(publishes + 1)
			// The rerun is over: a later move takes its success, as before.
			if err := f.s.Republish(f.ctx, r.ID, rel.Version); err != nil {
				t.Fatal(err)
			}
			if out := f.publishUntil(r, rel); out.State != requests.PhasePassed {
				t.Fatalf("%+v\n%s", out, f.describe())
			}
			f.assertPublishes(publishes + 1)
		})
	}
}

func (f *fixture) assertPublishes(want int) {
	f.t.Helper()
	if got := f.publishLeases(); got != want {
		f.t.Fatalf("%d publish leases, want %d\n%s", got, want, f.describe())
	}
}
