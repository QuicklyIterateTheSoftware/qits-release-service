package nodehome_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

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
	a := e.request("rel-a")
	e.resize(a, 6000)
	e.api.Use(a, 3500)
	e.resize(a, 0)
	if c := e.resize(a, 3000); has(c) {
		t.Errorf("at once: %+v", c)
	}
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
