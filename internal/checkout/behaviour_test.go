package checkout_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// clock is a test's time, moved by hand.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (f *fixture) clock() *clock {
	// A minute ahead: the rows the database stamps (clock_timestamp) are due
	// at once, even when a loaded machine takes seconds to set a test up. A
	// second was too little in CI: the volume a stage owed was not due yet.
	c := &clock{t: time.Now().UTC().Add(time.Minute)}
	f.s.Now = c.now
	return c
}

// step is the newest run of a step in the worktree of kind.
func (f *fixture) step(id, kind, name string) checkout.StepView {
	f.t.Helper()
	w := f.worktree(id, kind)
	for _, s := range f.steps(id) {
		if s.WorktreeID == w.ID && s.Step == name {
			return s
		}
	}
	f.t.Fatalf("no step %s in %s:%s", name, kind, f.describe())
	return checkout.StepView{}
}

func detail(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func code(n int) *int { return &n }

// leaseOf answers the lease a step holds.
func (f *fixture) leaseOf(s checkout.StepView) string {
	f.t.Helper()
	if s.LeaseID == nil {
		f.t.Fatalf("%s holds no lease (%s): %s", s.Step, s.State, detail(s.Detail))
	}
	return *s.LeaseID
}

// kept is what the lease of step s was told of its key (dsl.DepsKeptEnv):
// "1" when its key did not change since it last succeeded (qits-3976).
func (f *fixture) kept(s checkout.StepView) string {
	f.t.Helper()
	ref := fmt.Sprintf("step-%d-%d", s.ID, s.Attempt)
	for _, l := range f.sys.leaseList() {
		if l.OwnerRef == ref {
			return l.Env[dsl.DepsKeptEnv]
		}
	}
	f.t.Fatalf("%s asked for no lease", s.Step)
	return ""
}

// exit lets a step's lease exit with code.
func (f *fixture) exit(id, kind, name string, c int, oom bool) {
	f.t.Helper()
	f.sys.set(f.leaseOf(f.step(id, kind, name)), system.Exited, code(c), oom)
	f.pass()
}

// folded opens a request with no sources and folds it once.
func (f *fixture) folded() (store.ReleaseRequest, string) {
	r := f.open(requests.Pending)
	sha := f.fold(r, requests.Folded, nil)
	return f.request(r.ID), sha
}

// A volume qits-system does not hold is asked for again, later each time;
// a held one is lined up with the fold.
func TestAVolumeHoldThatFailsIsAskedAgain(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	f.sys.holdErr = system.Unreachable("holdWorkVolume")
	r, _ := f.folded()
	f.pass()
	v := f.view(r.ID).Volume
	if v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() || v.Attempts != 1 || !strings.Contains(detail(v.Detail), "it is asked for again") {
		t.Fatalf("%+v", v)
	}
	if len(f.view(r.ID).Worktrees) != 0 {
		t.Fatal("worktrees without a volume")
	}
	f.pass()
	if len(f.sys.holds) != 1 {
		t.Fatalf("asked again before it was due: %v", f.sys.holds)
	}
	c.add(11 * time.Second)
	f.pass()
	if v := f.view(r.ID).Volume; v.Attempts != 2 {
		t.Fatalf("%+v", v)
	}
	f.sys.holdErr = nil
	c.add(time.Hour)
	f.pass()
	v = f.view(r.ID).Volume
	if v.State.String() != apigen.ReleaseVolumeStateHeld.String() || v.Attempts != 0 || v.Detail != nil || *v.TargetName != "target-1" {
		t.Fatalf("%+v", v)
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.InCheckout || w.Path != "/workspace/fold" {
		t.Fatalf("%+v", w)
	}
	// The volume and the worktrees are this service's own work: no event tells
	// them (qits-5566).
	for _, name := range f.bus.names() {
		if strings.HasSuffix(name, "CheckoutChanged") {
			t.Fatalf("events: %v", f.bus.names())
		}
	}
}

// A work key that is no name for a directory is never asked for.
func TestAWorkKeyThatIsNoNameIsNotAskedFor(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	if _, err := f.s.DB.Exec(f.ctx, "update release_request set qualified_id = 'qx_rr_1' where id = $1", r.ID); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() || !strings.Contains(detail(v.Detail), "is no name for a directory") || len(f.sys.holds) != 0 {
		t.Fatalf("%+v %v", v, f.sys.holds)
	}
}

// When the request ends its live steps end, and then the volume goes; a
// volume still in use or a qits-system that does not answer is asked again.
func TestTheVolumeGoesWhenTheRequestEnds(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	r, _ := f.folded()
	f.pass()
	f.pass()
	checkoutStep := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	lease := f.leaseOf(checkoutStep)

	f.setState(r.ID, requests.Withdrawn, nil)
	f.sys.releaseErr = system.Refusal("purgeWorkVolume", 409, "WORK_VOLUME_IN_USE")
	f.pass()
	if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateReleasing.String() || !strings.Contains(detail(v.Detail), "steps to end") {
		t.Fatalf("%+v", v)
	}
	if f.sys.ended[lease] != checkout.ReasonSuperseded {
		t.Fatalf("the running step's lease was not ended: %v", f.sys.ended)
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Left {
		t.Fatalf("%+v", w)
	}
	// The lease ends; the step is superseded; the volume is asked to go.
	f.sys.set(lease, system.Ended, nil, false)
	f.pass()
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateSuperseded.String() {
		t.Fatalf("%+v", s)
	}
	c.add(11 * time.Second)
	f.pass()
	if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateReleasing.String() || v.Attempts != 1 || !strings.Contains(detail(v.Detail), "WORK_VOLUME_IN_USE") {
		t.Fatalf("%+v", v)
	}
	f.sys.releaseErr = nil
	c.add(time.Hour)
	f.pass()
	if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateReleased.String() || len(f.sys.releases) != 2 {
		t.Fatalf("%+v %v", v, f.sys.releases)
	}
	for _, s := range f.steps(r.ID) {
		if s.State.String() == apigen.ReleaseStepStateQueued.String() || s.State.String() == apigen.ReleaseStepStateLeased.String() {
			t.Fatalf("a step lives on: %+v", s)
		}
	}
}

// qits-4808: a volume still in use while its container stops is no warning;
// one in use for minutes is one warning, also over a restart; any other
// refusal, and no answer, is a warning at once. The tries and their backoff
// are the same for all.
func TestAVolumeInUseIsAWarningOnlyAfterMinutes(t *testing.T) {
	parallel(t)
	inUse := system.Refusal("purgeWorkVolume", 409, "WORK_VOLUME_IN_USE")
	other := system.Refusal("purgeWorkVolume", 409, "TARGET_UNAVAILABLE")
	down := system.Unreachable("purgeWorkVolume")
	for _, tc := range []struct {
		name string
		errs []error // qits-system's answers to the tries, one by one
		want []int   // the warnings after each
	}{
		{"in use", []error{inUse, inUse, inUse, inUse, inUse, inUse, inUse}, []int{0, 0, 0, 0, 1, 1, 1}},
		{"refused otherwise", []error{other, inUse, other}, []int{1, 1, 2}},
		{"unreachable", []error{down, inUse, down}, []int{1, 1, 2}},
		{"unreachable as the limit passes", []error{inUse, inUse, inUse, inUse, down, inUse, inUse}, []int{0, 0, 0, 0, 1, 2, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			c := f.clock()
			f.sys.holdErr = system.Unreachable("holdWorkVolume")
			r := f.open(requests.Pending)
			f.pass()
			f.sys.holdErr = nil
			w := f.logs(slog.LevelInfo)
			f.setState(r.ID, requests.Withdrawn, nil)
			wait := 10 * time.Second
			for i, err := range tc.errs {
				f.sys.releaseErr = err
				f.pass()
				if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateReleasing.String() || v.Attempts != int32(i+1) || len(f.sys.releases) != i+1 {
					t.Fatalf("try %d: %+v, asked %d times", i+1, v, len(f.sys.releases))
				}
				if got := w.count("level=WARN"); got != tc.want[i] {
					t.Fatalf("try %d: %d warnings, want %d:\n%s", i+1, got, tc.want[i], w.b.String())
				}
				// Not asked before the backoff is over; then by a service
				// that restarted, which knows only what is stored.
				c.add(wait - time.Second)
				f.pass()
				if len(f.sys.releases) != i+1 {
					t.Fatalf("try %d: asked again before %s", i+1, wait)
				}
				c.add(time.Second)
				wait = min(2*wait, 10*time.Minute)
				f.restart()
			}
			if got := w.count("level=INFO msg=\"a request's volume is still in use"); got > 1 {
				t.Fatalf("%d lines for the tries:\n%s", got, w.b.String())
			}
			f.sys.releaseErr = nil
			f.pass()
			if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateReleased.String() || v.Attempts != 0 || v.Detail != nil {
				t.Fatalf("%+v", v)
			}
		})
	}
}

// A request that ends before its volume was held lets it go at once.
func TestARequestThatEndsBeforeItsVolumeLetsItGo(t *testing.T) {
	f := newFixture(t)
	f.sys.holdErr = system.Unreachable("holdWorkVolume")
	r := f.open(requests.Pending)
	f.pass()
	f.setState(r.ID, requests.Withdrawn, nil)
	f.pass()
	if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateReleased.String() {
		t.Fatalf("%+v", v)
	}
}

// A step runs through its lease's states to its verdict; the checkout's
// verdict records the commit the worktree reached. Steps of one worktree
// run one at a time.
func TestAStepFollowsItsLeaseToItsVerdict(t *testing.T) {
	f := newFixture(t)
	r, sha := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if s.State.String() != apigen.ReleaseStepStateLeased.String() || s.Attempt != 1 {
		t.Fatalf("%+v", s)
	}
	l := f.sys.leaseList()
	if len(l) != 1 {
		t.Fatalf("%d leases at once in one worktree", len(l))
	}
	spec := l[0]
	if spec.Env["QITS_TOKEN"] != gitserver.Token || spec.Env["QITS_TOKEN_SUBJECT"] != "tok-subject" || spec.Env["QITS_CI_SHA"] != sha ||
		spec.Env["QITS_WORKTREE"] != "/workspace/fold" || spec.Env["QITS_CI_BRANCH"] != r.FoldBranch || spec.WorkKey != "rel-qx-rr-1" ||
		spec.Image != "registry.qits.example.org/qits/build-images/ci-slot:latest" || spec.User != "build" ||
		spec.Env["GOPROXY"] != "https://registry.qits.example.org/artifacts/go/go,https://registry.qits.example.org/artifacts/go/golang,off" ||
		spec.OwnerRef != "step-"+itoa(s.ID)+"-1" || strings.Contains(spec.Env["QITS_RELEASE_STEP"], gitserver.Token) {
		t.Fatalf("%+v", spec)
	}
	// The checkout's token is its own: a repo-read token of the request's
	// project and repository (qits-3509), asked for bound, that may push
	// nothing and lives at most the 2 hours qits-idp gives the kind.
	if len(f.creds.asked) != 1 || f.creds.asked[0]["kind"] != checkout.ReadCredentialKind || f.creds.asked[0]["bound"] != true ||
		f.creds.asked[0]["contextId"] != "rel-qx-rr-1-step-"+itoa(s.ID)+"-1" ||
		!maps.Equal(f.creds.asked[0]["claims"].(map[string]string), map[string]string{"project": "project-1", "repository": r.RepoID}) ||
		len(f.creds.asked[0]["gitRefs"].([]string)) != 0 ||
		f.creds.asked[0]["expiresIn"] != 30*time.Minute+3*checkout.DefaultStartTimeout+900*time.Second+time.Minute ||
		f.creds.asked[0]["expiresIn"].(time.Duration) > checkout.ReadCredentialMaxLife {
		t.Fatalf("%+v", f.creds.asked)
	}
	f.sys.set(*s.LeaseID, system.Granted, nil, false)
	f.pass()
	f.sys.set(*s.LeaseID, system.Running, nil, false)
	f.pass()
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateRunning.String() || s.StartedAt == nil {
		t.Fatalf("%+v", s)
	}
	f.pass()
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
	s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if s.State.String() != apigen.ReleaseStepStateSucceeded.String() || *s.ExitCode != 0 || *s.OomKilled || s.FinishedAt == nil || f.sys.ended[*s.LeaseID] != checkout.ReasonExited {
		t.Fatalf("%+v", s)
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.Sha == nil || *w.Sha != sha {
		t.Fatalf("%+v", w)
	}
	// Its token is deleted once its lease ended.
	if f.creds.liveCount() != 0 || len(f.creds.deleted) != 1 {
		t.Fatalf("live %d, deleted %v", f.creds.liveCount(), f.creds.deleted)
	}
	// The lockfile check is a 0-MB platform step in the tools image, with
	// no token; then the next step asks for its lease.
	o := f.sys.leaseList()[1]
	if _, ok := o.Env["QITS_TOKEN"]; ok || o.MemoryMB != 0 || o.Image != "registry.qits.example.org/qits/build-images/release-tools:test" ||
		!strings.Contains(o.Env["QITS_RELEASE_STEP"], "exec qits-release-service check-lockfile-origins") {
		t.Fatalf("%+v", o)
	}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins", 0, false)
	m := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check migration versions")
	if m.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v", m)
	}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check migration versions", 0, false)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check go module origins", 0, false)
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.InDependencies {
		t.Fatalf("%+v", w)
	}
	if _, ok := f.sys.leaseList()[2].Env["QITS_TOKEN"]; ok {
		t.Fatal("a platform check got a token")
	}
	dep := f.sys.leaseList()[4]
	if _, ok := dep.Env["QITS_TOKEN"]; ok || dep.MemoryMB != 0 {
		t.Fatalf("a dependency step got the token or memory: %+v", dep)
	}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch", 0, false)
	// The fold builds. Its first check is a 0-MB platform step in the tools
	// image, with no token.
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.InBuild {
		t.Fatalf("%+v", w)
	}
	c := f.sys.leaseList()[5]
	if _, ok := c.Env["QITS_TOKEN"]; ok || c.MemoryMB != 0 || c.Image != "registry.qits.example.org/qits/build-images/release-tools:test" ||
		!strings.Contains(c.Env["QITS_RELEASE_STEP"], "exec qits-release-service check-application-consistency") {
		t.Fatalf("%+v", c)
	}
	f.through(r.ID, buildChecks...)
	// The build step leases the memory it declares, and gets no token.
	build := f.sys.leaseList()[5+len(buildChecks)]
	if _, ok := build.Env["QITS_TOKEN"]; ok || build.MemoryMB != 100 {
		t.Fatalf("the build step: %d MB, env %v", build.MemoryMB, build.Env["QITS_TOKEN"] != "")
	}
	f.built(r.ID)
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Ready {
		t.Fatalf("%+v", w)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func eventOf(name string) eventstream.Event { return eventstream.Event{Name: name} }

// A step that fails fails its worktree with the end of its log, a bearer
// in it redacted, and skips the rest of its move. One the kernel killed
// for its memory says so.
func TestAFailedStepFailsItsWorktree(t *testing.T) {
	for _, c := range []struct {
		name   string
		exit   int
		oom    bool
		logErr error
		want   string
	}{
		{"exit 1", 1, false, nil, "fatal: no\n2026-12-09T01:50:18.552706123Z <redacted>"},
		{"oom-killed", 137, true, nil, "the kernel killed it for its memory"},
		{"no log", 2, false, fmt.Errorf("%w: its container is gone", system.ErrNoLog), "its log cannot be read here"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			r, _ := f.folded()
			f.pass()
			f.pass()
			s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
			f.sys.logs[*s.LeaseID] = "fetching\nfatal: no\n" + gitserver.Token + "\nauth qits_tok_s3cr3t-value failed\n"
			f.sys.logErr = c.logErr
			f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", c.exit, c.oom)
			s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
			if s.State.String() != apigen.ReleaseStepStateFailed.String() || *s.ExitCode != int32(c.exit) || *s.OomKilled != c.oom || !strings.Contains(detail(s.Detail), c.want) ||
				strings.Contains(detail(s.Detail), gitserver.Token) {
				t.Fatalf("%+v %s", s, detail(s.Detail))
			}
			w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String())
			if w.State.String() != checkout.Failed || !strings.Contains(detail(w.Detail), "checkout/checkout failed") {
				t.Fatalf("%+v", w)
			}
			f.noSecrets(r.ID)
			if d := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch"); d.State.String() != apigen.ReleaseStepStateSkipped.String() {
				t.Fatalf("%+v", d)
			}
			// A new fold moves the failed worktree on.
			f.fold(f.request(r.ID), requests.Folded, nil)
			f.pass()
			if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.InCheckout || w.Generation != 2 {
				t.Fatalf("%+v", w)
			}
		})
	}
}

// noSecrets fails when a token-looking string from a step's log or an
// error reached a detail, an event or an API answer.
func (f *fixture) noSecrets(id string) {
	f.t.Helper()
	view, _ := json.Marshal(f.view(id))
	steps, _ := json.Marshal(f.steps(id))
	f.bus.mu.Lock()
	published, _ := json.Marshal(f.bus.events)
	f.bus.mu.Unlock()
	for what, text := range map[string]string{"the checkout answer": string(view), "the steps answer": string(steps), "an event": string(published)} {
		for _, secret := range []string{gitserver.Token, "qits_tok_s3cr3t-value"} {
			if strings.Contains(text, secret) {
				f.t.Fatalf("%s carries a token: %s", what, text)
			}
		}
	}
}

// An error that carries a token reaches no volume detail.
func TestAnErrorWithATokenIsRedacted(t *testing.T) {
	f := newFixture(t)
	f.sys.holdErr = errors.New("qits-system refused Bearer " + gitserver.Token + " and qits_tok_s3cr3t-value")
	f.sys.startErr = errors.New("refused qits_tok_s3cr3t-value")
	r, _ := f.folded()
	f.pass()
	if v := f.view(r.ID).Volume; !strings.Contains(detail(v.Detail), "<redacted>") || strings.Contains(detail(v.Detail), "qits_tok_") {
		t.Fatalf("%+v", v)
	}
	f.sys.holdErr = nil
	f.s.Now = func() time.Time { return time.Now().Add(time.Hour) }
	f.pass()
	f.noSecrets(r.ID)
}

// A lease qits-system refuses for good fails the step; one it did not
// answer is asked again under the same owner ref; one whose answer was
// lost is found, not made twice.
func TestALeaseRefusedOrUnanswered(t *testing.T) {
	parallel(t)
	t.Run("unanswered then existing", func(t *testing.T) {
		f := newFixture(t)
		f.sys.startErr = system.Unreachable("createLease")
		r, _ := f.folded()
		f.pass()
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
		if s.State.String() != apigen.ReleaseStepStateStarting.String() || !strings.Contains(detail(s.Detail), "asked again") {
			t.Fatalf("%+v", s)
		}
		f.sys.startErr = nil
		f.sys.existing = true
		f.pass()
		s = f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
		if s.State.String() != apigen.ReleaseStepStateLeased.String() || len(f.sys.leaseList()) != 1 || f.sys.get(*s.LeaseID).OwnerRef != "step-"+itoa(s.ID)+"-1" {
			t.Fatalf("%+v %v", s, f.sys.leaseList())
		}
	})

	t.Run("refused", func(t *testing.T) {
		g := newFixture(t)
		g.sys.startErr = system.Refusal("createLease", 400, "INVALID_SPEC")
		r, _ := g.folded()
		g.pass()
		s := g.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
		if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "The step was refused: ") {
			t.Fatalf("%+v", s)
		}
		if w := g.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Failed {
			t.Fatalf("%+v", w)
		}
	})

	// LEASE_EXISTS with no lease listed: asked again.
	t.Run("existing not found", func(t *testing.T) {
		h := newFixture(t)
		h.sys.existing, h.sys.hide = true, true
		r, _ := h.folded()
		h.pass()
		if s := h.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateStarting.String() || !strings.Contains(detail(s.Detail), "it is not found") {
			t.Fatalf("%+v", s)
		}
	})
}

