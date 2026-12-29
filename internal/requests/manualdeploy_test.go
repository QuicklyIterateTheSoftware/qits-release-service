package requests_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

const releaseRequestsPath = ".config/qits/release-requests.yml"

func assertHeldByConfig(t *testing.T, v requests.View, wantReason string) {
	t.Helper()
	if !v.DeployHold {
		t.Fatalf("%s: DeployHold = false, want true", v.QualifiedID)
	}
	if text(v.DeployHoldBy) != releaseRequestsPath {
		t.Fatalf("%s: DeployHoldBy = %q, want %q", v.QualifiedID, text(v.DeployHoldBy), releaseRequestsPath)
	}
	if v.DeployHoldByAgentID != nil {
		t.Fatalf("%s: DeployHoldByAgentID = %q, want nil", v.QualifiedID, *v.DeployHoldByAgentID)
	}
	if len(v.DeployHoldAt) == 0 {
		t.Fatalf("%s: DeployHoldAt = nil, want non-nil", v.QualifiedID)
	}
	if string(v.DeployHoldAt) != string(v.CreatedAt) {
		t.Fatalf("%s: DeployHoldAt = %s, want CreatedAt %s", v.QualifiedID, string(v.DeployHoldAt), string(v.CreatedAt))
	}
	if text(v.DeployHoldReason) != wantReason {
		t.Fatalf("%s: DeployHoldReason = %q, want %q", v.QualifiedID, text(v.DeployHoldReason), wantReason)
	}
	if n := utf8.RuneCountInString(text(v.DeployHoldReason)); n == 0 || n > 120 {
		t.Fatalf("%s: DeployHoldReason length = %d, want 1..120", v.QualifiedID, n)
	}
}

func assertUnheld(t *testing.T, v requests.View) {
	t.Helper()
	if v.DeployHold || v.DeployHoldBy != nil || v.DeployHoldByAgentID != nil || v.DeployHoldAt != nil || v.DeployHoldReason != nil {
		t.Fatalf("%s: want unheld, got hold=%v by=%v agent=%v at=%v reason=%v",
			v.QualifiedID, v.DeployHold, v.DeployHoldBy, v.DeployHoldByAgentID, v.DeployHoldAt, v.DeployHoldReason)
	}
}

// qits-5815: manual-deploy in .config/qits/release-requests.yml at main starts
// every minted request held — Open, OpenAutomatic, AskBump, feature-frozen
// queued requests, and Move-minted queued requests.
func TestManualDeployOnMintedRequests(t *testing.T) {
	const rawReason = "  stops the deployer itself (stop-first); start alone  "
	const reason = "stops the deployer itself (stop-first); start alone"

	t.Run("Open", func(t *testing.T) {
		_, s, gh := setup(t)
		gh.SetFile(repo, releaseRequestsPath, "manual-deploy: \""+rawReason+"\"\n")
		v := open(t, s, branch(gh, "ticket/qits-1")).Request
		assertHeldByConfig(t, v, reason)
		assertHeldByConfig(t, get(t, s, v.ID), reason)
	})

	t.Run("OpenAutomatic", func(t *testing.T) {
		_, s, gh := setup(t)
		gh.SetFile(repo, releaseRequestsPath, "manual-deploy: \""+reason+"\"\n")
		a, err := s.OpenAutomatic(ctx, repo, "main", "LOWEST", platform)
		v := asked(t, a, err, requests.Created)
		assertHeldByConfig(t, v, reason)
	})

	t.Run("AskBump", func(t *testing.T) {
		_, s, gh := setup(t)
		gh.SetFile(repo, releaseRequestsPath, "manual-deploy: \""+reason+"\"\n")
		a, err := s.AskBump(ctx, repo, branch(gh, "maintenance/bump"), "", aBump, platform)
		v := asked(t, a, err, requests.Created)
		assertHeldByConfig(t, v, reason)
	})

	t.Run("QueuedBehindFrozen", func(t *testing.T) {
		_, s, gh := setup(t)
		gh.SetFile(repo, releaseRequestsPath, "feature_freeze: 1\nmanual-deploy: \""+reason+"\"\n")
		first := open(t, s, branch(gh, "ticket/qits-1")).Request
		assertHeldByConfig(t, first, reason)
		a, err := s.AskBump(ctx, repo, branch(gh, "maintenance/bump"), "", aBump, platform)
		queued := asked(t, a, err, requests.Created)
		if !a.Placement.Queued || queued.State != requests.Queued {
			t.Fatalf("want queued request, got %+v %s", a.Placement, queued.State)
		}
		assertHeldByConfig(t, queued, reason)
	})

	t.Run("MoveMintedQueued", func(t *testing.T) {
		_, s, gh := setup(t)
		gh.SetFile(repo, releaseRequestsPath, "manual-deploy: \""+reason+"\"\n")
		first := open(t, s, branch(gh, "ticket/qits-1")).Request
		b2 := branch(gh, "ticket/qits-2")
		open(t, s, b2)
		m, err := s.Move(ctx, repo, first.ID, b2, "later", someone)
		if err != nil {
			t.Fatal(err)
		}
		assertHeldByConfig(t, m.To, reason)
		assertHeldByConfig(t, get(t, s, m.To.ID), reason)

		// Moving another branch into an already-existing queued request whose
		// hold was lifted does not re-enable the hold.
		no := false
		if _, err := s.SetDeployHold(ctx, repo, m.To.ID, &no, "", someone); err != nil {
			t.Fatal(err)
		}
		b3 := branch(gh, "ticket/qits-3")
		open(t, s, b3)
		m2, err := s.Move(ctx, repo, first.ID, b3, "also later", someone)
		if err != nil {
			t.Fatal(err)
		}
		assertUnheld(t, m2.To)
	})
}

