package events_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/live"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// liveSystem is a qits-system with the live stream and getLease, or, before deploy, an older one.
type liveSystem struct {
	*testing.T
	url string

	mu    sync.Mutex
	rows  map[string]leases.Lease
	hub   *live.Hub
	stop  context.CancelFunc
	dials int
}

func newLiveSystem(t *testing.T) *liveSystem {
	s := &liveSystem{T: t, rows: map[string]leases.Lease{}, stop: func() {}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { s.deploy(false) })
	s.url = srv.URL
	return s
}

func (s *liveSystem) deploy(stream bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stop()
	s.hub = nil
	if stream {
		ctx, stop := context.WithCancel(context.Background())
		s.hub, s.stop = live.NewHub(ctx, live.Options{}), stop
	}
}

func (s *liveSystem) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	hub := s.hub
	id, get := strings.CutPrefix(r.URL.Path, "/system/api/leases/")
	l, found := s.rows[id]
	if !get {
		s.dials++
	}
	s.mu.Unlock()
	switch {
	case get && found:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(l)
	case get || hub == nil:
		w.WriteHeader(http.StatusNotFound)
	default:
		_ = hub.Serve(w, r, live.Subscription{Sees: func(live.Frame) bool { return true },
			State: func(context.Context) (out []live.Frame, _ error) {
				s.mu.Lock()
				defer s.mu.Unlock()
				for _, l := range s.rows {
					if l.State.Live() {
						out = append(out, live.Frame{Kind: "lease", ID: l.ID, Row: l})
					}
				}
				return out, nil
			}})
	}
}

// put writes a lease; the open streams hear it.
func (s *liveSystem) put(l leases.Lease) {
	s.mu.Lock()
	s.rows[l.ID] = l
	hub := s.hub
	s.mu.Unlock()
	if hub != nil {
		hub.Publish(live.Frame{Kind: "lease", ID: l.ID, Row: l})
	}
}

// woken is what the loops of a process are told: "wake", then "release" when the release loop is too.
type woken struct {
	*testing.T
	told chan string
	log  *lockedBuffer
}

func (s *liveSystem) follow() *woken {
	c, err := leases.New(leases.Options{URL: s.url, Client: http.DefaultClient})
	if err != nil {
		s.Fatal(err)
	}
	w := &woken{T: s.T, told: make(chan string, 100), log: &lockedBuffer{}}
	ctx, cancel := context.WithCancel(s.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		events.FollowLeases(ctx, c, events.LeaseOptions{Logger: slog.New(slog.NewTextHandler(w.log, nil)),
			OnWake: func() { w.told <- "wake" }, OnReleaseWake: func() { w.told <- "release" }})
	}()
	s.Cleanup(func() { cancel(); <-done })
	return w
}

func (w *woken) want(why string, told ...string) {
	w.Helper()
	for _, want := range told {
		select {
		case got := <-w.told:
			if got != want {
				w.Fatalf("%s: told %s, want %s", why, got, want)
			}
		case <-time.After(10 * time.Second):
			w.Fatalf("%s: nothing was told, want %s", why, want)
		}
	}
}

func (w *woken) quiet(why string) {
	w.Helper()
	select {
	case got := <-w.told:
		w.Fatalf("%s: told %s", why, got)
	case <-time.After(300 * time.Millisecond):
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func lease(id string, slot leases.SlotType, state leases.LeaseState) leases.Lease {
	return leases.Lease{ID: id, OwnerRef: "ref-" + id, SlotType: slot, State: state}
}

func ptr[T any](v T) *T { return &v }

func TestEachStateOfALeaseWakes(t *testing.T) {
	s := newLiveSystem(t)
	s.deploy(true)
	w := s.follow()
	w.want("the stream is there", "wake", "release")
	l := lease("l-1", leases.SlotRelease, leases.StateQueued)
	for _, state := range []leases.LeaseState{leases.StateQueued, leases.StateGranted, leases.StateRunning} {
		l.State = state
		s.put(l)
		w.want(string(state), "wake")
	}
	w.quiet("a step's container moves no release")
	l.State, l.ExitCode = leases.StateExited, ptr(0)
	s.put(l)
	w.want("it exited", "wake", "release")
	l.State = leases.StateEnded
	s.put(l)
	w.want("it ended", "wake", "release")
	s.put(lease("l-2", leases.SlotImageBuild, leases.StateRunning))
	w.want("an image builds", "wake", "release")
}

// A step waits for the limit its container's runner applied. An ask, and a limit taken back, are what a
// pass did itself: they wake none (qits-4153).
func TestOnlyAnAppliedLimitWakes(t *testing.T) {
	s := newLiveSystem(t)
	l := lease("l-1", leases.SlotRelease, leases.StateRunning)
	l.ReleaseMemory, l.MemoryLimitBytes = ptr(0), ptr(int64(128*leases.MB))
	s.put(l)
	s.deploy(true)
	w := s.follow()
	w.want("the lease, and the stream is there", "wake", "wake", "release")

	l.ReleaseMemoryRequested, l.Detail = ptr(2000), "waits for 2000 MB"
	s.put(l)
	w.quiet("the ask")
	l.ReleaseMemory, l.ReleaseMemoryRequested, l.MemoryLimitBytes, l.Detail = ptr(2000), nil, nil, ""
	s.put(l)
	w.quiet("the grant, not applied yet")
	l.MemoryLimitBytes = ptr(int64(2000 * leases.MB))
	s.put(l)
	w.want("the applied limit", "wake")
	l.MemoryPeakBytes = ptr(int64(7))
	s.put(l)
	w.quiet("a figure")
	l.ReleaseMemory, l.MemoryLimitBytes = ptr(0), ptr(int64(128*leases.MB))
	s.put(l)
	w.quiet("the memory is given back")
}

// What happened while the stream was away wakes once it is back, a lease that is as it was does not, and
// an end nobody told is told.
func TestALostStreamLosesNoWake(t *testing.T) {
	s := newLiveSystem(t)
	s.put(lease("l-1", leases.SlotRelease, leases.StateRunning))
	s.deploy(true)
	w := s.follow()
	w.want("the lease, and the stream is there", "wake", "wake", "release")

	s.deploy(false)
	s.deploy(true)
	w.want("the stream is back", "wake", "release")
	w.quiet("the lease is as it was")

	s.deploy(false)
	ended := lease("l-1", leases.SlotRelease, leases.StateEnded)
	ended.ExitCode = ptr(1)
	s.put(ended)
	s.deploy(true)
	w.want("the stream is back, then the end it missed", "wake", "release", "wake", "release")
	w.quiet("no more")
	if log := w.log.String(); strings.Contains(log, "WARN") || strings.Contains(log, "ERROR") {
		t.Fatalf("a stream that comes back is no warning:\n%s", log)
	}
}

func TestAnOlderQitsSystemHasNoStream(t *testing.T) {
	s := newLiveSystem(t)
	w := s.follow()
	w.quiet("no stream")
	s.mu.Lock()
	dials := s.dials
	s.mu.Unlock()
	if log := w.log.String(); dials != 1 || strings.Contains(log, "WARN") || strings.Contains(log, "ERROR") {
		t.Fatalf("%d dials:\n%s", dials, log)
	}
}
