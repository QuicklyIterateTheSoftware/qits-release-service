// Package stepdaemon is the step daemon of a release container (qits-5338):
// the client side of daemonproto's wire. It dials qits-release, says which
// steps it holds, runs the steps it is offered, each at most once for the
// life of its container, and reports what they do. It starts none while the
// node's runner waits to replace the node mirror (mirror.go).
//
// The container's first process (`sh -c "$QITS_RELEASE_STEP"`) execs it as
// `exec qits-release-service step-daemon`, so the container lives as long as
// the daemon does: it ends, and the container with it, only when it is
// stopped (SIGTERM, as at the container's end). A door that refuses its token
// it keeps dialling.
package stepdaemon

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// Connection settings.
const (
	// HandshakeTimeout bounds one dial.
	HandshakeTimeout = 5 * time.Second
	// ReadLimit is the largest frame read (a Run carries a script).
	ReadLimit = 16 << 20
	// BackoffBase and BackoffCap: a retry waits Base·2^min(n,6), at most Cap.
	BackoffBase = 500 * time.Millisecond
	BackoffCap  = 30 * time.Second
	// writeTimeout bounds one frame's write.
	writeTimeout = 10 * time.Second
)

// Daemon is one step daemon. The zero value is not usable: New fills the
// defaults.
type Daemon struct {
	URL, Token        string
	LeaseID, TargetID string
	Version           string
	// Spec is the mark of the preparer spec its container was made from.
	Spec string
	// State is the state directory (daemonproto.DefaultState).
	State string
	// Environ is the environment a step starts from: the daemon's own,
	// without its variables (Scrub).
	Environ []string
	// ShmRoot is where secret files go (/dev/shm); IsTmpfs says whether a
	// path is on a tmpfs, and on which filesystem it is.
	ShmRoot string
	IsTmpfs func(path string) (ok bool, fs string)
	// WorkRoot is the root of WorkKey directories (/work).
	WorkRoot string
	// MirrorDir is where the node's runner says what the node mirror does
	// (daemonproto.MirrorDir).
	MirrorDir string
	// MemoryEvents is the cgroup's memory.events.
	MemoryEvents string
	// Meter reads the usage counters each SampleEvery; nil measures nothing.
	Meter       *Meter
	SampleEvery time.Duration
	MaxRunning  int
	Grace       time.Duration
	Heartbeat   time.Duration
	// Silence is the package's Silence, WriteTimeout one frame's limit.
	Silence      time.Duration
	WriteTimeout time.Duration
	BackoffBase  time.Duration
	BackoffCap   time.Duration
	Client       *http.Client
	Log          *slog.Logger

	mu     sync.Mutex
	steps  map[string]*step
	sticky []sticky
	seq    int
	link   *link
	unsent []daemonproto.UsageSample // the samples taken with no connection
	wg     sync.WaitGroup            // the waiters of steps
	// mirrorSaid and mirrorless: what was logged of MirrorDir already.
	mirrorSaid map[string]bool
	mirrorless bool
}

// sticky is a frame re-sent after every reconnect until acknowledged.
type sticky struct {
	of, key string
	seq     int
	frame   any
}

// New is a daemon with every default set.
func New(url, token string) *Daemon {
	return &Daemon{
		URL: url, Token: token,
		State:        daemonproto.DefaultState,
		ShmRoot:      "/dev/shm",
		IsTmpfs:      IsTmpfs,
		WorkRoot:     "/work",
		MirrorDir:    daemonproto.MirrorDir,
		MemoryEvents: "/sys/fs/cgroup/memory.events",
		Meter:        NewMeter(),
		SampleEvery:  daemonproto.SampleEvery,
		MaxRunning:   daemonproto.MaxRunning,
		Grace:        daemonproto.CancelGrace,
		Heartbeat:    daemonproto.HeartbeatEvery,
		Silence:      Silence,
		WriteTimeout: writeTimeout,
		BackoffBase:  BackoffBase,
		BackoffCap:   BackoffCap,
		Client:       &http.Client{Transport: http.DefaultTransport.(*http.Transport).Clone()},
		Log:          slog.Default(),
		steps:        map[string]*step{},
	}
}

// Backoff is the wait before retry n (0 first).
func (d *Daemon) Backoff(n int) time.Duration {
	w := d.BackoffBase << min(n, 6)
	return min(w, d.BackoffCap)
}

