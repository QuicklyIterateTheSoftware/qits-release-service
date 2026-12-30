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

func newImageTokenFixture(t *testing.T) *imageTokenFixture {
	t.Helper()
	f := &imageTokenFixture{fixture: newFixture(t)}
	tgt := ownPipeline(t, f.fixture)
	f.dir = fakeBuilder(t, tgt, false, 0)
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
			f := newImageTokenFixture(t)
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

// A process is stopped after it stored the token of a build and
// before it started it: the next one starts it with a token of
// its own, and none is left.
func TestAnImageBuildCutOffBeforeItsStartLeavesNoToken(t *testing.T) {
	f := newImageTokenFixture(t)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	sb := ownBuilds(f.fixture)
	sb.System = startHook{f.s.System, cancel}
	_, _ = sb.Build(ctx, f.b)
	if ctx.Err() == nil {
		t.Fatal("no build was asked for")
	}
	f.restart()
	builtBy(t, f.fixture, ownBuilds(f.fixture), f.b)
	if n := len(ownRuns(f.tgt)); n != 1 {
		t.Fatalf("%d builds ran, want 1", n)
	}
	f.noneLeft()
}

// A process is stopped once the preparer runs its push of an image and
// before it stored that: the next one follows that push, with its token,
// and neither builds nor pushes twice.
func TestAnImagePushCutOffAfterItsStartIsTakenOver(t *testing.T) {
	f := newImageTokenFixture(t)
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

// A build that cannot start for now, as while the node's builder is exchanged, piles up no
// tokens however often it is asked for.
func TestAnImageBuildThatWaitsPilesUpNoTokens(t *testing.T) {
	f := newImageTokenFixture(t)
	sb := ownBuilds(f.fixture)
	f.broken.breakNext("RunBusy", 1<<20)
	for range 6 {
		if st, err := sb.Build(f.ctx, f.b); err != nil && !errors.Is(err, target.ErrNotReady) || st.State == checkout.ImageBuilt {
			t.Fatal(st, err)
		}
	}
	// The build's first ask, for its own container, keeps its token until the
	// build ended.
	if n := f.creds.liveCount(); n > 1 {
		t.Fatalf("%d tokens live after refused starts, want 1 at most", n)
	}
	f.broken.mu.Lock()
	f.broken.fail["RunBusy"] = 0
	f.broken.mu.Unlock()
	builtBy(t, f.fixture, sb, f.b)
	f.noneLeft()
}
