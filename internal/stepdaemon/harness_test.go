package stepdaemon

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

const testToken = "test-token-0123456789"

// door is qits-release's door in a test: every connection the daemon makes
// arrives on peers.
type door struct {
	srv      *httptest.Server
	peers    chan *peer
	reject   atomic.Int32 // how many dials still answer 401
	attempts atomic.Int32
	mu       sync.Mutex
	auth     []string
}

func newDoor(t *testing.T) *door {
	t.Helper()
	dr := &door{peers: make(chan *peer, 16)}
	dr.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dr.attempts.Add(1)
		dr.mu.Lock()
		dr.auth = append(dr.auth, r.Header.Get("Authorization"))
		dr.mu.Unlock()
		if r.URL.Path != daemonproto.Path {
			http.NotFound(w, r)
			return
		}
		if dr.reject.Load() > 0 {
			dr.reject.Add(-1)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		p := &peer{c: c, frames: make(chan any, 64), closed: make(chan struct{})}
		go p.read()
		dr.peers <- p
		<-p.closed
	}))
	t.Cleanup(dr.srv.Close)
	return dr
}

func (dr *door) url() string { return "ws" + strings.TrimPrefix(dr.srv.URL, "http") + daemonproto.Path }

func (dr *door) headers() []string {
	dr.mu.Lock()
	defer dr.mu.Unlock()
	return append([]string(nil), dr.auth...)
}

// accept is the daemon's next connection, its Hello read.
func (dr *door) accept(t *testing.T) (*peer, *daemonproto.Hello) {
	t.Helper()
	select {
	case p := <-dr.peers:
		t.Cleanup(p.close)
		f := p.next(t)
		h, ok := f.(*daemonproto.Hello)
		if !ok {
			t.Fatalf("the first frame is a %T, not a Hello", f)
		}
		return p, h
	case <-time.After(10 * time.Second):
		t.Fatal("the daemon did not connect")
		return nil, nil
	}
}

type peer struct {
	c      *websocket.Conn
	frames chan any
	closed chan struct{}
	once   sync.Once
}

func (p *peer) read() {
	defer p.close()
	for {
		_, b, err := p.c.Read(context.Background())
		if err != nil {
			return
		}
		v, err := daemonproto.Decode(b)
		if err != nil {
			continue
		}
		if _, hb := v.(*daemonproto.Heartbeat); hb {
			continue
		}
		p.frames <- v
	}
}

func (p *peer) close() {
	p.once.Do(func() {
		p.c.CloseNow()
		close(p.closed)
	})
}

func (p *peer) send(t *testing.T, v any) {
	t.Helper()
	b, err := daemonproto.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.c.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatalf("send: %v", err)
	}
}

func (p *peer) next(t *testing.T) any {
	t.Helper()
	select {
	case f := <-p.frames:
		return f
	case <-time.After(15 * time.Second):
		t.Fatal("no frame from the daemon")
		return nil
	}
}

// none says no frame arrives within d.
func (p *peer) none(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case f := <-p.frames:
		t.Fatalf("an unexpected frame: %#v", f)
	case <-time.After(d):
	}
}

// until reads frames until one of type T with key arrives.
func until[T any](t *testing.T, p *peer, key string) *T {
	t.Helper()
	for {
		f := p.next(t)
		if v, ok := f.(*T); ok && frameKey(f) == key {
			return v
		}
	}
}

// nextIs reads the next frame, which must be a T.
func nextIs[T any](t *testing.T, p *peer) *T {
	t.Helper()
	f := p.next(t)
	v, ok := f.(*T)
	if !ok {
		var want T
		t.Fatalf("the frame is %#v, not a %T", f, want)
	}
	return v
}

func frameKey(f any) string {
	switch v := f.(type) {
	case *daemonproto.Started:
		return v.Key
	case *daemonproto.Exited:
		return v.Key
	case *daemonproto.Refused:
		return v.Key
	case *daemonproto.LogPage:
		return v.Key
	}
	return ""
}

func run(key, script string) daemonproto.Run {
	return daemonproto.Run{Type: daemonproto.TypeRun, Key: key, Script: script}
}

func ack(of string, keys ...string) daemonproto.Ack {
	return daemonproto.Ack{Type: daemonproto.TypeAck, Of: of, Keys: keys}
}

func readLog(key string, offset int64) daemonproto.ReadLog {
	return daemonproto.ReadLog{Type: daemonproto.TypeReadLog, RequestID: "r-" + key, Key: key, Offset: offset}
}

// testDaemon is a daemon of the test's own directories.
func testDaemon(t *testing.T, url string) *Daemon {
	t.Helper()
	d := New(url, testToken)
	d.Meter = nil // the tests read every frame that comes
	d.State = filepath.Join(t.TempDir(), "state")
	d.WorkRoot = t.TempDir()
	d.MirrorDir = t.TempDir()
	shm, err := os.MkdirTemp("/dev/shm", "stepdaemon-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shm) })
	d.ShmRoot = shm
	d.Environ = Scrub(os.Environ())
	d.MemoryEvents = filepath.Join(t.TempDir(), "memory.events")
	d.Grace = time.Second
	d.BackoffBase, d.BackoffCap = 10*time.Millisecond, 100*time.Millisecond
	d.Heartbeat, d.Silence = time.Hour, time.Hour
	d.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		d.Log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return d
}

// serve runs d until the test ends.
func serve(t *testing.T, d *Daemon) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := d.Serve(ctx); err != nil {
			t.Errorf("serve: %v", err)
		}
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Error("the daemon did not stop")
		}
	})
}

func stepsByKey(h *daemonproto.Hello) map[string]daemonproto.Step {
	m := map[string]daemonproto.Step{}
	for _, s := range h.Steps {
		m[s.Key] = s
	}
	return m
}
