package imagebuilder_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// withSocket is a node whose builder runs and has the socket, with a release container of
// nodes-control that mounts it, box-1, and one that does not, box-2.
func withSocket(t *testing.T) *env {
	e := setup(t)
	e.request("a1", "box-1", node)
	e.request("a2", "box-2", node)
	e.boxes(e.s)
	e.up()
	return e
}

func (e *env) boxes(s *imagebuilder.Service) {
	s.WithSocket = func(context.Context, string) bool { return true }
	s.InRelease = func(_ context.Context, id string) (bool, bool, error) {
		return strings.HasPrefix(id, "box-"), id == "box-1", nil
	}
}

// exchange has the container of the builder requested with a new tools image. It is not
// running yet.
func (e *env) exchange(image string) {
	e.t.Helper()
	e.image = image
	e.converge()
	e.clock.pass(3 * time.Minute)
	e.converge()
	if e.nodes.last.Image != image {
		e.t.Fatalf("the builder was not exchanged: %q", e.nodes.last.Image)
	}
}

const waits, alone = "waits", "builds alone"

// asks is what a build in the container gets of s: it waits, builds alone, or an address.
func (e *env) asks(s *imagebuilder.Service, box, build string) string {
	e.t.Helper()
	at, _, err := s.BeginImageBuild(e.t.Context(), box, build, "x")
	switch {
	case errors.Is(err, target.ErrNotReady):
		return waits
	case errors.Is(err, target.ErrNoSharedBuilder):
		return alone
	}
	e.must(err)
	return at
}

func TestABuildWaitsWhileTheBuilderIsExchanged(t *testing.T) {
	e := withSocket(t)
	e.exchange("registry/tools@sha256:2")
	if got := e.asks(e.s, "box-1", "b1"); got != waits {
		t.Fatalf("a build in the exchange %s", got)
	}
	if got := e.asks(e.s, "box-2", "b1"); got != alone {
		t.Errorf("a build that has no socket %s", got)
	}
	// Another process, as after a restart, knows it too, and brings the builder back.
	s := e.process(e.s.DB)
	e.boxes(s)
	if got := e.asks(s, "box-1", "b1"); got != waits {
		t.Errorf("after a restart the build %s", got)
	}
	e.nodes.set(nodescontrol.StateRunning)
	e.must(s.Converge(t.Context()))
	if got := e.asks(s, "box-1", "b1"); got != imagebuilder.Shared {
		t.Fatalf("after the exchange the build gets %q", got)
	}
	e.must(s.EndImageBuild(t.Context(), "box-1", "b1"))
	// The next exchange is waited for as well.
	e.s = s
	e.clock.pass(time.Hour)
	e.exchange("registry/tools@sha256:3")
	if got := e.asks(s, "box-1", "b2"); got != waits {
		t.Errorf("in the next exchange a build %s", got)
	}
}

func TestABuildDoesNotWaitForABuilderThatStaysAway(t *testing.T) {
	e := withSocket(t)
	e.exchange("registry/tools@sha256:2")
	e.clock.pass(4 * time.Minute)
	// Each new start is no new wait.
	e.nodes.set(nodescontrol.StateFailed)
	e.converge()
	if got := e.asks(e.s, "box-1", "b1"); got != waits {
		t.Errorf("after 4 minutes a build %s", got)
	}
	e.clock.pass(time.Minute)
	e.nodes.set(nodescontrol.StateFailed)
	e.converge()
	if got := e.asks(e.process(e.s.DB), "box-1", "b1"); got == waits {
		t.Error("after 5 minutes a build still waits in another process")
	}
	if got := e.asks(e.s, "box-1", "b1"); got != alone {
		t.Errorf("after 5 minutes a build %s", got)
	}
}

func TestABuildDoesNotWaitForABuilderThatIsOffOrStopped(t *testing.T) {
	for name, change := range map[string]func(e *env){
		"stopped": func(e *env) { e.nodes.set(nodescontrol.StateStopped); e.converge() },
		"off":     func(e *env) { e.exchange("registry/tools@sha256:2"); e.disable() },
	} {
		t.Run(name, func(t *testing.T) {
			e := withSocket(t)
			change(e)
			if got := e.asks(e.s, "box-1", "b1"); got != alone {
				t.Errorf("a build %s", got)
			}
		})
	}
}

