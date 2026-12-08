package requests_test

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// planned is a READY request whose release is planned and not driven.
func planned(t *testing.T) (*requests.Service, *testkit.Githost, requests.View, store.ReleaseRelease) {
	t.Helper()
	_, s, gh := releasing(t, false)
	s.Releaser = &releaser{}
	v := toReady(t, s, gh)
	if err := s.PlanRelease(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	return s, gh, v, row(t, s, v.ID)
}

func row(t *testing.T, s *requests.Service, id string) store.ReleaseRelease {
	t.Helper()
	rel, err := store.New(s.DB).GetLatestRelease(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return rel
}

// replica is the same service in another process: its own pool, so its
// own advisory-lock session.
func replica(t *testing.T, s *requests.Service) *requests.Service {
	t.Helper()
	pool, err := db.Open(ctx, s.DB.Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &requests.Service{DB: pool, Githost: s.Githost, Events: s.Events, Log: s.Log, Domain: s.Domain,
		Automations: s.Automations, Downstream: s.Downstream, Releaser: s.Releaser, Releases: s.Releases,
		ShadowRun: s.ShadowRun, Publish: s.Publish}
}

// outOnce says the githost holds exactly one tag and one release commit.
func outOnce(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) {
	t.Helper()
	tags, err := s.Releases.Tags(ctx, repo)
	if err != nil || len(tags) != 1 {
		t.Fatalf("tags %v %v", tags, err)
	}
	got := get(t, s, v.ID)
	if got.Version == nil || *got.Version != tags[0] || got.Release.ReleaseSha == nil {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	log, err := s.Releases.Log(ctx, repo, *got.Release.ReleaseSha, *got.MergedSha)
	if err != nil || len(log.Commits) != 1 {
		t.Fatalf("release commits %+v %v", log, err)
	}
}

// Two replicas and many drivers race on one release: one tag, one release
// commit, one RELEASED request.
func TestDriversRaceOnOneRelease(t *testing.T) {
	s, gh, v, rel := planned(t)
	other := replica(t, s)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			driver := s
			if i%2 == 1 {
				driver = other
			}
			var err error
			if i < 4 {
				err = driver.Drive(ctx, rel.RequestID, rel.FoldSha)
			} else {
				err = driver.ReleasePass(ctx)
			}
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	pass(t, s)
	if got := get(t, s, v.ID); got.State != requests.Finalized {
		t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
	}
	outOnce(t, s, gh, v)
}

// A driver that read the row before another moved it changes nothing: not
// the row, not the request, and no second tag. A row at its tag or past it
// is never failed.
func TestAStaleDriverDoesNothing(t *testing.T) {
	s, gh, v, stale := planned(t)
	if err := s.Drive(ctx, stale.RequestID, stale.FoldSha); err != nil {
		t.Fatal(err)
	}
	done := row(t, s, v.ID)
	if done.Stage != requests.StageFinalized {
		t.Fatalf("%+v", done)
	}
	if err := s.Advance(ctx, stale); !errors.Is(err, requests.ErrMoved) {
		t.Fatalf("a stale driver: %v", err)
	}
	if err := s.FailRelease(ctx, stale, "stale"); !errors.Is(err, requests.ErrMoved) {
		t.Fatalf("a stale failure: %v", err)
	}
	if err := s.FailRelease(ctx, done, "after the tag"); err != nil {
		t.Fatal(err)
	}
	tagged := done
	tagged.Stage = requests.StageTagged
	if err := s.FailRelease(ctx, tagged, "after the tag"); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, v.ID); got.State != requests.Finalized || got.Release.Stage != requests.StageFinalized {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	outOnce(t, s, gh, v)
}

// A rerun or a second pass while a driver holds the release waits its
// turn: nothing moves until the lock is given back.
func TestAHeldReleaseIsLeftToItsDriver(t *testing.T) {
	s, _, v, rel := planned(t)
	unlock, ok, err := pglock.For(s.DB).Try(ctx, "release:"+rel.RequestID)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := s.Drive(ctx, rel.RequestID, rel.FoldSha); err != nil {
		t.Fatal(err)
	}
	pass(t, replica(t, s))
	if got := row(t, s, v.ID); got.Stage != requests.StagePlanned {
		t.Fatalf("moved while held: %+v", got)
	}
	unlock()
	pass(t, s)
	if got := get(t, s, v.ID); got.State != requests.Finalized {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
}

// A driver that stopped after the tag was cut and before it was recorded:
// the next pass finds the tag on this release's own commit and adopts it,
// with no second commit and no second tag. A tag of that name on another
// commit is never moved: a new version is stamped.
func TestATagCutBeforeACrashIsAdopted(t *testing.T) {
	s, gh, v, _ := planned(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	pass(t, s)
	first := get(t, s, v.ID)
	if first.State != requests.Released || first.Release.Stage != requests.StageDeploying {
		t.Fatalf("%s %+v", first.State, first.Release)
	}
	crash := func() {
		t.Helper()
		if _, err := s.DB.Exec(ctx, `update release_release set stage = 'CUTTING', release_sha = null, tagged_at = null,
			publish_state = null, publish_detail = null, deploy_state = null, deploy_detail = null where request_id = $1`, v.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(ctx, `update release_request set state = 'READY', version = null where id = $1`, v.ID); err != nil {
			t.Fatal(err)
		}
	}
	crash()
	pass(t, s)
	got := get(t, s, v.ID)
	if got.State != requests.Released || *got.Version != *first.Version || *got.Release.ReleaseSha != *first.Release.ReleaseSha {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	outOnce(t, s, gh, v)

	// The same name on another commit: never moved, a new version.
	crash()
	gh.MoveTag(repo, *first.Version, *got.MergedSha)
	pass(t, s)
	again := get(t, s, v.ID)
	if again.State != requests.Released || *again.Version == *first.Version || gh.Tag(repo, *first.Version) != *got.MergedSha {
		t.Fatalf("%s %s %+v", again.State, text(again.Detail), again.Release)
	}
}

// Deployment verdicts racing on one release: one counts.
func TestDeploymentVerdictsRace(t *testing.T) {
	_, s, gh := releasing(t, false)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	v := toReady(t, s, gh)
	version := *get(t, s, v.ID).Version
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := requests.NameDeploymentActive
			if i%2 == 1 {
				name = requests.NameDeploymentFailed
			}
			raw, _ := json.Marshal(map[string]any{"applicationName": "qits-ci", "version": version, "status": "FAILED"})
			if err := s.DeploymentsListener().Handle(ctx, nil, eventstream.Frame{ID: "d", Name: name, Payload: string(raw)}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var counted int
	if err := s.DB.QueryRow(ctx, `select count(*) from release_release where request_id = $1 and deploy_state in ('PASSED', 'FAILED')`, v.ID).Scan(&counted); err != nil || counted != 1 {
		t.Fatal(counted, err)
	}
}

// A pass or a fold another driver holds is left to it.
func TestHeldPassesAndFoldsAreLeft(t *testing.T) {
	s, _, v, _ := planned(t)
	unlock, ok, err := pglock.For(s.DB).Try(ctx, "release-pass")
	if err != nil || !ok {
		t.Fatal(err)
	}
	pass(t, s)
	if got := row(t, s, v.ID); got.Stage != requests.StagePlanned {
		t.Fatalf("%+v", got)
	}
	unlock()
	unlock, _, _ = pglock.For(s.DB).Try(ctx, "fold:"+v.ID)
	defer unlock()
	if retry, err := s.Fold(ctx, v.ID); err != nil || !retry {
		t.Fatal("a held fold is not owed again", retry, err)
	}
}

// A stored version that is no version, and manifests that read otherwise
// than when the version was stamped, refuse the release for good.
func TestAStampThatNoLongerHoldsIsRefused(t *testing.T) {
	for name, spoil := range map[string]func(*testing.T, *requests.Service, *testkit.Githost, string){
		"no version": func(t *testing.T, s *requests.Service, _ *testkit.Githost, id string) {
			if _, err := s.DB.Exec(ctx, `update release_release set stage = 'CUTTING', attempts = 1, version = 'x', tag = 'x' where request_id = $1`, id); err != nil {
				t.Fatal(err)
			}
		},
		"other manifests": func(t *testing.T, s *requests.Service, gh *testkit.Githost, id string) {
			if _, err := s.DB.Exec(ctx, `update release_release set stage = 'CUTTING', attempts = 1 where request_id = $1`, id); err != nil {
				t.Fatal(err)
			}
			gh.SetFile(repo, "pom.xml", "<project>\n  <modelVersion>4.0.0</modelVersion>\n  <groupId>g</groupId>\n  <artifactId>other</artifactId>\n  <version>0-SNAPSHOT</version>\n</project>\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, gh, v, _ := planned(t)
			spoil(t, s, gh, v.ID)
			pass(t, s)
			got := get(t, s, v.ID)
			if got.State != requests.Failed || got.Retryable || got.Release.Stage != requests.StageFailed {
				t.Fatalf("%s %s %+v", got.State, text(got.Detail), got.Release)
			}
		})
	}
}

// A CUTTING release whose request moved to another fold is superseded; a
// tag already out for it is kept and said, never taken for the new fold.
func TestACuttingReleaseOfAnOldFold(t *testing.T) {
	s, _, v, _ := planned(t)
	if _, err := s.DB.Exec(ctx, `update release_release set stage = 'CUTTING' where request_id = $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `update release_request set merged_sha = 'eeee' where id = $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Drive(ctx, v.ID, *v.MergedSha); err != nil {
		t.Fatal(err)
	}
	if got := row(t, s, v.ID); got.Stage != requests.StageSuperseded {
		t.Fatalf("%+v", got)
	}

	s, gh, v, _ := planned(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	pass(t, s)
	if _, err := s.DB.Exec(ctx, `update release_release set stage = 'CUTTING', release_sha = null, tagged_at = null where request_id = $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `update release_request set state = 'READY', merged_sha = 'eeee' where id = $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Drive(ctx, v.ID, *v.MergedSha); err != nil {
		t.Fatal(err)
	}
	rel, err := store.New(s.DB).GetReleaseOfFold(ctx, store.GetReleaseOfFoldParams{RequestID: v.ID, FoldSha: *v.MergedSha})
	if err != nil || rel.Stage != requests.StageCutting || !strings.Contains(text(rel.Detail), "and it is not released: the request moved to another fold") {
		t.Fatalf("%+v %v", rel, err)
	}
}

// A merge into main the githost does not make waits and is asked again.
func TestAMergeThatFailsWaits(t *testing.T) {
	s, gh, v, _ := planned(t)
	gh.SetFile(repo, ".config/qits/deployments.yml", "application: qits-ci\n")
	pass(t, s)
	version := *get(t, s, v.ID).Version
	gh.Down(true)
	deployed(t, s, requests.NameDeploymentActive, map[string]any{"applicationName": "qits-ci", "version": version})
	got := get(t, s, v.ID)
	if got.State != requests.Released || got.Release.Stage != requests.StageMerging || !strings.Contains(text(got.Release.Detail), "did not merge") {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
	gh.Down(false)
	forceDue(t, s, v.ID)
	pass(t, s)
	if got = get(t, s, v.ID); got.State != requests.Finalized {
		t.Fatalf("%s %+v", got.State, got.Release)
	}
}

// A state change from a state the request is no longer in writes nothing;
// a pass on a database that is gone is an error, logged at the hand-over.
func TestMovedStatesAndAGoneDatabase(t *testing.T) {
	s, _, v, _ := planned(t)
	if err := s.MoveState(ctx, v.ID, requests.Failed, requests.Released); !errors.Is(err, requests.ErrMoved) {
		t.Fatal(err)
	}
	if err := s.MoveState(ctx, v.ID, requests.Ready, requests.Ready); err != nil {
		t.Fatal(err)
	}
	gone := replica(t, s)
	gone.DB.Patience, gone.DB.Pause = time.Millisecond, time.Millisecond
	gone.DB.Close()
	if err := gone.ReleasePass(ctx); err == nil {
		t.Fatal("a pass on a closed database")
	}
	if err := gone.Drive(ctx, v.ID, *v.MergedSha); err == nil {
		t.Fatal("a drive on a closed database")
	}
	gone.ReadyNow(ctx)
}