// A lease that ends without a verdict (the runner went) runs its step
// again, at most three times; then the step fails with the reason.
func TestALostLeaseRunsAgainABoundedNumberOfTimes(t *testing.T) {
	parallel(t)
	t.Run("failed or ended", func(t *testing.T) {
		f := newFixture(t)
		r, _ := f.folded()
		f.pass()
		f.pass()
		for attempt := 1; attempt <= checkout.DefaultMaxAttempts; attempt++ {
			s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
			if s.Attempt != int32(attempt) || s.State.String() != apigen.ReleaseStepStateLeased.String() {
				t.Log(detail(s.Detail))
				t.Fatalf("attempt %d: %+v", attempt, s)
			}
			if attempt == 1 {
				f.sys.set(*s.LeaseID, system.Failed, nil, false)
			} else {
				f.sys.set(*s.LeaseID, system.Ended, nil, false)
			}
			f.pass()
			f.pass()
		}
		s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
		if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "lost the step 3 times") {
			t.Log(f.describe())
			t.Fatalf("%+v", s)
		}
		if len(f.sys.leaseList()) != 3 {
			t.Fatalf("%d leases", len(f.sys.leaseList()))
		}
	})

	// A lease qits-system no longer knows is lost too.
	t.Run("unknown to system", func(t *testing.T) {
		g := newFixture(t)
		g.s.MaxAttempts = 1
		r, _ := g.folded()
		g.pass()
		g.pass()
		g.sys.hide = true
		g.pass()
		if s := g.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "has the command no more") {
			t.Fatalf("%+v", s)
		}
	})
}

