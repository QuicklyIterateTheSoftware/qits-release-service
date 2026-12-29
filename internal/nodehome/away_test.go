package nodehome_test

import (
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/nodehome/nodehometest"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// looks is d of looks, twenty seconds apart.
func (e *env) looks(d time.Duration) {
	e.t.Helper()
	for range int(d / (20 * time.Second)) {
		e.pass(20 * time.Second)
		e.look()
	}
}

// A node that is away for five minutes loses its requests (criterion 7): the volume is lost,
// which internal/checkout answers with a new one elsewhere. When the node is back the old
// container ends, before anybody could use it again.
func TestANodeThatIsAwayLosesItsRequests(t *testing.T) {
	e, ctx := setup(t), t.Context()
	e.list("ws-proof", "workstation")
	id := e.request("rel-a")
	e.resize(id, 3000)
	e.api.Away(n1, true)
	e.looks(4*time.Minute + 40*time.Second)
	if c := e.get(id); c.State != target.Running {
		t.Errorf("before five minutes: %+v", c)
	}
	if v := e.hold("rel-a"); v.TargetID != n1 {
		t.Errorf("before five minutes: %+v", v)
	}
	e.looks(time.Minute)
	if c := e.get(id); c.State != target.Ended {
		t.Errorf("after five minutes: %+v", c)
	}
	if _, err := e.System().HoldVolume(ctx, "rel-a", nil); !system.Lost(err) {
		t.Errorf("its volume: %v", err)
	}
	if _, err := e.Containers().Start(ctx, spec("rel-a", 1)); !system.Lost(err) {
		t.Errorf("a container on it: %v", err)
	}
	// What internal/checkout does then.
	e.ok(e.System().ReleaseVolume(ctx, "rel-a"))
	if v := e.hold("rel-a"); v.TargetID != n2 {
		t.Errorf("elsewhere: %+v", v)
	}
	second := e.start("rel-a", 2)
	if second.State != target.Running || second.TargetID != n2 {
		t.Errorf("elsewhere: %+v", second)
	}
	// The node comes back with the container of before still running.
	e.look()
	if live := e.api.Live(); !slices.Equal(live, []string{second.ID}) {
		t.Errorf("not given up: %q", live)
	}
	e.api.Away(n1, false)
	e.api.Sweep()
	e.looks(time.Minute)
	if e.api.Known(id) || !e.api.Known(second.ID) {
		t.Errorf("the old one is there: %v, the new one: %v", e.api.Known(id), e.api.Known(second.ID))
	}
	if dirs := e.files.Directories(); !slices.Equal(dirs, []string{n2 + " rel-a"}) {
		t.Errorf("the directories %q", dirs)
	}
	if c := e.get(second.ID); c.State != target.Running {
		t.Errorf("the new one: %+v", c)
	}
}

// What is not an absence of five minutes: short ones, times in which nobody looked or
// nodes-control did not answer, and a node whose step daemon still talks to this service.
func TestWhatIsNoAbsence(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(e *env, id string)
	}{
		{"two short ones", func(e *env, _ string) {
			for range 2 {
				e.api.Away(n1, true)
				e.looks(4 * time.Minute)
				e.api.Away(n1, false)
				e.look()
			}
		}},
		{"nobody looked meanwhile", func(e *env, _ string) {
			e.api.Away(n1, true)
			e.look()
			e.pass(time.Hour)
			e.look()
		}},
		{"nodes-control does not answer", func(e *env, _ string) {
			e.api.Before = func(string, string) error { return errors.New("connection refused") }
			for range 30 {
				e.pass(20 * time.Second)
				_ = e.Pass(e.t.Context())
			}
			e.api.Before = nil
			e.look()
		}},
		{"only the daemon of its preparer is connected", func(e *env, _ string) {
			e.files.PreparerID = map[string]string{n1: "prep"}
			e.conn["prep"] = true
			e.api.Away(n1, true)
			e.looks(10 * time.Minute)
		}},
		{"its daemon is connected", func(e *env, id string) {
			e.conn[id] = true
			e.api.Away(n1, true)
			e.looks(10 * time.Minute)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := setup(t)
			e.list("ws-proof")
			id := e.request("rel-a")
			c.do(e, id)
			if got := e.get(id); got.State != target.Running {
				t.Errorf("%+v", got)
			}
			if v := e.hold("rel-a"); v.TargetID != n1 {
				t.Errorf("%+v", v)
			}
		})
	}
}