// Absent, null or false manual-deploy leaves minted requests unheld as before.
func TestManualDeployOffAndAbsentBehaveUnchanged(t *testing.T) {
	cases := map[string]string{
		"absent file":   "",
		"empty file":    "# comment only\n",
		"other key":     "manual-review: true\n",
		"null value":    "manual-deploy: null\n",
		"empty key":     "manual-deploy:\n",
		"explicit false": "manual-deploy: false\n",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			_, s, gh := setup(t)
			if content != "" {
				gh.SetFile(repo, releaseRequestsPath, content)
			}
			v := open(t, s, branch(gh, "ticket/qits-1")).Request
			assertUnheld(t, v)
		})
	}
}

// Lifting the hold with hold-deploy --off (or changing its reason) stays
// preserved across later refolds, joins and dependency bumps; branches cannot
// disable main's setting.
func TestManualDeployLiftSurvivesRefoldsAndBranches(t *testing.T) {
	_, s, gh := setup(t)
	const reason = "changes the agent on all four nodes and cuts their connections"
	gh.SetFile(repo, releaseRequestsPath, "manual-deploy: \""+reason+"\"\n")

	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	assertHeldByConfig(t, v, reason)

	no := false
	lifted, err := s.SetDeployHold(ctx, repo, v.ID, &no, "", someone)
	if err != nil {
		t.Fatal(err)
	}
	assertUnheld(t, lifted)

	// Joining another branch and an automatic bump refold the request, but
	// must never re-apply manual-deploy.
	afterJoin := open(t, s, branch(gh, "ticket/qits-2")).Request
	if afterJoin.ID != v.ID {
		t.Fatalf("expected join onto %s, got %s", v.ID, afterJoin.ID)
	}
	assertUnheld(t, afterJoin)

	a, err := s.AskBump(ctx, repo, branch(gh, "maintenance/bump"), "", aBump, platform)
	if err != nil || a.Request.ID != v.ID {
		t.Fatalf("expected bump join onto %s: %v %+v", v.ID, err, a.Placement)
	}
	assertUnheld(t, a.Request)

	// Setting a custom reason via SetDeployHold also survives later refolds.
	yes := true
	updated, err := s.SetDeployHold(ctx, repo, v.ID, &yes, "custom operator reason", someone)
	if err != nil || !updated.DeployHold || text(updated.DeployHoldBy) != someone.Principal || text(updated.DeployHoldReason) != "custom operator reason" {
		t.Fatalf("unexpected updated hold: %v %+v", err, updated)
	}
	// Explicit join forces another refold on the same request.
	a, err = s.Join(ctx, repo, v.ID, branch(gh, "ticket/qits-3"), "", someone)
	if err != nil {
		t.Fatal(err)
	}
	if !a.Request.DeployHold || text(a.Request.DeployHoldBy) != someone.Principal || text(a.Request.DeployHoldReason) != "custom operator reason" {
		t.Fatalf("custom hold lost on refold: %+v", a.Request)
	}
}