// A lease that cannot be read is read again; nothing changes meanwhile.
func TestALeaseThatCannotBeReadIsReadAgain(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.pass()
	f.pass()
	f.sys.stepErr = system.Unreachable("getLease")
	f.pass()
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v", s)
	}
	f.sys.stepErr = nil
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateSucceeded.String() {
		t.Fatalf("%+v", s)
	}
}

// A newer move of a worktree supersedes its queued steps at once and ends its
// running dependency step; a running checkout step finishes first.
func TestANewerMoveSupersedesTheOlderSteps(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.pass()
	f.automate(r.ID, "openapi", "")
	f.pass()
	// The fold's checkout writes the store first; the automation's starts after it.
	f.foldCheckedOut(r.ID)
	// The checkout runs when the worktree moves: it finishes, the queued ones go.
	old := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), "checkout")
	f.automate(r.ID, "openapi", "")
	f.pass()
	if s := f.steps(r.ID); !hasState(s, old.WorktreeID, 1, "fetch", apigen.ReleaseStepStateSuperseded.String()) {
		t.Fatalf("the queued fetch was not superseded:%s", f.describe())
	}
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), "checkout"); s.Generation != 2 || s.State.String() != apigen.ReleaseStepStateQueued.String() {
		t.Fatalf("the new checkout started beside the old: %+v", s)
	}
	f.sys.set(*old.LeaseID, system.Exited, code(0), false)
	f.pass()
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), "checkout"); s.Generation != 2 || s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v", s)
	}
	// Through the checkout to the move's dependency step: the fold passed the
	// checks at this commit.
	f.exit(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), "checkout", 0, false)
	dep := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), "fetch")
	if dep.State.String() != apigen.ReleaseStepStateLeased.String() || dep.Generation != 2 {
		t.Fatalf("%+v", dep)
	}
	f.sys.set(*dep.LeaseID, system.Running, nil, false)
	f.pass()
	f.sys.endErr = system.Unreachable("endLease")
	f.automate(r.ID, "openapi", "")
	f.pass()
	if s := stepAt(f.steps(r.ID), dep.ID); s.State.String() != apigen.ReleaseStepStateEnding.String() {
		t.Fatalf("%+v", s)
	}
	f.sys.endErr = nil
	f.pass()
	if f.sys.ended[*dep.LeaseID] != checkout.ReasonSuperseded {
		t.Fatalf("the running dependency step's lease was not ended: %v", f.sys.ended)
	}
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), "checkout"); s.Generation != 3 || s.State.String() != apigen.ReleaseStepStateQueued.String() {
		t.Fatalf("the newer move started before the old lease ended: %+v", s)
	}
	f.sys.set(*dep.LeaseID, system.Ended, nil, false)
	f.pass()
	if s := stepAt(f.steps(r.ID), dep.ID); s.State.String() != apigen.ReleaseStepStateSuperseded.String() {
		t.Fatalf("%+v", s)
	}
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindAutomation.String(), "checkout"); s.Generation != 3 || s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v", s)
	}
}