// A container that is gone is asked for again, on the same files and under a new id; never is
// one that runs something else than what was asked for used.
func TestAGoneContainerIsAskedForAgain(t *testing.T) {
	for _, c := range []struct {
		name string
		do   func(e *env, id string)
		want string
	}{
		{"nodes-control does not have it", func(e *env, id string) { e.api.Lose(id) }, "does not have"},
		{"it was started anew", func(e *env, id string) { e.api.Set(id, func(c *nodescontrol.Container) { c.Generation++ }) }, "anew"},
		{"it exited", func(e *env, id string) {
			e.api.Set(id, func(c *nodescontrol.Container) { c.State, c.ExitCode = nodescontrol.StateExited, new(3) })
		}, "with code 3"},
		{"it needed too much", func(e *env, id string) {
			e.api.Set(id, func(c *nodescontrol.Container) { c.State, c.OutOfMemory = nodescontrol.StateExited, true })
		}, "memory"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := setup(t)
			e.list("ws-proof")
			id := e.request("rel-a")
			c.do(e, id)
			if got := e.get(id); got.State != target.Ended || !strings.Contains(got.Detail, c.want) {
				t.Errorf("%+v", got)
			}
			again := e.start("rel-a", 2)
			if again.ID == id || again.State != target.Running || again.TargetID != n1 {
				t.Errorf("again: %+v", again)
			}
			e.look()
			if live, dirs := e.api.Live(), e.files.Directories(); !slices.Equal(live, []string{again.ID}) || !slices.Equal(dirs, []string{n1 + " rel-a"}) {
				t.Errorf("the containers %q, the directories %q", live, dirs)
			}
		})
	}
}

// Containers that fail one after another fail the step at last: somebody has to look.
func TestContainersThatFailAgainAndAgain(t *testing.T) {
	e, ctx := setup(t), t.Context()
	e.list("ws-proof")
	e.hold("rel-a")
	var err error
	made := 0
	for n := 1; n < 20 && err == nil; {
		var c target.Container
		c, err = e.Containers().Start(ctx, spec("rel-a", n))
		if waits(err) != "" {
			err = nil
			e.pass(30 * time.Second)
			continue
		}
		if err == nil {
			made++
			e.api.Set(c.ID, func(c *nodescontrol.Container) { c.State = nodescontrol.StateFailed; c.Problem = new("no such image") })
			e.get(c.ID)
			n++
		}
	}
	refused, _ := errors.AsType[*target.RefusedError](err)
	if refused == nil || made != 3 || !strings.Contains(refused.Detail, "no such image") {
		t.Fatalf("after %d containers: %v", made, err)
	}
	// Whoever runs the step again gets new tries.
	if c := e.start("rel-a", 30); c.State != target.Running {
		t.Errorf("%+v", c)
	}
}

// What nodes-control will never take fails the step, and what it takes later waits.
func TestRefusalsOfAContainer(t *testing.T) {
	for _, c := range []struct {
		code  string
		after time.Duration
		fails bool
	}{
		{nodescontrol.CodeInvalidRequest, 0, true},
		{nodescontrol.CodeTooLarge, 0, true},
		{nodescontrol.CodeDirectoryRefused, 0, true},
		{nodescontrol.CodeNodeUnfit, 0, false},
		{nodescontrol.CodeNodeUnfit, 6 * time.Minute, true},
		{nodescontrol.CodeNodeUnfit, 4 * time.Minute, false},
		{nodescontrol.CodeNoSpace, time.Hour, false},
	} {
		t.Run(c.code+" "+c.after.String(), func(t *testing.T) {
			e := setup(t)
			e.list("ws-proof")
			e.hold("rel-a")
			e.api.Before = func(call, _ string) error {
				if call == "put" {
					return &nodescontrol.Problem{Status: 409, Code: c.code, Message: "not so"}
				}
				return nil
			}
			got, err := e.Containers().Start(t.Context(), spec("rel-a", 1))
			if c.after > 0 {
				e.pass(c.after)
				got, err = e.Containers().Start(t.Context(), spec("rel-a", 1))
			}
			refused, _ := errors.AsType[*target.RefusedError](err)
			if (refused != nil) != c.fails || !c.fails && (err != nil || got.State != target.Queued || got.Detail != "not so") {
				t.Errorf("%+v, %v", got, err)
			}
		})
	}
}