// countingGithost wraps a Githost to count File reads for release-requests.yml.
type countingGithost struct {
	requests.Githost
	reads atomic.Int32
}

func (c *countingGithost) File(ctx context.Context, id, rev, path string) (string, error) {
	if path == releaseRequestsPath {
		c.reads.Add(1)
	}
	return c.Githost.File(ctx, id, rev, path)
}

// open() shares a single Githost.File read of .config/qits/release-requests.yml
// between freezeOf and manualDeploy.
func TestOpenReadsReleaseRequestsFileOnce(t *testing.T) {
	env, _, gh := setup(t)
	cg := &countingGithost{Githost: env.Deps.Requests.Githost}
	s := &requests.Service{DB: env.Deps.DB, Githost: cg, Events: env.Deps.Requests.Events, Projects: env.Deps.Requests.Projects}
	gh.SetFile(repo, releaseRequestsPath, "feature_freeze: 2\nmanual-deploy: \"start alone\"\n")
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	assertHeldByConfig(t, v, "start alone")
	if v.FeatureFreeze.Threshold != 2 || v.FeatureFreeze.Source != requests.FromRepository {
		t.Fatalf("unexpected freeze: %+v", v.FeatureFreeze)
	}
	if got := cg.reads.Load(); got != 1 {
		t.Fatalf("expected 1 read of %s during Open, got %d", releaseRequestsPath, got)
	}
}

// Desk sign-off rule (qits-5815): an unreadable, unparseable or invalid
// release-requests.yml never refuses a release request (no 503): it mints the
// request and starts it held with a concise reason saying so.
func TestManualDeployUnreadOrInvalidStartsHeld(t *testing.T) {
	t.Run("githost read error on Open starts held, never 503", func(t *testing.T) {
		env, _, gh := setup(t)
		s, f := withFaults(env)
		f.file = errDown
		a, err := s.Open(ctx, repo, branch(gh, "ticket/qits-1"), "", system)
		if err != nil {
			t.Fatalf("unread config must not refuse Open: %v", err)
		}
		assertHeldByConfig(t, a.Request, "could not read .config/qits/release-requests.yml at main; held until verified")
	})

	t.Run("githost read error on Move-minted queued request starts held", func(t *testing.T) {
		env, _, gh := setup(t)
		s, f := withFaults(env)
		first := open(t, s, branch(gh, "ticket/qits-1")).Request
		b2 := branch(gh, "ticket/qits-2")
		open(t, s, b2)
		f.file = errDown
		m, err := s.Move(ctx, repo, first.ID, b2, "later", someone)
		if err != nil {
			t.Fatalf("unread config must not refuse Move: %v", err)
		}
		assertHeldByConfig(t, m.To, "could not read .config/qits/release-requests.yml at main; held until verified")
	})

	t.Run("malformed YAML starts held", func(t *testing.T) {
		for name, content := range map[string]string{
			"broken yaml": "manual-deploy: [\n",
			"yaml list":   "- a\n- b\n",
			"yaml scalar": "hello\n",
		} {
			t.Run(name, func(t *testing.T) {
				_, s, gh := setup(t)
				gh.SetFile(repo, releaseRequestsPath, content)
				v := open(t, s, branch(gh, "ticket/qits-1")).Request
				assertHeldByConfig(t, v, "could not parse .config/qits/release-requests.yml at main; held until fixed")
			})
		}
	})

	t.Run("invalid manual-deploy value starts held", func(t *testing.T) {
		for name, content := range map[string]string{
			"boolean true":  "manual-deploy: true\n",
			"empty string":  "manual-deploy: \"\"\n",
			"blank string":  "manual-deploy: \"   \"\n",
			"multiline lf":  "manual-deploy: \"line 1\\nline 2\"\n",
			"multiline cr":  "manual-deploy: \"line 1\\rline 2\"\n",
			"over 120 ascii": "manual-deploy: \"" + strings.Repeat("a", 121) + "\"\n",
			"over 120 utf8": "manual-deploy: \"" + strings.Repeat("ä", 121) + "\"\n",
			"integer":       "manual-deploy: 42\n",
			"list":          "manual-deploy: [a]\n",
			"map":           "manual-deploy: {a: b}\n",
		} {
			t.Run(name, func(t *testing.T) {
				_, s, gh := setup(t)
				gh.SetFile(repo, releaseRequestsPath, content)
				v := open(t, s, branch(gh, "ticket/qits-1")).Request
				assertHeldByConfig(t, v, "manual-deploy in .config/qits/release-requests.yml is invalid; held until fixed")
			})
		}
	})

	t.Run("exact 120 runes accepted", func(t *testing.T) {
		_, s, gh := setup(t)
		exact := strings.Repeat("a", 120)
		gh.SetFile(repo, releaseRequestsPath, "manual-deploy: \""+exact+"\"\n")
		v := open(t, s, branch(gh, "ticket/qits-1")).Request
		assertHeldByConfig(t, v, exact)
	})
}

