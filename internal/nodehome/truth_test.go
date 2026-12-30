package nodehome_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/nodehome/nodehometest"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// What nodes-control does and a simpler stand-in did not (qits-5342).

// A limit goes down only once that kills nothing, so after a step that left something in its
// container the larger one stays, for as long as the container is there. The next step has its
// memory all the same.
func TestAStepAfterALimitThatCannotGoDown(t *testing.T) {
	e := small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.resize(a, 6000)
	e.api.Use(a, 3500)
	e.resize(a, 0)
	if c := e.resize(b, 5000); has(c) || !strings.Contains(c.Detail, "no space available") {
		t.Errorf("another one while it counts: %+v", c)
	}
	e.resize(b, 0)
	e.resize(a, 3000)
	e.looks(time.Minute)
	if c := e.get(a); !has(c) || c.GrantedMB != 3000 {
		t.Errorf("the next step waits: %+v", c)
	}
	e.api.RestartAgent(n1)
	e.looks(time.Minute)
	if c := e.get(a); !has(c) {
		t.Errorf("after a start of the node's agent: %+v", c)
	}
	// Once it fits the memory goes on.
	e.resize(a, 0)
	e.resize(b, 7000)
	e.api.Use(a, 10)
	e.looks(time.Minute)
	if c := e.get(b); !has(c) {
		t.Errorf("the other one: %+v", c)
	}
}

// While an older change may still come into force nothing is certain.
func TestALimitBetweenTwoChangesIsNotCertain(t *testing.T) {
	e := small(t, 10000)
	b := e.request("rel-b") // the older one, so nothing is kept from it
	a := e.request("rel-a")
	e.resize(a, 6000)
	e.resize(b, 5000)
	e.api.Use(a, 3500)
	e.resize(a, 0)
	e.api.Slow = true
	if c := e.resize(a, 3000); has(c) {
		t.Errorf("before its node confirmed anything: %+v", c)
	}
	if e.look(); e.api.MemoryMB(a) != 6000 {
		t.Errorf("one more change before that: %d MB", e.api.MemoryMB(a))
	}
	e.api.Settle()
	if c := e.get(a); !has(c) {
		t.Errorf("confirmed: %+v", c)
	}
}

// What is only kept counts in the allotment of this service: it is given back when that is why
// another one waits, however much the node has free.
func TestKeptMemoryIsGivenBackForTheAllotment(t *testing.T) {
	e := small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.api.Allotment = 6000
	e.resize(a, 4000)
	e.resize(a, 0)
	if c := e.resize(b, 4000); has(c) {
		t.Fatalf("%+v", c)
	}
	if e.look(); e.api.MemoryMB(a) != 128 {
		t.Errorf("it keeps %d MB", e.api.MemoryMB(a))
	}
}

// A step after one that left much in its container begins as soon as the node confirms the
// limit that is there already, also while others wait for the memory (criterion 5).
func TestTheNextStepDoesNotWaitForALimitThatStays(t *testing.T) {
	e := small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.resize(a, 6000)
	e.resize(b, 5000)
	e.api.Use(a, 3500)
	e.resize(a, 0)
	if mb := e.api.MemoryMB(a); mb != 128 {
		t.Fatalf("another one waits, and it keeps %d MB", mb)
	}
	n := e.api.Count("memory")
	if c := e.resize(a, 3000); !has(c) {
		t.Errorf("at once: %+v", c)
	}
	for range 5 {
		e.look()
		if c := e.get(a); !has(c) {
			t.Errorf("later: %+v", c)
		}
	}
	if more := e.api.Count("memory") - n; more > 2 {
		t.Errorf("%d changes for one step", more)
	}
	// What was only kept for the next step goes to the one that waits once it can.
	e.api.Use(a, 10)
	e.resize(a, 0)
	e.looks(3 * time.Minute)
	if c := e.get(b); !has(c) || e.api.MemoryMB(a) != 128 {
		t.Errorf("the other one: %+v beside %d MB", c, e.api.MemoryMB(a))
	}
}