func TestAnExchangeGoesBeforeAnUnpacking(t *testing.T) {
	e := setup(t)
	e.built()
	e.daemon.hang = true
	// Another image is wanted. The exchange itself comes 2 minutes later.
	e.daemon.onWarm = func() { e.image = "registry/tools@sha256:2"; e.converge() }
	e.must(e.s.WarmUp(t.Context()))
	if e.daemon.cancelled != 1 || e.nodes.last.Image == e.image {
		t.Fatalf("it was cancelled %d times, and the builder is of %s", e.daemon.cancelled, e.nodes.last.Image)
	}
	e.daemon.hang, e.daemon.onWarm = false, nil
	if got := e.warm(); len(got) != 0 {
		t.Errorf("%q were unpacked right before the exchange", got)
	}
	e.clock.pass(3 * time.Minute)
	e.converge()
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	if got := e.warm(); len(got) != 3 {
		t.Errorf("%q were unpacked after the exchange", got)
	}
}

func TestAnUnpackingThatAnExchangeEndedIsNoFailure(t *testing.T) {
	e := setup(t)
	e.built()
	e.daemon.fail = true
	e.daemon.onWarm = func() {
		e.exchange("registry/tools@sha256:2")
		e.nodes.set(nodescontrol.StateRunning)
		e.converge()
	}
	e.must(e.s.WarmUp(t.Context()))
	if log := e.logs.String(); strings.Contains(log, "could not be unpacked") || !strings.Contains(log, `level=INFO msg="a base image is unpacked later"`) {
		t.Errorf("the log says %s", log)
	}
	e.daemon.fail, e.daemon.onWarm = false, nil
	// At once, and not an hour later.
	if got := e.warm(); len(got) != 3 {
		t.Errorf("%q were unpacked after the exchange", got)
	}
}

// A container keeps the mounts it was requested with, for all its builds.
func TestAContainerRequestedInAnExchangeGetsTheSocket(t *testing.T) {
	e := withSocket(t)
	is := func(when string, socket, ready bool) {
		t.Helper()
		if s, r := e.s.HasSocket(t.Context(), node), e.s.SocketReady(t.Context(), node); s != socket || r != ready {
			t.Errorf("%s: socket %v, ready %v; want %v, %v", when, s, r, socket, ready)
		}
	}
	is("before", true, true)
	e.exchange("registry/tools@sha256:2")
	is("in the exchange", true, false)
	e.nodes.set(nodescontrol.StateRunning)
	e.converge()
	is("after it", true, true)
	e.clock.pass(time.Hour)
	e.exchange("registry/tools@sha256:3")
	e.clock.pass(5 * time.Minute)
	e.nodes.set(nodescontrol.StateFailed)
	e.converge()
	is("when it stays away", false, false)
	e.disable()
	is("when it is off", false, false)
}

// The builder is to be exchanged and waits for its last build, which may take long: it has
// its old address yet. A build does not wait for that, and a container gets the socket. The
// 5 minutes of a build begin when the builder is really away.
func TestABuildDoesNotWaitForTheLastBuildsOfABuilder(t *testing.T) {
	e := withSocket(t)
	if got := e.asks(e.s, "box-1", "long"); got != imagebuilder.Shared {
		t.Fatalf("the long build gets %q", got)
	}
	e.exec(`insert into release_daemon_step (lease_id, key, state, build_seq, build_begun_at) values ('box-1', 'long', 'RUNNING', 1, now())`)
	e.image = "registry/tools@sha256:2"
	e.converge()
	e.clock.pass(63 * time.Minute)
	e.converge()
	e.converge()
	for range 3 {
		if got := e.asks(e.s, "box-1", "b1"); got != alone || !e.row().Exchanging || e.nodes.last.Image == e.image {
			t.Fatalf("while the last build runs another %s", got)
		}
		if !e.s.HasSocket(t.Context(), node) || e.s.SocketReady(t.Context(), node) {
			t.Error("while the last build runs a new container gets no socket, or the builder takes builds")
		}
		e.clock.pass(4 * time.Minute)
		e.converge()
	}
	e.must(e.s.EndImageBuild(t.Context(), "box-1", "long"))
	e.converge()
	if e.nodes.last.Image != e.image {
		t.Fatal("the builder was not exchanged after its last build")
	}
	e.clock.pass(4 * time.Minute)
	if got := e.asks(e.s, "box-1", "b2"); got != waits {
		t.Errorf("4 minutes after the builder went a build %s", got)
	}
}