// foldCheckedOut lets the fold's checkout phase pass, so the store is free
// for the other worktrees' checkouts.
func (f *fixture) foldCheckedOut(id string) {
	f.t.Helper()
	for _, name := range []string{"checkout", "check lockfile origins", "check migration versions", "check go module origins"} {
		if s := f.step(id, apigen.ReleaseWorktreeKindFold.String(), name); s.LeaseID != nil && s.State.String() == apigen.ReleaseStepStateLeased.String() {
			f.exit(id, apigen.ReleaseWorktreeKindFold.String(), name, 0, false)
		}
	}
}

func hasState(steps []checkout.StepView, worktree, generation int64, name, state string) bool {
	for _, s := range steps {
		if s.WorktreeID == worktree && s.Generation == generation && s.Step == name && s.State.String() == state {
			return true
		}
	}
	return false
}

func stepAt(steps []checkout.StepView, id int64) checkout.StepView {
	for _, s := range steps {
		if s.ID == id {
			return s
		}
	}
	return checkout.StepView{}
}

// A request has a worktree for its fold and none for a branch (qits-5504),
// also for one whose name a step does not take: it folds like any other.
func TestABranchHasNoWorktree(t *testing.T) {
	f := newFixture(t)
	f.repo.Commit("ticket/qits-1", "a.go", "1\n")
	r := f.open(requests.Pending, "ticket/qits-1", "ticket/$(touch x)")
	sha := f.fold(r, requests.Folded, nil)
	f.pass()
	f.pass()
	f.through(r.ID, beforeBuild...)
	f.through(r.ID, buildChecks...)
	f.built(r.ID)
	v := f.view(r.ID)
	if len(v.Worktrees) != 1 || v.Worktrees[0].Kind.String() != apigen.ReleaseWorktreeKindFold.String() || text(v.Volume.SyncedSha) != sha {
		t.Fatalf("%+v of %+v", v.Worktrees, v.Volume)
	}
	if got := f.verdictOf(r.ID, sha); got.State != requests.VerdictGreen {
		t.Fatalf("%+v", got)
	}
}