// Between steps nothing is changed while nobody waits, and a step that has enough begins at once.
func TestStepsKeepTheirLimit(t *testing.T) {
	e := small(t, 10000)
	e.hold("rel-a")
	a := e.start("rel-a", 1).ID
	n := e.api.Count("memory")
	step := func(mb, changes int) {
		t.Helper()
		if c := e.resize(a, mb); !has(c) || c.GrantedMB != mb && mb > 0 {
			t.Errorf("%d MB: %+v", mb, c)
		}
		if got := e.api.Count("memory") - n; got != changes {
			t.Errorf("%d MB: %d changes, want %d", mb, got, changes)
		}
	}
	for _, mb := range []int{1500, 0, 2000, 900} {
		step(mb, 0)
	}
	step(3000, 1)
	step(0, 1)
	e.pass(9 * time.Second)
	e.look()
	step(2500, 1)
	e.pass(time.Minute)
	step(0, 2)
	// What the last step needed stays for ten seconds more, and what only one before it did
	// is gone.
	for _, c := range []struct {
		after time.Duration
		mb    int
	}{{0, 2500}, {9 * time.Second, 2500}, {time.Second, 128}} {
		e.pass(c.after)
		e.look()
		if mb := e.api.MemoryMB(a); mb != c.mb {
			t.Errorf("%s later it has %d MB, want %d", c.after, mb, c.mb)
		}
	}
}

// What is only kept counts as free for a new request, and is given back for its container.
func TestKeptMemoryHoldsUpNobody(t *testing.T) {
	e := small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.resize(a, 8500)
	e.resize(a, 0)
	free := func() int {
		rooms, err := e.System().Room(t.Context(), false)
		e.ok(err)
		return rooms[0].FreeMB
	}
	if got := free(); got < 9000 {
		t.Errorf("%d MB are free for a new request", got)
	}
	if c := e.resize(b, 5000); e.api.MemoryMB(a) != 128 {
		t.Errorf("a step waits, and the other one keeps its memory: %+v", c)
	}
	e.look()
	if c := e.get(b); !has(c) {
		t.Errorf("%+v", c)
	}
	e.resize(b, 0)
	e.resize(a, 9000)
	e.resize(a, 0)
	e.force("rel-c")
	e.start("rel-c", 1)
	e.look()
	if mb := e.api.MemoryMB(a); mb != 128 {
		t.Errorf("a container waits, and the other one keeps %d MB", mb)
	}
	e.pass(2 * time.Minute) // without the stream it is asked for again only then
	if c := e.start("rel-c", 1); c.State != target.Running {
		t.Errorf("a container: %+v", c)
	}
}