// A container that waited for memory for long does not fail at the first moment in which its node
// is away, nor when that lasts: then the request goes elsewhere. A node that is there and unfit
// has five minutes from when it was first so, and any other answer begins them anew.
func TestAnAbsenceAfterALongWait(t *testing.T) {
	e := setup(t)
	e.list("ws-proof")
	a := e.request("rel-a")
	e.hold("rel-b")
	e.resize(a, 19000)
	ask := func() (target.Container, error) {
		e.pass(2*time.Minute - time.Second)
		e.look()
		return e.Containers().Start(t.Context(), spec("rel-b", 1))
	}
	for range 10 {
		if c, err := ask(); err != nil || c.State != target.Queued || c.RoomMB != 2048 {
			t.Fatalf("while it waits: %+v, %v", c, err)
		}
	}
	e.api.Away(n1, true)
	for range 2 {
		e.pass(2 * time.Second)
		if c, err := ask(); err != nil || c.State != target.Queued || c.RoomMB != 0 {
			t.Errorf("a short absence: %+v, %v", c, err)
		}
	}
	e.api.Away(n1, false)
	// Now its Docker does not answer.
	unfit := true
	e.api.Before = func(call, _ string) error {
		if call == "put" && unfit {
			return &nodescontrol.Problem{Status: 409, Code: nodescontrol.CodeNodeUnfit, Message: "the node ws-proof cannot take it: it has no Docker that answers"}
		}
		return nil
	}
	for _, broken := range []bool{true, true, false, true, true, true} {
		e.pass(2 * time.Second)
		unfit = broken
		if c, err := ask(); err != nil || c.State != target.Queued {
			t.Fatalf("unfit %v: %+v, %v", broken, c, err)
		}
	}
	e.pass(2 * time.Second)
	_, err := ask()
	if refused, _ := errors.AsType[*target.RefusedError](err); refused == nil || !strings.Contains(refused.Detail, "no Docker") {
		t.Errorf("after more than five minutes: %v", err)
	}
	// The other way out: the node stays away.
	e.api.Before = nil
	e.api.Away(n1, true)
	e.looks(6 * time.Minute)
	if _, err := e.Containers().Start(t.Context(), spec("rel-b", 1)); !system.Lost(err) {
		t.Errorf("after a long absence: %v", err)
	}
}