// A lockfile, migration or Go module fault that a branch brings fails its
// check on the fold, and the fold's verdict is red (qits-5504).
func TestAFaultOfABranchFailsTheFold(t *testing.T) {
	parallel(t)
	for _, check := range []string{"check lockfile origins", "check migration versions", "check go module origins"} {
		t.Run(check, func(t *testing.T) {
			f := newFixture(t)
			f.repo.Commit("ticket/qits-1", "a.go", "1\n")
			r := f.open(requests.Pending, "ticket/qits-1")
			sha := f.fold(r, requests.Folded, nil)
			f.pass()
			f.pass()
			for _, name := range []string{"checkout", "check lockfile origins", "check migration versions", "check go module origins"} {
				if name == check {
					f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), name, 1, false)
					break
				}
				f.through(r.ID, name)
			}
			if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictRed || !strings.HasPrefix(text(v.Detail), "checkout/"+check+" failed: ") {
				t.Fatalf("%+v", v)
			}
		})
	}
}

// before5504 gives r the worktree of a branch as a version before qits-5504
// left it: in state, with one step in each of the steps' states, the leased
// and the running one with a lease.
func (f *fixture) before5504(r store.ReleaseRequest, branch, state string, steps ...string) store.ReleaseWorktree {
	f.t.Helper()
	head, at := f.repo.Head(branch), time.Now().UTC()
	w, err := f.q.InsertWorktree(f.ctx, store.InsertWorktreeParams{RequestID: r.ID, Kind: apigen.ReleaseWorktreeKindSource.String(),
		Name: branch, Path: "/workspace/src/" + strings.ReplaceAll(branch, "/", "-"), Branch: branch, UpdatedAt: at})
	if err != nil {
		f.t.Fatal(err)
	}
	if w, err = f.q.MoveWorktree(f.ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: &head, UpdatedAt: at}); err != nil {
		f.t.Fatal(err)
	}
	f.sqlExec("update release_worktree set state = $2, planned = generation where id = $1", w.ID, state)
	for i, st := range steps {
		run, err := f.q.InsertStepRun(f.ctx, store.InsertStepRunParams{RequestID: r.ID, WorktreeID: w.ID, Generation: w.Generation, Position: int32(i),
			Phase: string(dsl.Dependencies), Step: fmt.Sprintf("npm packages %d", i), Owner: "archetype", Sha: head, Digest: "d", State: st, CreatedAt: at})
		if err != nil {
			f.t.Fatal(err)
		}
		if st != apigen.ReleaseStepStateLeased.String() && st != apigen.ReleaseStepStateRunning.String() {
			continue
		}
		lease, ref := fmt.Sprintf("old-%d", run.ID), fmt.Sprintf("step-%d-1", run.ID)
		f.sys.add(system.Lease{ID: lease, OwnerRef: ref, State: system.Running, WorkKey: f.view(r.ID).Volume.WorkKey, SlotType: "RELEASE"})
		f.sqlExec("update release_step_run set lease_id = $2, owner_ref = $3, attempt = 1 where id = $1", run.ID, lease, ref)
	}
	return w
}

