package checkout_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// imageTokenFixture is a ready fold with a release image to build, whose
// tokens each have a value of their own (qits-4733). Every start of a
// preparer's push with a token that was deleted fails the test: the
// registry refuses it.
type imageTokenFixture struct {
	*fixture
	b   checkout.ImageBuild
	dir string
}

func newImageTokenFixture(t *testing.T, noBuilder bool) *imageTokenFixture {
	t.Helper()
	f := &imageTokenFixture{fixture: newFixture(t)}
	tgt := ownPipeline(t, f.fixture)
	f.dir = fakeBuilder(t, tgt, noBuilder, 0)
	f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
	r, _ := f.folded()
	f.until("the fold is ready", f.all(r.ID, checkout.Ready))
	f.creds.mortal, f.creds.values = f.srv, map[string]string{}
	f.broken.refuses = func(e target.Exec) error {
		if auth := e.Env[checkout.RegistryAuthEnv]; auth != "" && !f.admits(auth) {
			t.Errorf("%s was started with a deleted token", e.ID)
		}
		return nil
	}
	f.b = ownImage(f.fixture, r)
	return f
}

// admits says whether the registry takes auth, a docker config: its token
// was issued and not deleted.
func (f *imageTokenFixture) admits(auth string) bool {
	f.t.Helper()
	var cfg struct {
		Auths map[string]struct{ Auth string }
	}
	if err := json.Unmarshal([]byte(auth), &cfg); err != nil {
		f.t.Fatal(err)
	}
	f.creds.mu.Lock()
	defer f.creds.mu.Unlock()
	for _, a := range cfg.Auths {
		raw, err := base64.StdEncoding.DecodeString(a.Auth)
		if err != nil {
			f.t.Fatal(err)
		}
		for id := range f.creds.live {
			if "token:"+f.creds.values[id] == string(raw) {
				return true
			}
		}
	}
	return false
}

func (f *imageTokenFixture) row() store.ReleaseImageBuild {
	f.t.Helper()
	row, err := f.q.GetImageBuild(f.ctx, ownerRefOf(f.t, f.fixture))
	if err != nil {
		f.t.Fatal(err)
	}
	return row
}

// noneLeft wants no token left once the image is done.
func (f *imageTokenFixture) noneLeft() {
	f.t.Helper()
	f.clock().add(checkout.OrphanAge + time.Second)
	f.pass()
	if n := f.creds.liveCount(); n != 0 {
		f.t.Fatalf("%d tokens left behind", n)
	}
}

// shared wants the one lease on the shared builder to run with a token that
// lives, ends it, and wants the image built with it and no token left.
func (f *imageTokenFixture) shared(sb *checkout.SystemImageBuilds) {
	f.t.Helper()
	f.until("the shared builder's lease is followed", func() bool {
		st, err := sb.Build(f.ctx, f.b)
		if err != nil || st.State != checkout.ImageBuilding {
			f.t.Fatalf("%+v %v", st, err)
		}
		return len(f.imageLeases()) > 0 && f.row().LeaseID != nil
	})
	f.clock().add(checkout.OrphanAge + time.Second)
	f.pass()
	ls := f.imageLeases()
	if len(ls) != 1 || !f.admits(ls[0].Env[checkout.RegistryAuthEnv]) {
		f.t.Fatalf("%d leases on the shared builder, the first with a token that lives: %v", len(ls), f.admits(ls[0].Env[checkout.RegistryAuthEnv]))
	}
	f.sys.set(f.sys.order[len(f.sys.order)-1], system.Exited, code(0), false)
	if st := doneBy(f.t, f.fixture, sb, f.b); st.State != checkout.ImageBuilt || len(f.imageLeases()) != 1 {
		f.t.Fatalf("%+v, %d leases", st, len(f.imageLeases()))
	}
	f.noneLeft()
}

// startHook runs before each start asked of the system under it.
type startHook struct {
	system.System
	before func()
}

func (h startHook) StartStep(ctx context.Context, l system.StepLease) (system.Lease, error) {
	h.before()
	if err := ctx.Err(); err != nil {
		return system.Lease{}, err
	}
	return h.System.StartStep(ctx, l)
}

// The service is replaced while the preparer's push of an image waits for
// release memory: only the old process knows it. The new one, which does
// not find it, asks the build anew with a new token and deletes the first.
// The old one never starts its push with that token, also when it was
// already on its way to the start: the release pass and the checkout pass
// have locks of their own.
func TestTwoProcessesHoldOneImagePush(t *testing.T) {
	parallel(t)
	for name, during := range map[string]bool{"before the old process's pass": false, "during the old process's pass": true} {
		t.Run("asked anew "+name, func(t *testing.T) {
			f := newImageTokenFixture(t, false)
			sb := ownBuilds(f.fixture)
			f.broken.starved = func() bool { return true }
			f.until("the old process holds the push", func() bool {
				if st, err := sb.Build(f.ctx, f.b); err != nil || st.State != checkout.ImageBuilding {
					t.Fatalf("%+v %v", st, err)
				}
				l := f.row().LeaseID
				return l != nil && strings.HasPrefix(*l, "imgp-")
			})
			first := *f.row().CredentialID
			old := f.s
			f.restart()
			fresh, freshBuilds := f.s, ownBuilds(f.fixture)
			anew := func() {
				if st, err := freshBuilds.Build(f.ctx, f.b); err != nil || st.State != checkout.ImageBuilding {
					t.Errorf("%+v %v", st, err)
				}
				if now := f.row().CredentialID; now == nil || *now == first {
					t.Error("the new process did not ask for the build anew")
				}
			}
			entered := false
			f.broken.starved = func() bool {
				if during && !entered {
					entered = true
					anew()
				}
				return false
			}
			if !during {
				anew()
			}
			f.s = old
			f.pass()
			if during && !entered {
				t.Fatal("the old process never came to the start of its push")
			}
			f.pass()
			f.s = fresh
			builtBy(t, f.fixture, freshBuilds, f.b)
			if n := len(builds(t, f.dir, "skopeo-args")); n != 1 {
				t.Fatalf("skopeo ran %d times, want 1", n)
			}
			f.noneLeft()
		})
	}
}

