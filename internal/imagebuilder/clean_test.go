package imagebuilder_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

func id(name string) string { return name + strings.Repeat("0", 25-len(name)) }

// record is a record made at and used last at the times given.
func record(name, description string, made, used time.Time, parents ...string) imagebuilder.Record {
	r := imagebuilder.Record{ID: id(name), Type: "regular", Size: 1 << 30, CreatedAt: made, LastUsedAt: &used, Description: description}
	for _, p := range parents {
		r.Parents = append(r.Parents, id(p))
	}
	return r
}

func (e *env) stored() []string {
	var out []string
	for _, r := range e.daemon.records {
		out = append(out, strings.TrimRight(r.ID, "0"))
	}
	slices.Sort(out)
	return out
}

// store is a builder that has the base image of the pins, one that nothing names
// any more, and the layers of a build of the open request a1 and of a2, which is over.
func (e *env) store() {
	e.t.Helper()
	e.request("a1", "lease-1", node)
	e.request("a2", "lease-2", node)
	e.exec(`update release_request set state = 'FINALIZED' where id = 'a2'`)
	e.up()
	old := e.clock.now().Add(-48 * time.Hour)
	e.daemon.records = []imagebuilder.Record{
		record("golang", "pulled from docker.io/library/golang:1.27@sha256:aa", old, old),
		record("node", "pulled from docker.io/library/node:20@sha256:bb", old, old),
	}
	for i, lease := range []string{"lease-2", "lease-1"} {
		e.clock.pass(10 * time.Minute)
		e.begin(lease, "b1", fmt.Sprintf("repo%d|.|Dockerfile|", i))
		e.clock.pass(time.Minute)
		at := e.clock.now()
		e.daemon.records = append(e.daemon.records, record("layer"+lease[6:], "RUN make "+lease, at, at, "golang"))
		e.clock.pass(time.Minute)
		e.end(lease, "b1")
	}
	e.clock.pass(10 * time.Minute)
}

func TestACleanUpKeepsWhatIsNeeded(t *testing.T) {
	for name, ahead := range map[string]time.Duration{"one clock": 0, "the node is ahead": 3 * time.Hour, "the node is behind": -3 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.daemon.ahead = ahead
			e.store()
			e.clean()
			if got := e.stored(); !slices.Equal(got, []string{"golang", "layer1"}) {
				t.Fatalf("%q stayed", got)
			}
			r := e.row()
			if r.CleanAskedAt != nil || r.CleanedAt == nil || r.CleanResult != "kept 2 layers, deleted 2 (2.0 GiB)" || r.DiskBytes != disk {
				t.Errorf("the builder says %+v", r)
			}
			// Nothing is owed: nothing is done.
			n := len(e.daemon.scripts)
			if e.clean(); len(e.daemon.scripts) != n {
				t.Error("a second clean-up ran")
			}
			// The end of the request frees its layers with the next one.
			e.exec(`update release_request set state = 'WITHDRAWN' where id = 'a1'`)
			e.exec(`update release_image_builder set clean_asked_at = now()`)
			if e.clean(); !slices.Equal(e.stored(), []string{"golang"}) {
				t.Errorf("%q stayed", e.stored())
			}
		})
	}
}

func TestWithoutPinsNothingIsDeleted(t *testing.T) {
	for name, without := range map[string]func(p *pins){
		"none":            func(p *pins) { p.err = errors.New("503") },
		"an empty list":   func(p *pins) { p.docker = nil },
		"the other empty": func(p *pins) { p.image = nil },
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			without(e.pins)
			e.store()
			e.clean()
			if len(e.daemon.pruned) != 0 || len(e.stored()) != 4 || !strings.HasPrefix(e.row().CleanResult, "nothing deleted") {
				t.Fatalf("%q was deleted; %s", e.daemon.pruned, e.row().CleanResult)
			}
			// They come: a clean-up follows by itself.
			e.pins.docker, e.pins.image, e.pins.err = []string{"qits/base:1"}, []string{"golang:1.27"}, nil
			e.clock.pass(time.Hour)
			e.converge()
			e.clean()
			if !slices.Equal(e.stored(), []string{"golang", "layer1"}) {
				t.Errorf("%q stayed", e.stored())
			}
			// They cannot be read any more: the last ones count.
			e.pins.err = errors.New("503")
			e.clock.pass(time.Hour)
			e.converge()
			e.exec(`update release_image_builder set clean_asked_at = now()`)
			if e.clean(); !slices.Equal(e.stored(), []string{"golang", "layer1"}) {
				t.Errorf("%q stayed", e.stored())
			}
		})
	}
}