// Another service that nodes-control refused memory gets back at once what is only kept, and
// nothing is kept while it waits. That this service itself waits is no reason.
func TestNothingIsKeptWhileAnotherServiceWaits(t *testing.T) {
	e := small(t, 10000)
	e.hold("rel-a")
	a := e.start("rel-a", 1).ID
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	defer func() { stop(); <-done }()
	soon := func(what string, mb int) {
		t.Helper()
		for range 100 {
			if e.api.MemoryMB(a) == mb {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s: %d MB", what, e.api.MemoryMB(a))
	}
	// asks is a step that begins: like one, it goes on once it has its memory. An ask that
	// comes while the loop serves the node is left to the loop, and is not answered at once.
	asks := func(what string, mb int) {
		t.Helper()
		e.resize(a, mb)
		soon(what, mb)
	}
	asks("a step", 4000)
	e.resize(a, 0)
	e.api.Refuse(nodehometest.Service)
	time.Sleep(500 * time.Millisecond)
	soon("kept", 4000)
	e.api.Refuse("dev-qits-workspaces-goservice", nodehometest.Service)
	soon("another one waits", 128)
	asks("a step while it waits", 3000)
	asks("after that step", 1000)
}

// What a container still has is not asked for again: only what is more has to be free.
func TestALimitThatWaitsCounts(t *testing.T) {
	e := small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.resize(a, 6000)
	e.api.Use(a, 3500)
	e.resize(b, 3000)
	e.resize(a, 0)
	// 1000 MB are free, and it has 6000.
	if c := e.resize(a, 8000); has(c) {
		t.Errorf("without room: %+v", c)
	}
	e.resize(b, 1500)
	e.pass(20 * time.Second)
	e.look()
	if c := e.get(a); !has(c) {
		t.Errorf("with room for the rest: %+v", c)
	}
	e.resize(a, 0)
	e.looks(time.Minute)
	n := e.api.Count("memory")
	e.looks(time.Minute)
	if more := e.api.Count("memory") - n; more > 0 {
		t.Errorf("a limit that waits was asked for %d more times", more)
	}
}

// One 503, as while nodes-control is deployed, costs one look and not the two minutes for
// which a refusal holds.
func TestAnAnswerOf503IsNoRefusal(t *testing.T) {
	unavailable := func(which string) func(string, string) error {
		told := false
		return func(call, _ string) error {
			if call != which || told {
				return nil
			}
			told = true
			return &nodescontrol.Problem{Status: 503, Code: "unavailable", Message: "the database does not answer"}
		}
	}
	e := setup(t)
	e.list("ws-proof")
	e.hold("rel-a")
	e.api.Before = unavailable("put")
	c, err := e.Containers().Start(t.Context(), spec("rel-a", 1))
	if err == nil && c.State == target.Running {
		t.Fatal("it was taken")
	}
	e.pass(10 * time.Second)
	c = e.start("rel-a", 1)
	if c.State != target.Running {
		t.Errorf("a container: %+v", c)
	}
	e.api.Before = unavailable("memory")
	e.resize(c.ID, 4000)
	e.pass(10 * time.Second)
	e.look()
	if c := e.get(c.ID); !has(c) {
		t.Errorf("memory: %+v", c)
	}
}

// Without the stream each container is read, and what changed meanwhile is known once it is back.
func TestTheStreamBreaksAndComesBack(t *testing.T) {
	e := small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.resize(a, 9000)
	e.resize(b, 7000)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { e.Run(ctx); close(done) }()
	defer func() { stop(); <-done }()
	soon := func(what string, f func() bool) {
		t.Helper()
		for range 100 {
			if f() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s did not come", what)
	}
	soon("the stream", func() bool {
		n := e.api.Count("get")
		e.get(a)
		return e.api.Count("get") == n
	})
	for range 3 {
		e.api.Break()
		n := e.api.Count("get")
		if e.get(a); e.api.Count("get") == n {
			t.Error("what the broken stream said last was used")
		}
		e.api.Mend()
	}
	e.api.Break()
	e.api.Lose(a)
	e.api.Mend()
	soon("the memory of the one that went", func() bool { return e.api.MemoryMB(b) == 7000 && has(e.get(b)) })
	if c := e.get(a); c.State != target.Ended {
		t.Errorf("one that went while nobody listened: %+v", c)
	}
}

// What is given up is ending first, for as long as its node is away.
func TestAnEndTakesAWhile(t *testing.T) {
	e := small(t, 10000)
	a, b := e.request("rel-a"), e.request("rel-b")
	e.resize(a, 9000)
	e.resize(b, 7000)
	e.api.Linger = true
	e.ok(e.System().ReleaseVolume(t.Context(), "rel-a"))
	e.looks(time.Minute)
	if c := e.get(b); has(c) || c.Detail == "" {
		t.Errorf("before the first one ended: %+v", c)
	}
	if dirs := e.files.Directories(); len(dirs) != 2 {
		t.Errorf("the directories %q", dirs)
	}
	e.api.Sweep()
	e.looks(3 * time.Minute)
	if c := e.get(b); !has(c) {
		t.Errorf("once it ended: %+v", c)
	}
}

// What waits for long is in the log, with the request and the reason, and once in a while only.
func TestTheLogSaysWhatWaits(t *testing.T) {
	e := setup(t)
	var mu sync.Mutex
	var out bytes.Buffer
	e.Logger = slog.New(slog.NewTextHandler(lockedWriter{&mu, &out}, &slog.HandlerOptions{Level: slog.LevelWarn}))
	take := func() string {
		mu.Lock()
		defer mu.Unlock()
		defer out.Reset()
		return out.String()
	}
	for i := range e.first.rooms {
		e.first.rooms[i].RequestsFree = 0
	}
	e.list("ws-proof")
	e.request("rel-a")
	e.request("rel-c")
	place := func() {
		if _, err := e.System().HoldVolume(t.Context(), "rel-b", nil); err == nil {
			t.Fatal("it got a place")
		}
	}
	e.api.Node(n1, "", 700)
	e.api.Linger, e.files.DeleteWaits = true, "the keeper is away"
	e.ok(e.System().ReleaseVolume(t.Context(), "rel-a"))
	place()
	e.look()
	if s := take(); s != "" {
		t.Errorf("at once: %s", s)
	}
	e.looks(6 * time.Minute)
	place()
	s := take()
	for _, want := range []string{"waits for a place", "request=rel-b", "ws-proof: ", "is still there", "request=rel-a", "the request left the node"} {
		if strings.Count(s, want) != 1 {
			t.Errorf("%q is there %d times in %s", want, strings.Count(s, want), s)
		}
	}
	e.api.Linger = false
	e.api.Sweep()
	e.api.Away(n1, true)
	e.looks(6 * time.Minute)
	s = take()
	for _, want := range []string{"is not deleted yet", "the keeper is away", "is away for nodes-control", "request=rel-c"} {
		if !strings.Contains(s, want) {
			t.Errorf("%q is not in %s", want, s)
		}
	}
	e.looks(6 * time.Minute)
	if s := take(); strings.Contains(s, "is not deleted yet") || strings.Contains(s, "is away for nodes-control") {
		t.Errorf("again: %s", s)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