// A half-dead node: nodes-control does not hear its agent, and its preparer still talks to this
// service. No request waits there for ever. One without a container goes after five minutes,
// one with a container after thirty, and one whose command the preparer has once that ended.
func TestAHalfDeadNode(t *testing.T) {
	e := setup(t)
	e.list("ws-proof", "workstation")
	a := e.request("rel-a")
	for i, key := range []string{"rel-b", "rel-step", "rel-push"} {
		e.force(key)
		e.exec(`insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, created_at, updated_at)
			values ($1, 'repo', 'p', 'r', $2, $1, 'f', 'main', 'PENDING', now(), now())`, key, i)
		e.exec(`insert into release_volume (request_id, work_key, state, due_at, created_at, updated_at) values ($1, $1, 'HELD', now(), now(), now())`, key)
	}
	e.exec(`insert into release_worktree (id, request_id, kind, name, path, branch, state, updated_at) values (1, 'rel-step', 'FOLD', 'fold', 'fold', 'f', 'BUILDING', now())`)
	e.exec(`insert into release_step_run (request_id, worktree_id, generation, position, phase, step, owner, sha, digest, state, owner_ref, attempt, created_at, updated_at)
		values ('rel-step', 1, 1, 1, 'publish', 'publish artifacts', 'PLATFORM', 's', 'd', 'RUNNING', 'step-1-1', 1, now(), now())`)
	e.exec(`insert into release_image_build (owner_ref, request_id, version, generation, name, lease_id, state, created_at, updated_at)
		values ('img-1', 'rel-push', '1', 1, 'n', 'imgp-1', 'BUILDING', now(), now()), ('img-2', 'rel-b', '1', 1, 'n', 'imgp-2', 'BUILDING', now(), now())`)
	// That of rel-b is in a preparer that does not talk.
	e.exec(`insert into release_daemon_step (lease_id, key, state) values ('prep', 'step-1-1', 'RUNNING'), ('prep', 'imgp-1', 'OFFERED'), ('silent', 'imgp-2', 'RUNNING')`)
	e.files.PreparerID = map[string]string{n1: "prep"}
	e.conn["prep"] = true
	e.api.Away(n1, true)
	at := func(key string) string {
		v, err := e.System().HoldVolume(t.Context(), key, nil)
		if system.Lost(err) {
			return "lost"
		}
		e.ok(err)
		return v.TargetID
	}
	want := func(when string, keys map[string]string) {
		t.Helper()
		for key, on := range keys {
			if got := at(key); got != on {
				t.Errorf("%s: %s is %s, want %s", when, key, got, on)
			}
		}
	}
	e.looks(4 * time.Minute)
	if _, err := e.Containers().Start(t.Context(), spec("rel-b", 1)); system.Lost(err) {
		t.Errorf("after four minutes: %v", err)
	}
	want("after four minutes", map[string]string{"rel-a": n1, "rel-b": n1, "rel-step": n1, "rel-push": n1})
	e.looks(2 * time.Minute)
	want("after six", map[string]string{"rel-a": n1, "rel-b": "lost", "rel-step": n1, "rel-push": n1})
	// It goes to a node that is there, and stays there.
	e.ok(e.System().ReleaseVolume(t.Context(), "rel-b"))
	want("then", map[string]string{"rel-b": n2})
	if c := e.start("rel-b", 2); c.State != target.Running || c.TargetID != n2 {
		t.Errorf("elsewhere: %+v", c)
	}
	e.looks(23 * time.Minute)
	want("after 29", map[string]string{"rel-a": n1, "rel-b": n2, "rel-step": n1, "rel-push": n1})
	e.looks(2 * time.Minute)
	want("after 31", map[string]string{"rel-a": "lost", "rel-b": n2, "rel-step": n1, "rel-push": n1})
	if c := e.get(a); c.State != target.Ended {
		t.Errorf("its container: %+v", c)
	}
	// Their five minutes begin when their commands ended.
	e.exec(`update release_daemon_step set state = 'EXITED', ended_at = now() where lease_id = 'prep'`)
	e.looks(4 * time.Minute)
	want("after the commands", map[string]string{"rel-step": n1, "rel-push": n1})
	e.looks(2 * time.Minute)
	want("and six minutes", map[string]string{"rel-step": "lost", "rel-push": "lost"})
}

// A command whose end nobody heard of holds its request only as long as one may run at most.
func TestACommandWithoutAnEndOnAHalfDeadNode(t *testing.T) {
	for ago, lost := range map[string]bool{"3 days": true, "10 minutes": false} {
		e := setup(t)
		e.list("ws-proof", "workstation")
		e.force("rel-a")
		e.exec(`insert into release_request (id, repo_id, project_id, short_slug, number, qualified_id, fold_branch, main_branch, state, created_at, updated_at)
			values ('rel-a', 'repo', 'p', 'r', 1, 'rel-a', 'f', 'main', 'PENDING', now(), now())`)
		e.exec(`insert into release_volume (request_id, work_key, state, due_at, created_at, updated_at) values ('rel-a', 'rel-a', 'HELD', now(), now(), now())`)
		e.exec(`insert into release_image_build (owner_ref, request_id, version, generation, name, lease_id, state, created_at, updated_at)
			values ('img-1', 'rel-a', '1', 1, 'n', 'imgp-1', 'BUILDING', now(), now())`)
		e.exec(`insert into release_daemon_step (lease_id, key, state, started_at, created_at) values ('prep', 'imgp-1', 'RUNNING', now() - $1::text::interval, now() - $1::text::interval)`, ago)
		e.files.PreparerID = map[string]string{n1: "prep"}
		e.conn["prep"] = true
		e.api.Away(n1, true)
		e.looks(6 * time.Minute)
		if _, err := e.System().HoldVolume(t.Context(), "rel-a", nil); system.Lost(err) != lost {
			t.Errorf("begun %s ago: %v", ago, err)
		}
	}
}

// What waits for memory on a half-dead node may go to one with room before that.
func TestAStepOnAHalfDeadNodeWaitsForRoom(t *testing.T) {
	e := setup(t)
	e.list("ws-proof")
	a := e.request("rel-a")
	e.conn[a] = true
	e.api.Away(n1, true)
	e.look()
	if c := e.resize(a, 6000); has(c) || c.RoomMB != 6000 {
		t.Errorf("%+v", c)
	}
}

