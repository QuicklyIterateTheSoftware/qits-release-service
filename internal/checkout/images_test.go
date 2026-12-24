package checkout_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/imagepins"
)

// pinner answers a digest per image as the registry names it now.
type pinner struct {
	mu     sync.Mutex
	err    error
	digest map[string]string
	asked  map[string]int
}

func (p *pinner) Pin(_ context.Context, ref string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked[ref]++
	if p.err != nil {
		return "", p.err
	}
	name, _, _ := strings.Cut(ref, ":")
	return name + "@sha256:" + p.digest[name], nil
}

func (p *pinner) set(name, digest string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.digest[name] = digest
}

func (p *pinner) fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err = err
}

const (
	ciSlot = "qits/build-images/ci-slot"
	tools  = "qits/build-images/release-tools"
)

// A step's lease names its image by digest, so a runner that has an older
// image under the same tag pulls the new one (qits-3377). Every step of
// one request gets the digest its first step got, even when a new image
// is published while the request runs; a registry that does not answer
// leaves the step waiting, never started with the tag.
func TestAStepLeaseNamesItsImageByDigest(t *testing.T) {
	f := newFixture(t)
	old, published := strings.Repeat("a", 64), strings.Repeat("b", 64)
	p := &pinner{digest: map[string]string{ciSlot: old, tools: strings.Repeat("c", 64)}, asked: map[string]int{}}
	f.s.Images = p
	p.fail(errors.New("registry down"))
	r, _ := f.folded()
	f.pass()
	f.pass()
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout")
	if s.State.String() != apigen.ReleaseStepStateQueued.String() || s.LeaseID != nil ||
		!strings.Contains(detail(s.Detail), "Waiting for the registry to name the digest of the step's image: registry down") {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
	if n := len(f.sys.leaseList()); n != 0 {
		t.Fatalf("%d leases with no digest", n)
	}
	p.fail(nil)
	f.pass()
	if s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout"); s.State.String() != apigen.ReleaseStepStateLeased.String() {
		t.Fatalf("%+v", s)
	}
	if got := f.sys.leaseList()[0].Image; got != "registry.qits.example.org/"+ciSlot+"@sha256:"+old {
		t.Fatalf("checkout image %s", got)
	}
	// A new ci-slot is published while the request runs.
	p.set(ciSlot, published)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
	if got := f.sys.leaseList()[1].Image; got != "registry.qits.example.org/"+tools+"@sha256:"+strings.Repeat("c", 64) {
		t.Fatalf("tools image %s", got)
	}
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins", 0, false)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check migration versions", 0, false)
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check go module origins", 0, false)
	dep := f.sys.leaseList()[4]
	if dep.Image != "registry.qits.example.org/"+ciSlot+"@sha256:"+old {
		t.Fatalf("a later step of the request got another image: %s", dep.Image)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Two failed asks, then one that answered; never again for the request.
	if p.asked[ciSlot+":latest"] != 3 || p.asked[tools+":test"] != 1 {
		t.Fatalf("%v", p.asked)
	}
}

// A tag the registry no longer has (a pinned tools image it collected)
// does not come back by waiting: the step that names it fails, with the
// reason, and does not sit QUEUED with no lease (qits-3377, 2026-12-08).
func TestAStepWhoseImageIsGoneFails(t *testing.T) {
	f := newFixture(t)
	p := &pinner{digest: map[string]string{ciSlot: strings.Repeat("a", 64)}, asked: map[string]int{}}
	f.s.Images = p
	r, _ := f.folded()
	f.pass()
	f.pass()
	p.fail(fmt.Errorf("%w: HEAD x answered 404", imagepins.ErrNoImage))
	f.exit(r.ID, apigen.ReleaseWorktreeKindFold.String(), "checkout", 0, false)
	s := f.step(r.ID, apigen.ReleaseWorktreeKindFold.String(), "check lockfile origins")
	if s.State.String() != apigen.ReleaseStepStateFailed.String() || !strings.Contains(detail(s.Detail), "its image is not in the registry") {
		t.Fatalf("%+v %s", s, detail(s.Detail))
	}
	if w := f.worktree(r.ID, apigen.ReleaseWorktreeKindFold.String()); w.State.String() != checkout.Failed {
		t.Fatalf("%+v", w)
	}
}