func TestACleanUpLeavesWhatARunningBuildMayUse(t *testing.T) {
	// The build starts in the middle of the clean-up, after the look, and uses a layer
	// that was to go.
	for name, during := range map[string]func(e *env, f func()){
		"after the look":    func(e *env, f func()) { e.daemon.onLook = f },
		"between two looks": func(e *env, f func()) { e.daemon.onPrune = f },
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			e.store()
			var once sync.Once
			during(e, func() {
				once.Do(func() {
					at := e.clock.now()
					if _, _, err := e.s.BeginImageBuild(t.Context(), "lease-1", "b2", "repo1|.|Dockerfile|"); err != nil {
						t.Error(err)
					}
					i := slices.IndexFunc(e.daemon.records, func(r imagebuilder.Record) bool { return r.ID == id("node") })
					e.daemon.records[i].LastUsedAt = &at
					e.daemon.records[i].InUse = true
				})
			})
			e.clean()
			if !slices.Contains(e.stored(), "node") {
				t.Fatalf("%q stayed", e.stored())
			}
			if name == "after the look" && slices.Contains(e.daemon.pruned, id("node")) {
				t.Error("a layer in use was named for deletion")
			}
			// Also after BuildKit let go of it, as long as the build runs.
			i := slices.IndexFunc(e.daemon.records, func(r imagebuilder.Record) bool { return r.ID == id("node") })
			e.daemon.records[i].InUse = false
			e.exec(`update release_image_builder set clean_asked_at = now()`)
			if e.clean(); !slices.Contains(e.stored(), "node") {
				t.Fatalf("%q stayed", e.stored())
			}
		})
	}
}

func TestTwoProcessesDoNotCleanAtOnce(t *testing.T) {
	e := setup(t)
	e.store()
	second := e.process(secondPool(t, e.s.DB))
	running, most := 0, 0
	var mu sync.Mutex
	inside := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	e.daemon.onLook = func() {
		mu.Lock()
		running++
		most = max(most, running)
		mu.Unlock()
		once.Do(func() { close(inside); <-release })
		mu.Lock()
		running--
		mu.Unlock()
	}
	done := make(chan error, 1)
	go func() { done <- e.s.CleanOwed(t.Context()) }()
	<-inside
	// The daemon's mutex is held by the first look: a second one would wait here.
	if err := second.CleanOwed(t.Context()); err != nil {
		t.Error(err)
	}
	// A build does not wait for the clean-up either.
	if got := e.begin("lease-1", "b2", "x"); got == "" {
		t.Error("a build gets no builder while the store is cleaned")
	}
	e.end("lease-1", "b2")
	close(release)
	e.must(<-done)
	if most != 1 {
		t.Errorf("%d clean-ups at once", most)
	}
	// The build that ended meanwhile asked for one more.
	if e.row().CleanAskedAt == nil {
		t.Error("the clean-up after the last build was forgotten")
	}
}

func TestAFailedCleanUpIsTriedAgainLater(t *testing.T) {
	e := setup(t)
	e.store()
	e.daemon.fail = true
	if err := e.s.CleanOwed(t.Context()); err != nil {
		t.Fatal(err)
	}
	n := len(e.daemon.scripts)
	e.clean()
	if r := e.row(); len(e.daemon.scripts) != n || len(e.daemon.pruned) != 0 || !strings.Contains(r.CleanResult, "failed to dial") {
		t.Errorf("after a failure: %+v", r)
	}
	e.daemon.fail = false
	e.clock.pass(6 * time.Minute)
	if e.clean(); !slices.Equal(e.stored(), []string{"golang", "layer1"}) {
		t.Errorf("%q stayed", e.stored())
	}
	// Not connected to this process: another one does it.
	e.daemon.away = true
	e.exec(`update release_image_builder set clean_asked_at = now()`)
	n = len(e.daemon.scripts)
	if e.clean(); len(e.daemon.scripts) != n {
		t.Error("a builder that is not connected was asked")
	}
}

func TestAnUpdateKeepsWhatIsKnownOfTheStore(t *testing.T) {
	e := setup(t)
	e.store()
	e.clean()
	e.image = "registry/tools@sha256:2"
	e.converge()
	e.clock.pass(3 * time.Minute)
	e.converge()
	e.nodes.set("running")
	e.converge()
	e.exec(`update release_image_builder set clean_asked_at = now()`)
	e.clean()
	if e.nodes.count("put") != 2 || !slices.Equal(e.stored(), []string{"golang", "layer1"}) {
		t.Errorf("%q stayed after the update", e.stored())
	}
	if rows, err := store.Open(e.s.DB).ListSharedBuilds(t.Context(), e.row().ContainerID); err != nil || len(rows) != 1 {
		t.Errorf("the builds on record: %+v %v", rows, err)
	}
}