// A place that is lost is told, also when the request has no container there.
func TestALostPlaceIsToldWithoutAContainer(t *testing.T) {
	e := setup(t)
	e.list("ws-proof")
	var log strings.Builder
	kicks := 0
	e.Logger, e.Kick = slog.New(slog.NewTextHandler(&log, nil)), func() { kicks++ }
	e.hold("rel-a")
	e.api.Away(n1, true)
	e.looks(4 * time.Minute)
	kicks = 0
	e.looks(2 * time.Minute)
	if n := strings.Count(log.String(), "away for too long"); n != 1 || kicks != 1 {
		t.Errorf("told %d times, %d kicks:\n%s", n, kicks, log.String())
	}
}

// No container is asked for on a node that is closed in qits-system: nodes-control does not
// know of those windows.
func TestNoContainerWhileANodeIsClosed(t *testing.T) {
	e := setup(t)
	e.list("ws-proof")
	e.hold("rel-a")
	e.first.targets[0].Quarantined = true
	if _, err := e.Containers().Start(t.Context(), spec("rel-a", 1)); waits(err) != "the node ws-proof is quarantined" {
		t.Errorf("%v", err)
	}
	if e.api.Count("put") != 0 {
		t.Error("it was asked for")
	}
	e.first.targets[0].Quarantined = false
	if c := e.start("rel-a", 1); c.State != target.Running {
		t.Errorf("%+v", c)
	}
}

// While requests of both homes are on a node it has a preparer of each: a request gets that of
// its home, and one of a node without requests is that of the home for new ones.
func TestPreparers(t *testing.T) {
	e, ctx := setup(t), t.Context()
	e.list("ws-proof")
	e.request("rel-a")
	e.api.Hold = false
	e.files.PreparerID = map[string]string{n1: "prep"}
	_, err := e.api.Put(ctx, "prep", nodescontrol.Request{Node: n1, MemoryMB: 512})
	e.ok(err)
	of := func(node, key string) string {
		c, err := e.Containers().PreparerOf(ctx, node, key)
		e.ok(err)
		return c.ID
	}
	if a, b, c, d := of(n1, "rel-a"), of(n1, "rel-old"), of(n1, ""), of(n2, ""); a != "prep" || b != "lease-preparer" || c != "prep" || d != "lease-preparer" {
		t.Errorf("%q %q %q %q", a, b, c, d)
	}
	all, err := e.Containers().Preparers(ctx)
	e.ok(err)
	if len(all) != 2 || all[1].ID != "prep" || all[1].State != target.Running || all[1].Root != "/work" {
		t.Errorf("%+v", all)
	}
	// It goes ahead of every request with its memory, and never below its own floor.
	if c := e.resize("prep", 3000); !has(c) {
		t.Errorf("%+v", c)
	}
	e.resize("prep", 0)
	e.pass(time.Minute)
	if e.look(); e.api.MemoryMB("prep") != 512 {
		t.Errorf("%d MB", e.api.MemoryMB("prep"))
	}
	// Without nodes-control the ones in leases go on.
	e.api.Before = func(string, string) error { return errors.New("connection refused") }
	if all, err := e.Containers().Preparers(ctx); err != nil || len(all) != 2 || all[0].State != target.Running {
		t.Errorf("%+v, %v", all, err)
	}
	e.api.Before = nil
	// One that is being exchanged takes no command, and is still the one where a command
	// that began before is looked for.
	e.files.Replacing = true
	if c, err := e.Containers().PreparerOf(ctx, n1, "rel-a"); err != nil || c.ID != "prep" || c.Home != target.AtNodesControl || c.State != target.Queued || c.Detail != target.ReplacingDetail {
		t.Errorf("%+v, %v", c, err)
	}
	if c, err := e.Containers().PreparerOf(ctx, n1, "rel-old"); err != nil || c.ID != "lease-preparer" || c.Home != "" {
		t.Errorf("%+v, %v", c, err)
	}
	e.ok(e.Containers().SyncPreparer(ctx, false))
	if e.files.Synced() != 1 {
		t.Error("the preparers were not looked after")
	}
}

