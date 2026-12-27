package stepdaemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/coder/websocket"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
)

// Silence is how long a connection may bring nothing, neither a frame nor the
// answer to a ping, before the daemon gives it up: three heartbeats, as the
// door does (daemonhost).
const Silence = 3 * daemonproto.HeartbeatEvery

// maxPages is the most log pages that wait to be written; the door asks again
// for a page that did not come.
const maxPages = 16

// errSilent: a write into a dead connection succeeds as long as the kernel
// has room for it, so only what arrives says that the other end is there.
var errSilent = errors.New("the connection brought nothing, not even the answer to a ping")

// link is one connection. Everything the daemon says goes through its queue
// and is written by one goroutine: nobody holds Daemon.mu during a write, so
// a connection that takes no data holds up no step (qits-5505).
type link struct {
	c   *websocket.Conn
	log *slog.Logger
	// end ends the session, with why.
	end context.CancelCauseFunc
	// heard and wake hold one signal each.
	heard, wake chan struct{}

	mu     sync.Mutex
	frames [][]byte // in the order they were sent
	pages  [][]byte // after the frames
	beat   []byte   // before the frames
	begun  bool     // the first frame, the Hello, was taken: nothing goes before it
}

func newLink(c *websocket.Conn, log *slog.Logger, end context.CancelCauseFunc) *link {
	return &link{c: c, log: log, end: end, heard: make(chan struct{}, 1), wake: make(chan struct{}, 1)}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// send queues v; it never waits for the connection.
func (l *link) send(v any) {
	b, err := daemonproto.Encode(v)
	if err != nil {
		l.log.Warn("step daemon: a frame could not be encoded", "type", fmt.Sprintf("%T", v), "error", err)
		return
	}
	l.mu.Lock()
	switch v.(type) {
	case daemonproto.Heartbeat:
		l.beat = b
	case daemonproto.LogPage:
		if len(l.pages) == maxPages {
			l.mu.Unlock()
			l.log.Warn("step daemon: dropped a log page, the connection is too slow for them")
			return
		}
		l.pages = append(l.pages, b)
	default:
		l.frames = append(l.frames, b)
	}
	l.mu.Unlock()
	signal(l.wake)
}

func (l *link) next() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	pop := func(q *[][]byte) []byte {
		b := (*q)[0]
		(*q)[0] = nil
		*q = (*q)[1:]
		return b
	}
	switch {
	case l.begun && l.beat != nil:
		b := l.beat
		l.beat = nil
		return b
	case len(l.frames) > 0:
		l.begun = true
		return pop(&l.frames)
	case len(l.pages) > 0:
		return pop(&l.pages)
	}
	return nil
}

// write writes the queue until ctx ends; a frame that is not written within
// limit ends the session.
func (l *link) write(ctx context.Context, limit time.Duration) {
	for {
		b := l.next()
		if b == nil {
			select {
			case <-ctx.Done():
				return
			case <-l.wake:
			}
			continue
		}
		wctx, cancel := context.WithTimeout(ctx, limit)
		err := l.c.Write(wctx, websocket.MessageText, b)
		cancel()
		if err != nil {
			l.end(fmt.Errorf("a write failed: %w", err))
			return
		}
	}
}

// watch sends a heartbeat and a ping every beat, and ends the session when
// nothing was heard for silence. The door's websocket library answers a ping
// in every version; the heartbeat stays, as only a frame moves the door's own
// limit.
func (l *link) watch(ctx context.Context, beat, silence time.Duration) {
	tick := time.NewTicker(beat)
	defer tick.Stop()
	quiet := time.NewTimer(silence)
	defer quiet.Stop()
	pinging := make(chan struct{}, 1)
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.heard:
			quiet.Reset(silence)
		case <-quiet.C:
			select {
			case <-l.heard:
				quiet.Reset(silence)
				continue
			default:
			}
			l.end(fmt.Errorf("%w in %s", errSilent, silence))
			return
		case <-tick.C:
			l.send(daemonproto.Heartbeat{Type: daemonproto.TypeHeartbeat})
			select {
			case pinging <- struct{}{}:
				go func() {
					defer func() { <-pinging }()
					pctx, cancel := context.WithTimeout(ctx, silence)
					defer cancel()
					if l.c.Ping(pctx) == nil {
						signal(l.heard)
					}
				}()
			default:
			}
		}
	}
}