// The branch worktrees of a request opened before qits-5504 leave on the
// next pass, though no new fold comes: their queued steps are superseded,
// their running ones ended, a failed one decides nothing, and the request
// builds and lets its volume go as any other.
func TestTheBranchWorktreesOfAnOlderVersionLeave(t *testing.T) {
	f := newFixture(t)
	f.clock()
	for _, b := range []string{"ticket/qits-1", "ticket/qits-2"} {
		f.repo.Commit(b, "a.go", b)
	}
	r := f.open(requests.Pending, "ticket/qits-1", "ticket/qits-2")
	sha := f.fold(r, requests.Folded, nil)
	f.pass()
	f.pass()
	if text(f.view(r.ID).Volume.SyncedSha) != sha {
		t.Fatalf("%+v", f.view(r.ID).Volume)
	}
	queued, running, failed := apigen.ReleaseStepStateQueued.String(), apigen.ReleaseStepStateRunning.String(), apigen.ReleaseStepStateFailed.String()
	f.before5504(r, "main", checkout.Failed, failed)
	f.before5504(r, "ticket/qits-1", checkout.InDependencies, running, queued)
	f.before5504(r, "ticket/qits-2", checkout.InDependencies, queued)

	f.pass()
	old := func() (steps map[string]int, leases []string) {
		steps = map[string]int{}
		for _, w := range f.view(r.ID).Worktrees {
			if w.Kind.String() != apigen.ReleaseWorktreeKindSource.String() {
				continue
			}
			if w.State.String() != checkout.Left || !strings.Contains(detail(w.Detail), "no worktree for a branch") {
				t.Fatalf("%+v", w)
			}
			for _, s := range f.steps(r.ID) {
				if s.WorktreeID == w.ID {
					steps[s.State.String()]++
					if s.LeaseID != nil {
						leases = append(leases, *s.LeaseID)
					}
				}
			}
		}
		return steps, leases
	}
	steps, leases := old()
	if len(leases) != 1 || f.sys.ended[leases[0]] != checkout.ReasonSuperseded || steps[queued] != 0 || steps[running] != 0 || steps[failed] != 1 {
		t.Fatalf("steps %v, leases %v, ended %v", steps, leases, f.sys.ended)
	}
	f.sys.set(leases[0], system.Ended, nil, false)
	f.pass()
	if steps, _ = old(); steps[apigen.ReleaseStepStateSuperseded.String()] != 3 || steps[failed] != 1 {
		t.Fatalf("steps %v", steps)
	}

	f.through(r.ID, beforeBuild...)
	f.through(r.ID, buildChecks...)
	f.built(r.ID)
	if v := f.verdictOf(r.ID, sha); v.State != requests.VerdictGreen {
		t.Fatalf("%+v", v)
	}
	f.setState(r.ID, requests.Withdrawn, nil)
	f.until("the volume goes", func() bool {
		return f.view(r.ID).Volume.State.String() == apigen.ReleaseVolumeStateReleased.String()
	})
}

// A REJECTED request whose volume waits for a branch's worktree of an older
// version lets it go: nothing of that worktree runs any more.
func TestARejectedRequestDoesNotWaitForAnOldBranchWorktree(t *testing.T) {
	f := newFixture(t)
	f.clock()
	r, _ := f.folded()
	f.pass()
	f.pass()
	f.before5504(r, "main", checkout.InDependencies, apigen.ReleaseStepStateQueued.String())
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 1, false)
	f.setState(r.ID, requests.Rejected, nil)
	f.until("the volume goes", func() bool {
		return f.view(r.ID).Volume.State.String() == apigen.ReleaseVolumeStateReleased.String()
	})
}

// A githost that does not answer holds the plan until it does; a commit without release.yml fails its worktree with the reason.
func TestAGithostThatIsDown(t *testing.T) {
	parallel(t)
	t.Run("holds until githost answers", func(t *testing.T) {
		f := newFixture(t)
		f.repo.Commit("ticket/qits-1", "a.go", "1\n")
		r := f.open(requests.Pending, "ticket/qits-1")
		f.gh.setDown(true)
		f.fold(r, requests.Folded, nil)
		f.pass()
		// qits-4173: the volume is not placed before what release.yml requires
		// is read, so no worktree is made yet.
		if v := f.view(r.ID).Volume; v.State.String() != apigen.ReleaseVolumeStateCommissioning.String() || !strings.Contains(detail(v.Detail), "once the githost answers") {
			t.Fatalf("%+v", v)
		}
		if len(f.view(r.ID).Worktrees) != 0 || f.view(r.ID).Volume.SyncedSha != nil {
			t.Fatalf("worktrees before the volume is held: %+v", f.view(r.ID))
		}
		f.gh.setDown(false)
		f.clock().add(time.Minute)
		f.pass()
		if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.InCheckout {
			t.Fatalf("%+v", w)
		}
	})

	// A fold without release.yml.
	t.Run("missing release.yml", func(t *testing.T) {
		g := newFixture(t)
		r := g.open(requests.Pending)
		g.repo.Commit(r.FoldBranch, "x", "1")
		gitserver.Git(t, g.repo.Bare(), "update-ref", "refs/heads/"+r.FoldBranch, orphan(t, g.repo))
		sha := g.repo.Head(r.FoldBranch)
		g.setState(r.ID, requests.Folded, &sha)
		g.pass()
		if w := g.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Failed || !strings.Contains(detail(w.Detail), "release.yml is not in the repository") {
			t.Fatalf("%+v", w)
		}
	})
}

// orphan is a commit with one file and no release files.
func orphan(t *testing.T, repo *gitserver.Repo) string {
	tree := gitserver.Git(t, repo.Bare(), "mktree")
	return gitserver.Git(t, repo.Bare(), "commit-tree", tree, "-m", "empty")
}