// The start of a build on the shared builder whose answer never came: the
// next ask, of the same process or of the one that replaced it, finds the
// running build, which keeps its token.
func TestASharedImageBuildWhoseAnswerNeverCameKeepsItsToken(t *testing.T) {
	parallel(t)
	for name, restart := range map[string]bool{"the same process": false, "a new process": true} {
		t.Run(name, func(t *testing.T) {
			f := newImageTokenFixture(t, true)
			f.sys.answer = func() error { return errors.New("connection reset") }
			sb := ownBuilds(f.fixture)
			f.until("the shared builder builds", func() bool {
				_, _ = sb.Build(f.ctx, f.b)
				return len(f.imageLeases()) > 0
			})
			f.sys.answer = nil
			if restart {
				f.restart()
				sb = ownBuilds(f.fixture)
			}
			f.shared(sb)
		})
	}
}

// A process is stopped after it stored the token of a build on the shared
// builder and before it started it: the next one starts it with a token of
// its own, and none is left.
func TestAnImageBuildCutOffBeforeItsStartLeavesNoToken(t *testing.T) {
	f := newImageTokenFixture(t, true)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	sb := ownBuilds(f.fixture)
	sb.System = startHook{f.s.System, cancel}
	_, _ = sb.Build(ctx, f.b)
	if ctx.Err() == nil {
		t.Fatal("no build was asked for")
	}
	f.restart()
	f.shared(ownBuilds(f.fixture))
}

// A process that lost its lock is about to start a build on the shared
// builder when another one asks for it anew: it does not start it with the
// token the other one replaced.
func TestAProcessThatLostItsLockStartsNoImageBuildWithAReplacedToken(t *testing.T) {
	f := newImageTokenFixture(t, true)
	sb := ownBuilds(f.fixture)
	// The container is known to have no builder: the next ask goes to the
	// shared one at once.
	f.until("the own build found no builder", func() bool {
		_, _ = sb.Build(f.ctx, f.b)
		return len(f.imageLeases()) > 0
	})
	f.b.Name = "qits/y"
	before := len(f.imageLeases())
	old := ownBuilds(f.fixture)
	fresh := ownBuilds(f.fixture)
	cut, stop := context.WithCancel(f.ctx)
	defer stop()
	other := ownBuilds(f.fixture)
	other.System = startHook{f.s.System, stop}
	entered := false
	old.System = startHook{f.s.System, func() {
		if !entered {
			entered = true
			// The other process stores its token, and is not yet at its start.
			_, _ = other.Build(cut, f.b)
		}
	}}
	if st, err := old.Build(f.ctx, f.b); err != nil || st.State != checkout.ImageBuilding || !entered {
		t.Fatalf("%+v %v, entered %v", st, err, entered)
	}
	if n := len(f.imageLeases()); n != before {
		t.Fatalf("%d builds started with a replaced token", n-before)
	}
	if st, err := fresh.Build(f.ctx, f.b); err != nil || st.State != checkout.ImageBuilding {
		t.Fatalf("%+v %v", st, err)
	}
	ls := f.imageLeases()
	if len(ls) != before+1 || !f.admits(ls[before].Env[checkout.RegistryAuthEnv]) {
		t.Fatalf("%d leases, want one more than %d, with a token that lives", len(ls), before)
	}
}

// A process is stopped once the preparer runs its push of an image and
// before it stored that: the next one follows that push, with its token,
// and neither builds nor pushes twice.
func TestAnImagePushCutOffAfterItsStartIsTakenOver(t *testing.T) {
	f := newImageTokenFixture(t, false)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	f.broken.after = func() error {
		for _, ran := range f.tgt.Ran() {
			if strings.HasPrefix(ran.ExecID, "imgp-") {
				cancel()
			}
		}
		return nil
	}
	sb := ownBuilds(f.fixture)
	f.until("the push runs", func() bool {
		_, _ = sb.Build(ctx, f.b)
		return ctx.Err() != nil
	})
	f.broken.after = nil
	f.restart()
	builtBy(t, f.fixture, ownBuilds(f.fixture), f.b)
	if n, m := len(ownRuns(f.tgt)), len(builds(t, f.dir, "skopeo-args")); n != 1 || m != 1 {
		t.Fatalf("%d builds and %d pushes ran, want 1 and 1", n, m)
	}
	f.noneLeft()
}

// Each ask of a build that the shared builder refuses for now, such as for
// want of room, takes its token back: a long wait piles none up.
func TestARefusedImageBuildPilesUpNoTokens(t *testing.T) {
	f := newImageTokenFixture(t, true)
	sb := ownBuilds(f.fixture)
	f.sys.startErr = system.Refusal("createLease", 409, "NO_CAPACITY")
	f.until("the shared builder refuses the build", func() bool {
		_, err := sb.Build(f.ctx, f.b)
		return system.Refused(err)
	})
	for range 5 {
		if _, err := sb.Build(f.ctx, f.b); !system.Refused(err) {
			t.Fatal(err)
		}
	}
	// The build's first ask, for its own container, keeps its token until the
	// build ended.
	if n := f.creds.liveCount(); n > 1 {
		t.Fatalf("%d tokens live after refused starts, want 1 at most", n)
	}
	f.sys.startErr = nil
	f.shared(sb)
}