// Which nodes are there: for one with requests here nodes-control says it.
func TestOnline(t *testing.T) {
	e, ctx := setup(t), t.Context()
	e.first.online = map[string]time.Time{n3: e.now()}
	e.list("ws-proof")
	e.request("rel-a")
	e.look()
	since := e.now()
	online := func() map[string]time.Time {
		on, err := e.Containers().Online(ctx)
		e.ok(err)
		return on
	}
	if on := online(); len(on) != 2 || !on[n1].Equal(since) {
		t.Errorf("%v", on)
	}
	e.api.Away(n1, true)
	e.look()
	if on := online(); len(on) != 1 {
		t.Errorf("away: %v", on)
	}
	e.api.Away(n1, false)
	e.pass(time.Minute)
	e.look()
	if on := online(); !on[n1].Equal(since.Add(time.Minute)) {
		t.Errorf("back: %v", on)
	}
}

// A directory goes after the container that uses it, and the place after the directory.
func TestTheEndOfARequest(t *testing.T) {
	e, ctx := setup(t), t.Context()
	e.list("ws-proof")
	e.request("rel-a")
	e.files.DeleteWaits = "the preparer is away"
	e.ok(e.System().ReleaseVolume(ctx, "rel-a"))
	e.look()
	e.look()
	if live := e.api.Live(); len(live) != 0 || len(e.files.Directories()) != 1 {
		t.Errorf("the containers %q, the directories %q", live, e.files.Directories())
	}
	// The same request cannot come back to that node before.
	if _, err := e.System().HoldVolumeOn(ctx, "rel-a", n1, true, nil); !system.InUse(err) {
		t.Errorf("%v", err)
	}
	e.files.DeleteWaits = ""
	e.look()
	e.ok(e.nothingLeft())
	if v, err := e.System().HoldVolumeOn(ctx, "rel-a", n1, true, nil); err != nil || v.VolumeName != nodehome.Directory("rel-a") {
		t.Errorf("%+v, %v", v, err)
	}
}

// While the container is there its directory is, also on a node that is away.
func TestADirectoryStaysUnderItsContainer(t *testing.T) {
	e, ctx := setup(t), t.Context()
	e.list("ws-proof")
	e.request("rel-a")
	e.api.Away(n1, true)
	e.ok(e.System().ReleaseVolume(ctx, "rel-a"))
	e.look()
	e.look()
	if dirs := e.files.Directories(); len(dirs) != 1 {
		t.Errorf("the directories %q", dirs)
	}
	e.api.Away(n1, false)
	e.api.Sweep()
	e.look()
	e.ok(e.nothingLeft())
}

// A request whose answer was lost is looked for before it is made again: with a new token of
// its step daemon it would be another container.
func TestALostRequestIsLookedForFirst(t *testing.T) {
	e, ctx := setup(t), t.Context()
	e.list("ws-proof")
	e.hold("rel-a")
	e.api.After = func(call, _ string) error {
		if call == "put" {
			return nodehometest.ErrLost
		}
		return nil
	}
	if _, err := e.Containers().Start(ctx, spec("rel-a", 1)); waits(err) == "" {
		t.Fatal(err)
	}
	e.api.After = nil
	again := spec("rel-a", 1)
	again.Env["TOKEN"] = "another one"
	c, err := e.Containers().Start(ctx, again)
	if err != nil || c.State != target.Running || e.api.Generation(c.ID) != 1 || e.api.Count("put") != 1 {
		t.Errorf("%+v, %v; generation %d after %d requests", c, err, e.api.Generation(c.ID), e.api.Count("put"))
	}
}

// One that arrives after nodes-control said that it has no such container is given up too.
func TestARequestThatArrivesLate(t *testing.T) {
	e, ctx := setup(t), t.Context()
	e.list("ws-proof")
	e.hold("rel-a")
	id := ""
	e.api.Before = func(call, container string) error {
		if call == "put" {
			id = container
			return nodehometest.ErrLost
		}
		return nil
	}
	if _, err := e.Containers().Start(ctx, spec("rel-a", 1)); waits(err) == "" {
		t.Fatal(err)
	}
	e.api.Before = nil
	e.ok(e.System().ReleaseVolume(ctx, "rel-a"))
	e.look()
	if _, err := e.api.Put(ctx, id, nodescontrol.Request{Node: n1, MemoryMB: 2048}); err != nil {
		t.Fatal(err)
	}
	e.looks(2 * time.Minute)
	e.ok(e.nothingLeft())
}