// Serve recovers the state directory, then dials and serves until ctx ends;
// then it stops every running step (TERM, KILL after Grace) and returns.
func (d *Daemon) Serve(ctx context.Context) error {
	if err := d.Recover(); err != nil {
		return err
	}
	go d.measure(ctx)
	fails := 0
	for ctx.Err() == nil {
		connected, err := d.session(ctx)
		if ctx.Err() != nil {
			break
		}
		if connected {
			fails = 0
		}
		wait := d.Backoff(fails)
		fails++
		d.Log.Warn("step daemon: connection lost, retrying", "error", err, "in", wait.String())
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
	d.stopAll()
	return nil
}

// session is one connection: dial, Hello, the sticky frames, then frames
// until it breaks. connected says the dial succeeded.
func (d *Daemon) session(ctx context.Context) (connected bool, err error) {
	dctx, cancel := context.WithTimeout(ctx, HandshakeTimeout)
	h := http.Header{}
	h.Set("Authorization", "Bearer "+d.Token)
	c, resp, err := websocket.Dial(dctx, d.URL, &websocket.DialOptions{HTTPClient: d.Client, HTTPHeader: h})
	cancel()
	if err != nil {
		if resp != nil {
			// 401/403 too: the container stays up and the daemon keeps trying.
			return false, fmt.Errorf("the door answered %d", resp.StatusCode)
		}
		return false, err
	}
	defer c.CloseNow()
	c.SetReadLimit(ReadLimit)

	sctx, end := context.WithCancelCause(ctx)
	defer end(nil)
	l := newLink(c, d.Log, end)
	d.attach(l)
	defer d.detach(l)
	go l.write(sctx, d.WriteTimeout)
	go l.watch(sctx, d.Heartbeat, d.Silence)
	d.Log.Info("step daemon: connected", "url", d.URL)
	for {
		// The end of sctx closes the connection without a close handshake,
		// which a dead peer would not answer.
		_, b, err := c.Read(sctx)
		if err != nil {
			if cause := context.Cause(sctx); cause != nil {
				err = cause
			}
			return true, err
		}
		signal(l.heard)
		v, err := daemonproto.Decode(b)
		if err != nil {
			d.Log.Warn("step daemon: skipped a frame", "error", err)
			continue
		}
		d.handle(v)
	}
}

// attach queues Hello and the sticky frames, then makes l the connection
// every later frame goes to: all under mu, so nothing overtakes the Hello.
func (d *Daemon) attach(l *link) {
	d.mu.Lock()
	defer d.mu.Unlock()
	l.send(daemonproto.Hello{Type: daemonproto.TypeHello, LeaseID: d.LeaseID, TargetID: d.TargetID,
		Version: d.Version, Spec: d.Spec, Steps: d.heldLocked()})
	for _, s := range d.sticky {
		l.send(s.frame)
	}
	if len(d.unsent) > 0 {
		l.send(daemonproto.Usage{Type: daemonproto.TypeUsage, Samples: d.unsent})
		d.unsent = nil
	}
	d.link = l
}

func (d *Daemon) detach(l *link) {
	d.mu.Lock()
	if d.link == l {
		d.link = nil
	}
	d.mu.Unlock()
}

// sendLocked queues v on the connection, if there is one. Called with mu held.
func (d *Daemon) sendLocked(v any) {
	if d.link != nil {
		d.link.send(v)
	}
}

// stickLocked queues v as the sticky frame of (of, key), replacing one
// queued before, and sends it.
func (d *Daemon) stickLocked(of, key string, v any) {
	d.unstickLocked(of, key)
	d.seq++
	d.sticky = append(d.sticky, sticky{of: of, key: key, seq: d.seq, frame: v})
	d.sendLocked(v)
}

func (d *Daemon) unstickLocked(of, key string) {
	d.sticky = slices.DeleteFunc(d.sticky, func(s sticky) bool { return s.of == of && s.key == key })
}

// handle is one frame from qits-release.
func (d *Daemon) handle(v any) {
	switch f := v.(type) {
	case *daemonproto.Ack:
		d.mu.Lock()
		for _, k := range f.Keys {
			d.unstickLocked(f.Of, k)
		}
		d.mu.Unlock()
	case *daemonproto.Run:
		d.run(f)
	case *daemonproto.Cancel:
		d.cancel(f.Key)
	case *daemonproto.ReadLog:
		page := d.readLog(f)
		d.mu.Lock()
		d.sendLocked(page)
		d.mu.Unlock()
	case *daemonproto.Forget:
		d.forget(f.Key)
	default:
		d.Log.Warn("step daemon: skipped a frame it does not take", "type", fmt.Sprintf("%T", v))
	}
}

// heldLocked is every step held, by key.
func (d *Daemon) heldLocked() []daemonproto.Step {
	out := make([]daemonproto.Step, 0, len(d.steps))
	for _, s := range d.steps {
		out = append(out, s.report())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// stopAll TERMs every running step's group and waits up to Grace for them,
// then KILLs what is left.
func (d *Daemon) stopAll() {
	d.mu.Lock()
	var running []*step
	for _, s := range d.steps {
		if s.state == daemonproto.StateRunning && s.pid > 0 {
			running = append(running, s)
		}
	}
	d.mu.Unlock()
	for _, s := range running {
		signalGroup(s.pid, sigTERM)
	}
	deadline := time.NewTimer(d.Grace)
	defer deadline.Stop()
	for _, s := range running {
		select {
		case <-s.done:
			continue
		case <-deadline.C:
		}
		break
	}
	for _, s := range running {
		select {
		case <-s.done:
		default:
			signalGroup(s.pid, sigKILL)
		}
	}
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}