// The githost down while a step waits to start: it waits. Down while a
// dependency step asks what changed: the step runs.
func TestAGithostDownAroundTheSteps(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.pass()
	f.pass()
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins", 0, false)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check migration versions", 0, false)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check go module origins", 0, false)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch", 0, false)
	f.through(r.ID, buildChecks...)
	f.built(r.ID)
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Ready {
		t.Fatalf("%+v", w)
	}
	// No key file changed: the fetch is told so, and checks the worktree
	// itself (qits-3976).
	f.fold(f.request(r.ID), requests.Folded, map[string]string{"c.txt": "c"})
	f.pass()
	for _, name := range []string{"checkout", "check lockfile origins", "check migration versions", "check go module origins"} {
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), name, 0, false)
	}
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch"); s.State.String() != apigen.ReleaseStepStateLeased.String() || f.kept(s) != "1" {
		t.Fatalf("%+v", s)
	}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch", 0, false)
	f.through(r.ID, buildChecks...)
	f.built(r.ID)
	// Now the githost cannot say what changed: the fetch runs.
	f.fold(f.request(r.ID), requests.Folded, map[string]string{"d.txt": "d"})
	f.pass()
	for _, name := range []string{"checkout", "check lockfile origins", "check migration versions"} {
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), name, 0, false)
	}
	f.gh.setDown(true)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check go module origins", 0, false)
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch"); s.State.String() != apigen.ReleaseStepStateLeased.String() || f.kept(s) != "" {
		t.Fatalf("%+v", s)
	}
	f.gh.setDown(false)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch", 0, false)
	f.through(r.ID, buildChecks...)
	f.built(r.ID)
	// A cut-off list of changes runs it too.
	f.gh.truncated = true
	f.fold(f.request(r.ID), requests.Folded, map[string]string{"e.txt": "e"})
	f.pass()
	for _, name := range []string{"checkout", "check lockfile origins", "check migration versions", "check go module origins"} {
		f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), name, 0, false)
	}
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "fetch"); s.State.String() != apigen.ReleaseStepStateLeased.String() || f.kept(s) != "" {
		t.Fatalf("%+v", s)
	}
}

// Without its token from qits-idp a checkout step waits for it. A token
// that cannot be deleted yet is deleted on a later pass; one no step holds
// is deleted once it is old enough; a lost attempt's token goes at once.
func TestACheckoutStepsToken(t *testing.T) {
	f := newFixture(t)
	c := f.clock()
	f.creds.err = errors.New("qits-idp answered 503")
	r, _ := f.folded()
	f.pass()
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateQueued.String() || !strings.Contains(detail(s.Detail), "token from qits-idp") {
		t.Fatalf("%+v", s)
	}
	f.creds.err = nil
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v", s)
	}
	// The lease is lost: its token goes, the next attempt gets a new one.
	f.creds.deleteBad = true
	f.sys.set(*s.LeaseID, system.Ended, nil, false)
	f.pass()
	f.pass()
	if f.creds.liveCount() != 2 {
		t.Fatalf("%d live tokens", f.creds.liveCount())
	}
	// The lost attempt's token, not deleted, is deleted by the sweep once
	// no step holds it and it is old enough.
	f.creds.deleteBad = false
	f.pass()
	if f.creds.liveCount() != 2 {
		t.Fatal("a young token was deleted")
	}
	c.add(3 * time.Minute)
	f.pass()
	if f.creds.liveCount() != 1 || f.creds.deleted[0] != "tok-1" {
		t.Fatalf("live %d, deleted %v", f.creds.liveCount(), f.creds.deleted)
	}
	// A token of this service's that no step holds, and one of another's.
	f.creds.mu.Lock()
	f.creds.live["tok-orphan"] = idptokens.Live{TokenID: "tok-orphan", ContextKind: checkout.CredentialKind, ContextID: "rel-qx-rr-1-step-9-1", CreatedAt: c.now().Add(-time.Second)}
	f.creds.live["tok-ci"] = idptokens.Live{TokenID: "tok-ci", ContextKind: checkout.CredentialKind, ContextID: "run-1", CreatedAt: c.now().Add(-time.Hour)}
	f.creds.live["tok-read-orphan"] = idptokens.Live{TokenID: "tok-read-orphan", ContextKind: checkout.ReadCredentialKind, ContextID: "rel-qx-rr-1-step-8-1", CreatedAt: c.now().Add(-time.Second)}
	f.creds.mu.Unlock()
	f.pass()
	if f.creds.liveCount() != 4 {
		t.Fatal("a young token was deleted")
	}
	c.add(3 * time.Minute)
	f.pass()
	f.creds.mu.Lock()
	_, orphan := f.creds.live["tok-orphan"]
	_, ci := f.creds.live["tok-ci"]
	_, readOrphan := f.creds.live["tok-read-orphan"]
	f.creds.mu.Unlock()
	if orphan || readOrphan || !ci || f.creds.liveCount() != 2 {
		t.Fatalf("orphan %v, repo-read orphan %v, ci %v, live %d", orphan, readOrphan, ci, f.creds.liveCount())
	}
	f.creds.listOK = false
	f.pass()
}

// A checkout that found the object store changed (exit 3) put it back; it
// runs again.
func TestACheckoutThatFoundTheStoreChangedRunsAgain(t *testing.T) {
	f := newFixture(t)
	r, _ := f.folded()
	f.pass()
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 3, false)
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if s.Attempt != 2 || s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
}