// A repository-configured manual-deploy propagates deployHold: true on the
// SoftwareRelease event even for an automatic dependency bump.
func TestManualDeployPropagatesToSoftwareReleaseEvent(t *testing.T) {
	env, s, gh := releasing(t)
	gh.SetFile(repo, ".config/qits/release.yml", "artifacts:\n  - { type: maven, name: eu.wohlben.qits:a }\n")
	gh.SetFile(repo, releaseRequestsPath, "manual-deploy: \"stops the deployer itself (stop-first); start alone\"\n")
	s.Publish = publishing{state: requests.PhasePassed, published: []publish.Published{{Type: "maven", Name: "eu.wohlben.qits:a", Outcome: publish.OutcomePresent}}}

	a, err := s.AskBump(ctx, repo, branch(gh, "maintenance/bump"), "", aBump, platform)
	v := asked(t, a, err, requests.Created)
	assertHeldByConfig(t, v, "stops the deployer itself (stop-first); start alone")

	verdict(t, s, v, requests.VerdictGreen, "")
	evaluate(t, s, v)

	sw := env.Bus.Of(events.NameSoftwareRelease)
	if len(sw) != 1 {
		t.Fatalf("expected 1 SoftwareRelease event, got %+v", sw)
	}
	payload := sw[0].Payload.(events.SoftwareRelease)
	if payload.DeployHold == nil || !*payload.DeployHold {
		t.Fatalf("expected SoftwareRelease.DeployHold=true, got %+v", payload)
	}
}

// Verify TestFreezeLevelsThatDoNotAnswer's unread/malformed cases still hold
// the minted requests without blocking creation.
func TestFreezeLevelsUnreadAlsoStartsHeld(t *testing.T) {
	env, _, gh := setup(t)
	s, f := withFaults(env)
	gh.AddRepository(testkit.Repo{ID: "w", ProjectID: "p1", Name: "qits-qits", Archetype: "PROJECT"})
	gh.SetFile("w", ".config/qits/project.yml", "release_requests:\n  feature_freeze: 5\n")

	gh.SetFile(repo, releaseRequestsPath, "feature_freeze: [\n")
	a1, err := s.Open(ctx, repo, branch(gh, "ticket/qits-1"), "", system)
	if err != nil {
		t.Fatal(err)
	}
	if a1.Request.FeatureFreeze.Source != requests.FromProject || a1.Request.FeatureFreeze.Threshold != 5 {
		t.Fatalf("unexpected freeze: %+v", a1.Request.FeatureFreeze)
	}
	assertHeldByConfig(t, a1.Request, "could not parse .config/qits/release-requests.yml at main; held until fixed")

	// Fill to DefaultFreeze (3) so that when f.file = errDown causes both
	// repository and project freeze reads to fail and fall back to DefaultFreeze,
	// the next branch mints a queued request (ci-rr-2) rather than joining ci-rr-1.
	gh.SetFile(repo, releaseRequestsPath, "other: 1\n")
	if _, err := s.Open(ctx, repo, branch(gh, "ticket/qits-2"), "", system); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(ctx, repo, branch(gh, "ticket/qits-3"), "", system); err != nil {
		t.Fatal(err)
	}

	f.file = errDown
	a2, err := s.Open(ctx, repo, branch(gh, "ticket/qits-4"), "", system)
	if err != nil {
		t.Fatal(err)
	}
	if a2.Placement.Outcome != requests.Created || !a2.Placement.Queued {
		t.Fatalf("expected queued mint, got %+v", a2.Placement)
	}
	assertHeldByConfig(t, a2.Request, "could not read .config/qits/release-requests.yml at main; held until verified")
}