// An automation needs a kind that can name a worktree, a commit and an
// open request; each run is a new move of its worktree, even at the same
// commit.
func TestRunAutomationRefusals(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	f.s.AutomationSteps = func(string) ([]dsl.PlanStep, bool) { return nil, true }
	sha := strings.Repeat("a", 40)
	for _, kind := range []string{"", "Bump", "a/b", "../x", "a b", strings.Repeat("a", 41)} {
		if _, err := f.s.RunAutomation(f.ctx, r.ID, kind, sha); err == nil || !strings.Contains(err.Error(), "no automation run") {
			t.Fatalf("%q: %v", kind, err)
		}
	}
	if _, err := f.s.RunAutomation(f.ctx, r.ID, "bump", "main"); err == nil {
		t.Fatal("no commit")
	}
	if _, err := f.s.RunAutomation(f.ctx, "none", "bump", sha); err == nil {
		t.Fatal("an unknown request")
	}
	f.fold(r, requests.Folded, nil)
	for want := int64(1); want <= 2; want++ {
		gen, err := f.s.RunAutomation(f.ctx, r.ID, "bump", f.mergedSha(r.ID))
		if err != nil || gen != want {
			t.Fatalf("%d %v", gen, err)
		}
	}
	w := f.worktree(r.ID, apigen.ReleaseWorktreeKindAutomation.String())
	if !strings.HasPrefix(w.Path, "/workspace/auto/bump-") || w.Generation != 2 {
		t.Fatalf("%+v", w)
	}
	if err := f.s.Stop(f.ctx, r.ID, "bump"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Stop(f.ctx, r.ID, "other"); err != nil {
		t.Fatal(err)
	}
}

// Run passes on its ticker and at once when kicked, until its context
// ends; a request change on the bus kicks it.
func TestRunPassesWhenKicked(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan struct{})
	go func() { f.s.Run(ctx, time.Hour); close(done) }()
	kick := checkout.KickingBus{Bus: f.bus, Checkout: f.s}
	deadline := time.Now().Add(10 * time.Second)
	for f.view(r.ID).Volume == nil || f.view(r.ID).Volume.State.String() != apigen.ReleaseVolumeStateHeld.String() {
		if time.Now().After(deadline) {
			t.Fatal("never held")
		}
		if _, err := kick.Publish(ctx, eventOf(events.NameStateChanged)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	// A pass that fails is logged; Run goes on.
	f.s.DB.Close()
	ctx, cancel = context.WithTimeout(f.ctx, 50*time.Millisecond)
	defer cancel()
	f.s.Run(ctx, 10*time.Millisecond)
	if err := f.s.Pass(f.ctx); err == nil {
		t.Fatal("a pass on a closed database")
	}
}

// The platform's settings and the names a step's address is made of are
// checked.
func TestThePlatformIsChecked(t *testing.T) {
	good := checkout.NewPlatform("example.org")
	if err := good.Check(); err != nil || good.GithostURL != "https://githost.qits.example.org" {
		t.Fatal(err)
	}
	for _, p := range []checkout.Platform{
		checkout.NewPlatform(""),
		checkout.NewPlatform("example.org;x"),
		checkout.NewPlatform("Example.org"),
		{Domain: "example.org", GithostURL: "http://githost.qits.example.org"},
		{Domain: "example.org", GithostURL: "https://u:p@githost.qits.example.org"},
		{Domain: "example.org", GithostURL: "https://githost.qits.example.org/x"},
		{Domain: "example.org", GithostURL: "https://githost.qits.example.org?x=1"},
		{Domain: "example.org", GithostURL: "://"},
	} {
		if err := p.Check(); err == nil {
			t.Errorf("%+v passed", p)
		}
	}
	if _, err := good.RepositoryURL("qits", "../x"); err == nil {
		t.Fatal("a name with a path")
	}
	if u, err := good.RepositoryURL("qits", "qits-x"); err != nil || u != "https://githost.qits.example.org/git/qits/qits-x" {
		t.Fatal(u, err)
	}
	for _, b := range []string{"ticket/qits-1", "main", "rel/qx-rr-1/fold", "a.b_c-d"} {
		if !checkout.SafeBranch(b) {
			t.Errorf("%q refused", b)
		}
	}
	for _, b := range []string{"", "-x", ".x", "a..b", "a//b", "a/.b", "a/", "a.", "a.lock", "a.lock/b", "a b", "a;b", "$(x)", "ä"} {
		if checkout.SafeBranch(b) {
			t.Errorf("%q passed", b)
		}
	}
}

// A step superseded before its lease was known is found by its owner ref,
// or finished when qits-system never made one; while qits-system does not
// answer, it stays ENDING.
func TestAnEndingStepWithoutALease(t *testing.T) {
	parallel(t)
	for _, tc := range []struct {
		name     string
		ownerRef bool
		hasLease bool
	}{{"no owner ref", false, false}, {"no lease made", true, false}, {"lease found", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			r, _ := f.folded()
			f.pass()
			s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
			lease := *s.LeaseID
			if !tc.hasLease {
				f.sys.mu.Lock()
				delete(f.sys.leases, lease)
				f.sys.order = slices.DeleteFunc(f.sys.order, func(id string) bool { return id == lease })
				f.sys.mu.Unlock()
			}
			set := "lease_id = null"
			if !tc.ownerRef {
				set += ", owner_ref = null"
			}
			if _, err := f.s.DB.Exec(f.ctx, "update release_step_run set "+set+" where id = $1", s.ID); err != nil {
				t.Fatal(err)
			}
			f.setState(r.ID, requests.Withdrawn, nil)
			f.sys.findErr, f.sys.stepErr = errors.New("qits-system is down"), errors.New("qits-system is down")
			f.pass()
			if got := stepAt(f.steps(r.ID), s.ID); tc.ownerRef && got.State.String() != apigen.ReleaseStepStateEnding.String() {
				t.Fatalf("%+v", got)
			}
			f.sys.findErr = nil
			f.pass()
			f.sys.stepErr = nil
			f.pass()
			if tc.hasLease {
				if f.sys.ended[lease] != checkout.ReasonSuperseded {
					t.Fatalf("the found lease was not ended: %v", f.sys.ended)
				}
				f.sys.set(lease, system.Ended, nil, false)
				f.pass()
			}
			if got := stepAt(f.steps(r.ID), s.ID); got.State.String() != apigen.ReleaseStepStateSuperseded.String() {
				t.Fatalf("%+v", got)
			}
		})
	}
}

// A pass another replica holds is left to it.
func TestAHeldPassIsLeft(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	unlock, ok, err := pglock.For(f.s.DB).Try(f.ctx, "checkout-pass")
	if err != nil || !ok {
		t.Fatal(err)
	}
	f.pass()
	if f.view(r.ID).Volume != nil {
		t.Fatal("a volume asked for under another's lock")
	}
	unlock()
	f.pass()
	if f.view(r.ID).Volume == nil {
		t.Fatal("no volume")
	}
}

// A step is told the module prefix only where it is not the domain's
// (qits-4823): the environment of every other platform's steps stands.
func TestAStepIsToldAnotherModulePrefix(t *testing.T) {
	parallel(t)
	for prefix, told := range map[string]string{"": "", "qits.example.org": "", "qits.sources.example": "qits.sources.example"} {
		name := prefix
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.s.Platform.GoModulePrefix = prefix
			f.folded()
			f.pass()
			f.pass()
			env := f.sys.leaseList()[0].Env
			got, ok := env["QITS_GO_MODULE_PREFIX"]
			if got != told || ok != (told != "") || env["QITS_DOMAIN"] != "example.org" ||
				!strings.HasPrefix(env["GOPROXY"], "https://registry.qits.example.org/") {
				t.Errorf("prefix %q: told %q (%t) of %q", prefix, got, ok, env["QITS_DOMAIN"])
			}
		})
	}
}
