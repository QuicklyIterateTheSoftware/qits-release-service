// Package daemonhost is qits-release's side of the step daemon's wire
// (qits-5338, internal/daemonproto): the door GET /release/daemon that a
// release container's daemon dials, the connections by lease, and what the
// daemon reports, kept in release_daemon_step.
//
// The door admits any caller the guard admits (the lease's token carries no
// platform role) and then only the subject of a token this service minted
// for a daemon (release_daemon_token). A request container's token is bound
// to that container's lease; the preparers' one token to the lease the
// daemon names in its Hello, which must be a live standing preparer.
//
// Each connection's frames are handled one at a time. Started, Exited and
// Refused are sticky on the daemon's side: each is written idempotently and
// acknowledged once it is stored. A Hello reconciles the lease's rows with
// what the daemon holds. Forget is sent to an image builder only (a step's log lives as long as
// its container).
package daemonhost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
	"qits.wohlben.eu/qits-release-service/internal/usage"
)

// PreparerOwnerRef is the owner ref of the one token every standing
// preparer's daemon presents.
const PreparerOwnerRef = "preparer"

// The states of a release_daemon_step row.
const (
	Offered   = "OFFERED"
	Running   = "RUNNING"
	Exited    = "EXITED"
	Cancelled = "CANCELLED"
	Lost      = "LOST"
)

// ReadLimit is the largest frame read: a LogPage of PageBytes, escaped.
const ReadLimit = 8 << 20

// detailMax bounds a detail the daemon reports, as stored.
const detailMax = 2000

// ErrNotConnected: no daemon of the lease is connected to this process.
var ErrNotConnected = errors.New("daemonhost: the step daemon is not connected")

// Hub holds the daemons' connections of this process.
type Hub struct {
	DB store.DBTX
	// Preparers answers the live standing preparers: a preparer's daemon
	// binds to one of them.
	Preparers func(ctx context.Context) ([]target.Container, error)
	Log       *slog.Logger
	// ReadTimeout drops a connection that sent nothing for that long;
	// 3×daemonproto.HeartbeatEvery when 0.
	ReadTimeout time.Duration
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// Lifetime ends every connection when it ends (the service stops): a
	// hijacked connection outlives the server's shutdown otherwise.
	Lifetime context.Context
	// OnEnded, when set, is called once a step's end is stored (an Exited
	// frame, or a Hello that reports it ended): the checkout follows it at
	// once, not at its next tick. Called on the connection's goroutine; it
	// must not block.
	OnEnded func(lease, key string)
	// OnConnected, when set, is called once a daemon is connected: the steps of
	// a container that just started wait for it (qits-5338), and so do commands
	// for an exchanged preparer (qits-5451). It must not block.
	OnConnected func()

	mu      sync.Mutex
	conns   map[string]*conn
	waiters map[string][]chan Outcome
	pages   map[string]chan daemonproto.LogPage
	seq     atomic.Int64
	// seen is when each lease's last connection ended, refusals why the door
	// refused each owner's daemon last (offering.go).
	seen     map[string]time.Time
	refusals map[string]string
	// binding is held by the connection that binds a lease: one at a time.
	binding map[string]chan struct{}
	// newest is the order of the newest connection bound per lease.
	newest map[string]int64
	order  atomic.Int64
}

type conn struct {
	ws *websocket.Conn
	// order is the connection's place among those accepted.
	order int64
	lease string
	peer  Peer
	// since is the database's time before the connection was accepted: an offer
	// stored earlier went to an older one.
	since time.Time
	// wmu is held by a write; also by what must be known in the order of the
	// writes: sent is the newest offer sent here, by key.
	wmu  sync.Mutex
	sent map[string]string
	// unstored: a frame of it could not be stored, so its rows may miss what
	// the daemon said.
	unstored atomic.Bool
	// samples wait to be stored; only the goroutine that reads ws has them.
	samples []daemonproto.UsageSample
	// heard counts the frames that arrived.
	heard atomic.Int64
	// over is closed once no answer can come here any more: the connection
	// ended or is no longer its lease's (qits-5578). By then the hub does not
	// hold it.
	over     chan struct{}
	overOnce sync.Once
}

func (c *conn) gone() { c.overOnce.Do(func() { close(c.over) }) }

// Conn is a daemon's connection.
type Conn = conn

// Peer is what a connected daemon said of its container.
type Peer struct {
	// Spec is Hello.Spec, "" when the daemon named none.
	Spec string
	// At is when it connected.
	At time.Time
}

// Outcome is the daemon's answer to an offered Run: one of the frames.
type Outcome struct {
	Started *daemonproto.Started
	Exited  *daemonproto.Exited
	Refused *daemonproto.Refused
}

func (h *Hub) log() *slog.Logger {
	if h.Log != nil {
		return h.Log
	}
	return slog.Default()
}

func (h *Hub) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Hub) readTimeout() time.Duration {
	if h.ReadTimeout > 0 {
		return h.ReadTimeout
	}
	return 3 * daemonproto.HeartbeatEvery
}

func (h *Hub) q() *store.Queries { return store.Open(h.DB) }

func stepKey(lease, key string) string { return lease + "/" + key }

// Connected says whether a daemon of lease is connected to this process.
func (h *Hub) Connected(lease string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conns[lease] != nil
}

// Peer is the connected daemon of lease; false when there is none.
func (h *Hub) Peer(lease string) (Peer, bool) {
	c := h.conn(lease)
	if c == nil {
		return Peer{}, false
	}
	return c.peer, true
}

func (h *Hub) conn(lease string) *conn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conns[lease]
}

// send writes one frame to lease's daemon.
func (h *Hub) send(ctx context.Context, lease string, frame any) error {
	c := h.conn(lease)
	if c == nil {
		return ErrNotConnected
	}
	return c.send(ctx, frame)
}

func (c *conn) send(ctx context.Context, frame any) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.write(ctx, frame)
}

// write writes one frame. Called with wmu held.
func (c *conn) write(ctx context.Context, frame any) error {
	b, err := daemonproto.Encode(frame)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageText, b)
}

// Conn is lease's connection now; nil when there is none.
func (h *Hub) Conn(lease string) *Conn { return h.conn(lease) }

// Offer sends run down c and waits at most wait for the daemon's Started,
// Exited or Refused. found is false when nothing came in time. offer is the id
// the step's row was stored with, after c was taken from Conn: so an offer in a
// row that a Hello finds is on an older connection, which its daemon left before
// it wrote the Hello, and is never taken any more (reconcile). It is sent once.
func (h *Hub) Offer(ctx context.Context, c *Conn, run daemonproto.Run, offer string, wait time.Duration) (Outcome, bool, error) {
	run.Type = daemonproto.TypeRun
	k := stepKey(c.lease, run.Key)
	ch := make(chan Outcome, 1)
	h.mu.Lock()
	if h.waiters == nil {
		h.waiters = map[string][]chan Outcome{}
	}
	h.waiters[k] = append(h.waiters[k], ch)
	h.mu.Unlock()
	defer h.unwait(k, ch)
	if !h.current(c) {
		return Outcome{}, false, ErrNotConnected
	}
	if err := c.sendOffer(ctx, run, offer); err != nil {
		return Outcome{}, false, err
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case o := <-ch:
		return o, true, nil
	case <-timer.C:
		return Outcome{}, false, nil
	case <-ctx.Done():
		return Outcome{}, false, ctx.Err()
	}
}

func (h *Hub) unwait(k string, ch chan Outcome) {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := slices.DeleteFunc(h.waiters[k], func(c chan Outcome) bool { return c == ch })
	if len(list) == 0 {
		delete(h.waiters, k)
	} else {
		h.waiters[k] = list
	}
}

func (h *Hub) notify(lease, key string, o Outcome) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ch := range h.waiters[stepKey(lease, key)] {
		select {
		case ch <- o:
		default:
		}
	}
}

func (c *conn) sendOffer(ctx context.Context, run daemonproto.Run, offer string) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := c.write(ctx, run); err != nil {
		return err
	}
	if c.sent == nil {
		c.sent = map[string]string{}
	}
	c.sent[run.Key] = offer
	return nil
}

// Cancel sends Cancel for key to lease's daemon.
func (h *Hub) Cancel(ctx context.Context, lease, key string) error {
	return h.send(ctx, lease, daemonproto.Cancel{Type: daemonproto.TypeCancel, Key: key})
}

// Forget has lease's daemon delete the log and files of an ended step, and deletes
// its row. Only for a container that lives much longer than what runs in it: an
// image builder (qits-5760).
func (h *Hub) Forget(ctx context.Context, lease, key string) error {
	if err := h.q().DeleteEndedDaemonStep(ctx, store.DeleteEndedDaemonStepParams{LeaseID: lease, Key: key}); err != nil {
		return err
	}
	return h.send(ctx, lease, daemonproto.Forget{Type: daemonproto.TypeForget, Key: key})
}

// answerWait is how long a log read waits for its page.
const answerWait = 10 * time.Second

// errOver: the connection was over before the page came.
var errOver = errors.New("daemonhost: the connection ended before the log page came")

// errNoAnswer: the daemon sent no page in time.
var errNoAnswer = errors.New("daemonhost: no answer to a log read")

// ReadLog asks lease's daemon for a page of key's log from offset, at most
// max bytes, and waits at most 10 s for it. A daemon does not send a page again
// after it reconnected, so when the connection ends or is replaced meanwhile,
// the lease's newer one is asked within the same 10 s; without one the answer is
// ErrNotConnected at once (qits-5578).
//
// A connection that brought nothing at all in 10 s after the question is
// dropped: the next read answers at once, until the daemon is back.
func (h *Hub) ReadLog(ctx context.Context, lease, key string, offset int64, max int) (daemonproto.LogPage, error) {
	timer := time.NewTimer(answerWait)
	defer timer.Stop()
	for asked := 0; ; asked++ {
		c := h.conn(lease)
		if c == nil {
			return daemonproto.LogPage{}, ErrNotConnected
		}
		heard := c.heard.Load()
		p, err := h.page(ctx, c, timer.C, func(id string) error {
			return c.send(ctx, daemonproto.ReadLog{Type: daemonproto.TypeReadLog, RequestID: id, Key: key, Offset: offset, Max: max})
		})
		switch {
		case errors.Is(err, errOver):
			continue
		case errors.Is(err, errNoAnswer):
			// Only a connection that had the whole time to answer is judged.
			if asked == 0 && c.heard.Load() == heard {
				h.dropSilent(c)
			}
			return daemonproto.LogPage{}, fmt.Errorf("daemonhost: the step daemon of %s did not answer a log read of %s in %s", lease, key, answerWait)
		}
		return p, err
	}
}

// dropSilent forgets c and closes it: it carries nothing any more. The daemon
// connects again once it notices.
func (h *Hub) dropSilent(c *conn) {
	h.mu.Lock()
	held := h.conns[c.lease] == c
	if held {
		delete(h.conns, c.lease)
		h.leftNow(c.lease)
	}
	h.mu.Unlock()
	if !held {
		return
	}
	c.gone()
	h.log().Info("a step daemon's connection was silent after a log read; it is dropped", "lease", c.lease)
	go c.ws.Close(websocket.StatusTryAgainLater, "it brought nothing, not even the answer to a log read")
}

// page waits for the page that ask asks for on c: until late, or errOver once c
// is over.
func (h *Hub) page(ctx context.Context, c *conn, late <-chan time.Time, ask func(id string) error) (daemonproto.LogPage, error) {
	id := strconv.FormatInt(h.seq.Add(1), 10)
	ch := make(chan daemonproto.LogPage, 1)
	h.mu.Lock()
	if h.pages == nil {
		h.pages = map[string]chan daemonproto.LogPage{}
	}
	h.pages[id] = ch
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.pages, id)
		h.mu.Unlock()
	}()
	if err := ask(id); err != nil {
		select {
		case <-c.over:
			return daemonproto.LogPage{}, errOver
		default:
			return daemonproto.LogPage{}, err
		}
	}
	select {
	case p := <-ch:
		return p, nil
	case <-late:
		return daemonproto.LogPage{}, errNoAnswer
	case <-c.over:
		select {
		case p := <-ch:
			// It came right before the end.
			return p, nil
		default:
			return daemonproto.LogPage{}, errOver
		}
	case <-ctx.Done():
		return daemonproto.LogPage{}, ctx.Err()
	}
}

// settleRefused finds out whether the daemon has the step key, of which it sent
// a Refused, and lets go of the step's row when it has not (qits-5338).
//
// A Refused alone does not say so: it comes again until it is acknowledged, and
// may be about an offer before the one the daemon has just taken. So the daemon
// is asked for the step's log, as every daemon answers: it takes the frames of
// a connection in their order, so its page tells what it holds after every
// offer sent here before the question; and its Started, sent before the page, is
// stored by then. An offer sent after the question has another id, which keeps
// the row. Without an answer the row stays: a Hello settles it, or the next
// offer.
func (h *Hub) settleRefused(ctx context.Context, c *conn, key string) { h.Settle(ctx, c, key, "") }

// Settle does that for any step whose row is OFFERED. offer is one that nobody
// sends any more; "" takes the newest one sent on c.
func (h *Hub) Settle(ctx context.Context, c *Conn, key, offer string) {
	timer := time.NewTimer(answerWait)
	defer timer.Stop()
	p, err := h.page(ctx, c, timer.C, func(id string) error {
		c.wmu.Lock()
		defer c.wmu.Unlock()
		if offer == "" {
			offer = c.sent[key]
		}
		if offer == "" {
			return errNoOffer
		}
		return c.write(ctx, daemonproto.ReadLog{Type: daemonproto.TypeReadLog, RequestID: id, Key: key, Max: 1})
	})
	if errors.Is(err, errNoOffer) {
		return
	}
	if err == nil && p.Missing && !c.unstored.Load() {
		err = h.unheld(ctx, c.lease, key, &offer)
	}
	if err != nil && ctx.Err() == nil {
		h.log().Info("it is not known whether a step daemon has a step; its row stays", "lease", c.lease, "step", key, "error", err)
	}
}

// errNoOffer: the step was not offered on this connection, so the Refused is
// about an older one, which the Hello has settled.
var errNoOffer = errors.New("daemonhost: not offered on this connection")

// unheld lets go of the row of a step that the daemon certainly has not: offer
// is the newest one that this is known of.
func (h *Hub) unheld(ctx context.Context, lease, key string, offer *string) error {
	if err := h.q().DeleteUnheldDaemonStep(ctx, store.DeleteUnheldDaemonStepParams{LeaseID: lease, Key: key, Offer: offer}); err != nil {
		return err
	}
	return h.q().UnholdDaemonStep(ctx, store.UnholdDaemonStepParams{LeaseID: lease, Key: key, Offer: offer})
}

// Drop closes lease's connection: its container ended.
func (h *Hub) Drop(lease string) {
	h.mu.Lock()
	c := h.conns[lease]
	delete(h.conns, lease)
	delete(h.newest, lease)
	delete(h.binding, lease)
	h.mu.Unlock()
	if c != nil {
		c.gone()
		go c.ws.Close(websocket.StatusNormalClosure, "the container ended")
	}
}

// bindLease waits until no other connection binds lease, and says whether one
// accepted after order was bound already. A daemon dials again only once it
// gave the connection before up, so an older Hello is out of date: what the
// daemon started since is not in it, and would be taken for lost (qits-5505).
func (h *Hub) bindLease(ctx context.Context, lease string, order int64) (release func(), stale bool, err error) {
	h.mu.Lock()
	if h.binding == nil {
		h.binding, h.newest = map[string]chan struct{}{}, map[string]int64{}
	}
	turn := h.binding[lease]
	if turn == nil {
		turn = make(chan struct{}, 1)
		h.binding[lease] = turn
	}
	h.mu.Unlock()
	select {
	case turn <- struct{}{}:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if stale = h.newest[lease] > order; !stale {
		h.newest[lease] = order
	}
	return func() { <-turn }, stale, nil
}

// current says whether c is its lease's connection.
func (h *Hub) current(c *conn) bool { return h.conn(c.lease) == c }

// ServeHTTP is the door: the guard in front of it has checked the bearer.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "the step daemon's door takes a WebSocket GET", http.StatusMethodNotAllowed)
		return
	}
	claims := auth.ClaimsFrom(r.Context())
	if claims == nil || claims.Subject == "" {
		http.Error(w, "bearer token required", http.StatusUnauthorized)
		return
	}
	row, err := h.q().GetDaemonTokenBySubject(r.Context(), claims.Subject)
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "the door admits a release container's step daemon only", http.StatusForbidden)
		return
	}
	if err != nil {
		h.log().Warn("the step daemon's token could not be read", "error", err)
		http.Error(w, "the door cannot check the token now", http.StatusServiceUnavailable)
		return
	}
	since, err := h.q().DatabaseTime(r.Context())
	if err != nil {
		http.Error(w, "the door cannot read its database now", http.StatusServiceUnavailable)
		return
	}
	order := h.order.Add(1)
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(ReadLimit)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if h.Lifetime != nil {
		stop := context.AfterFunc(h.Lifetime, cancel)
		defer stop()
	}
	h.serve(ctx, ws, row, order, since)
}

// refuse closes a connection with a reason the daemon logs.
func refuse(ws *websocket.Conn, code websocket.StatusCode, reason string) {
	if len(reason) > 120 {
		reason = reason[:120]
	}
	_ = ws.Close(code, reason)
}

func (h *Hub) read(ctx context.Context, ws *websocket.Conn) (any, error) {
	rctx, cancel := context.WithTimeout(ctx, h.readTimeout())
	defer cancel()
	_, b, err := ws.Read(rctx)
	if err != nil {
		return nil, err
	}
	return daemonproto.Decode(b)
}

func (h *Hub) serve(ctx context.Context, ws *websocket.Conn, row store.ReleaseDaemonToken, order int64, since time.Time) {
	at := h.now()
	first, err := h.read(ctx, ws)
	if err != nil {
		refuse(ws, websocket.StatusPolicyViolation, "no hello")
		return
	}
	hello, ok := first.(*daemonproto.Hello)
	if !ok {
		refuse(ws, websocket.StatusPolicyViolation, "the first frame is no hello")
		return
	}
	lease, code, why := h.bind(ctx, row, hello)
	h.admitted(row.OwnerRef, why)
	if why != "" {
		h.log().Info("a step daemon was refused", "owner_ref", row.OwnerRef, "hello_lease", hello.LeaseID, "reason", why)
		refuse(ws, code, why)
		return
	}
	c := &conn{ws: ws, order: order, lease: lease, since: since, peer: Peer{Spec: hello.Spec, At: at}, over: make(chan struct{})}
	defer func() {
		h.mu.Lock()
		if h.conns[lease] == c {
			delete(h.conns, lease)
		}
		h.mu.Unlock()
		c.gone()
		_ = ws.CloseNow()
		// The request's context has ended with the connection.
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		h.storeUsage(uctx, c)
	}()
	if err := c.send(ctx, daemonproto.Ack{Type: daemonproto.TypeAck, Hello: true}); err != nil {
		return
	}
	if !h.register(ctx, c, hello) {
		return
	}
	// Read after c is registered: Target.Cancel stores a cancel before it looks
	// for the connection, so one that this read misses is sent down c.
	h.sendCancels(ctx, c, 0)
	h.log().Info("a step daemon connected", "lease", lease, "version", hello.Version, "steps", len(hello.Steps))
	if h.OnConnected != nil {
		h.OnConnected()
	}
	defer h.left(lease)
	for {
		f, err := h.read(ctx, ws)
		if err == nil || errors.Is(err, daemonproto.ErrUnknown) {
			c.heard.Add(1)
		}
		if errors.Is(err, daemonproto.ErrUnknown) {
			h.log().Info("a step daemon sent a frame of an unknown type; skipped", "lease", lease, "error", err)
			continue
		}
		if err != nil {
			if websocket.CloseStatus(err) == -1 && ctx.Err() == nil {
				h.log().Info("a step daemon's connection ended", "lease", lease, "error", err)
			}
			return
		}
		if !h.current(c) {
			// A newer connection took over. What this one still brings was
			// not acknowledged, so it comes again there.
			return
		}
		if err := h.handle(ctx, c, f); err != nil {
			c.unstored.Store(true)
			h.log().Warn("a step daemon's frame could not be stored; it is sent again on the next connection", "lease", lease, "error", err)
		}
	}
}

// register reconciles the lease with c's Hello and makes c its connection;
// false when it refused c.
func (h *Hub) register(ctx context.Context, c *conn, hello *daemonproto.Hello) bool {
	stale, err := h.takeOver(ctx, c, hello)
	switch {
	case err != nil:
		h.log().Warn("a step daemon's hello could not be reconciled; it reconnects", "lease", c.lease, "error", err)
		refuse(c.ws, websocket.StatusTryAgainLater, "the hello could not be stored")
	case stale:
		h.log().Info("a step daemon's connection came late: it has a newer one", "lease", c.lease)
		refuse(c.ws, websocket.StatusPolicyViolation, newerConnection)
	}
	return err == nil && !stale
}

// newerConnection is why a connection is closed that another one replaced.
const newerConnection = "a newer connection of this lease"

func (h *Hub) takeOver(ctx context.Context, c *conn, hello *daemonproto.Hello) (stale bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, h.readTimeout())
	defer cancel()
	release, stale, err := h.bindLease(ctx, c.lease, c.order)
	if err != nil {
		return false, err
	}
	defer release()
	if stale {
		return true, nil
	}
	// Reconciled first, registered after: an offer made meanwhile waits for
	// the connection rather than being sent twice by the reconciliation.
	if err := h.reconcile(ctx, c, hello); err != nil {
		return false, err
	}
	h.mu.Lock()
	if h.conns == nil {
		h.conns = map[string]*conn{}
	}
	older := h.conns[c.lease]
	h.conns[c.lease] = c
	h.mu.Unlock()
	if older != nil {
		older.gone()
		go older.ws.Close(websocket.StatusPolicyViolation, newerConnection)
	}
	return false, nil
}

// bind is the lease the connection speaks for, or why it is refused.
func (h *Hub) bind(ctx context.Context, row store.ReleaseDaemonToken, hello *daemonproto.Hello) (string, websocket.StatusCode, string) {
	if row.OwnerRef == PreparerOwnerRef {
		if hello.LeaseID == "" {
			return "", websocket.StatusPolicyViolation, "a preparer's daemon names its lease (QITS_LEASE_ID)"
		}
		if h.Preparers == nil {
			return "", websocket.StatusTryAgainLater, "no preparers known"
		}
		live, err := h.Preparers(ctx)
		// One that is named is live, also when some could not be read (system.Partial).
		for _, p := range live {
			if p.ID == hello.LeaseID && p.State != target.Ended {
				return p.ID, 0, ""
			}
		}
		if err != nil {
			return "", websocket.StatusTryAgainLater, "the preparers cannot be read now"
		}
		return "", websocket.StatusPolicyViolation, "lease " + hello.LeaseID + " is no live standing preparer"
	}
	if row.LeaseID == nil || *row.LeaseID == "" {
		return "", websocket.StatusTryAgainLater, "the token's container is not recorded yet"
	}
	if hello.LeaseID != "" && hello.LeaseID != *row.LeaseID {
		return "", websocket.StatusPolicyViolation, "the token is lease " + *row.LeaseID + "'s, not " + hello.LeaseID + "'s"
	}
	return *row.LeaseID, 0, ""
}

// reconcile makes the lease's rows what the daemon holds. No step is sent from
// here: the checkout, which a connection wakes, offers those that wait again
// (Target.Run), and alone looks at whether the container may take them.
//
// What the Hello does not name, the daemon has not, and will not have: it reads
// one connection at a time, and wrote the Hello after it left the one before, so
// no offer sent there is taken any more. That holds for an offer stored before
// this connection was accepted. A later one may be on a newer connection, to
// another process even, when this Hello is handled late: its row stays as it is.
func (h *Hub) reconcile(ctx context.Context, c *conn, hello *daemonproto.Hello) error {
	q := h.q()
	rows, err := q.ListDaemonSteps(ctx, c.lease)
	if err != nil {
		return err
	}
	byKey := map[string]store.ReleaseDaemonStep{}
	for _, r := range rows {
		byKey[r.Key] = r
	}
	held := map[string]bool{}
	for _, s := range hello.Steps {
		held[s.Key] = true
		if s.State == daemonproto.StateRunning {
			at := h.now()
			if s.StartedAt != nil {
				at = *s.StartedAt
			}
			if _, err := q.StartDaemonStep(ctx, store.StartDaemonStepParams{LeaseID: c.lease, Key: s.Key, StartedAt: &at}); err != nil {
				return err
			}
			continue
		}
		if err := h.end(ctx, c.lease, s); err != nil {
			return err
		}
	}
	for _, r := range rows {
		at := r.CreatedAt
		if r.OfferedAt != nil {
			at = *r.OfferedAt
		}
		if held[r.Key] || !at.Before(c.since) {
			continue
		}
		switch r.State {
		case Offered:
			if r.CancelRequestedAt != nil {
				now := h.now()
				if _, err := q.EndDaemonStep(ctx, store.EndDaemonStepParams{LeaseID: c.lease, Key: r.Key, State: Cancelled,
					Detail: ptr("cancelled before the step daemon took it"), EndedAt: &now}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
				continue
			}
			if err := h.unheld(ctx, c.lease, r.Key, r.Offer); err != nil {
				return err
			}
			h.notify(c.lease, r.Key, Outcome{Refused: &daemonproto.Refused{Key: r.Key, Reason: "it reconnected; the step is offered again"}})
		case Running:
			now := h.now()
			if _, err := q.EndDaemonStep(ctx, store.EndDaemonStepParams{LeaseID: c.lease, Key: r.Key, State: Lost,
				Detail: ptr("the step daemon holds no such step after it reconnected"), StartedAt: r.StartedAt, EndedAt: &now}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
	}
	return nil
}

func ptr[T any](v T) *T { return &v }

// end stores a step's end as the daemon reports it.
func (h *Hub) end(ctx context.Context, lease string, s daemonproto.Step) error {
	state := s.State
	switch state {
	case daemonproto.StateExited, daemonproto.StateCancelled, daemonproto.StateLost:
	default:
		state = Lost
	}
	p := store.EndDaemonStepParams{LeaseID: lease, Key: s.Key, State: state, OomKilled: s.OOMKilled,
		StartedAt: s.StartedAt, EndedAt: s.EndedAt}
	if s.ExitCode != nil {
		code := int32(*s.ExitCode)
		p.ExitCode = &code
	}
	if s.Detail != "" {
		d := s.Detail
		if len(d) > detailMax {
			d = d[:detailMax]
		}
		p.Detail = &d
	}
	if p.EndedAt == nil {
		now := h.now()
		p.EndedAt = &now
	}
	if err := usage.StoreStep(ctx, h.q(), lease, s); err != nil {
		h.log().Warn("the usage of a step was not stored", "lease", lease, "key", s.Key, "error", err)
	}
	_, err := h.q().EndDaemonStep(ctx, p)
	ended := err == nil
	if errors.Is(err, pgx.ErrNoRows) {
		// It ended already: the frame came again.
		err = nil
	}
	if ended && h.OnEnded != nil {
		h.OnEnded(lease, s.Key)
	}
	return err
}

// sendCancels sends Cancel down c for each running step of its lease whose
// cancel was asked at least age ago (qits-5527). A daemon ignores a second
// Cancel of a step (qits-5576). One from before that sends TERM again, and a
// step that still cleans up would run its trap twice: after CancelGrace such a
// daemon has killed it.
func (h *Hub) sendCancels(ctx context.Context, c *conn, age time.Duration) {
	rows, err := h.q().ListOpenDaemonSteps(ctx, c.lease)
	if err != nil {
		// Not when the connection just ended. The next heartbeat reads again.
		if ctx.Err() == nil {
			h.log().Warn("the cancels of a lease could not be read", "lease", c.lease, "error", err)
		}
		return
	}
	for _, r := range rows {
		if r.State == Running && r.CancelRequestedAt != nil && h.now().Sub(*r.CancelRequestedAt) >= age {
			_ = c.send(ctx, daemonproto.Cancel{Type: daemonproto.TypeCancel, Key: r.Key})
		}
	}
}

// storeUsage writes the samples c holds. Lost ones cost detail only, as the
// counters in them are totals.
func (h *Hub) storeUsage(ctx context.Context, c *conn) {
	samples := c.samples
	c.samples = nil
	if err := usage.Store(ctx, h.q(), c.lease, samples); err != nil {
		h.log().Warn("the usage of a container was not stored", "lease", c.lease, "error", err)
	}
}

func (h *Hub) handle(ctx context.Context, c *conn, f any) error {
	q := h.q()
	switch f := f.(type) {
	case *daemonproto.Heartbeat:
		// A cancel asked at another process (two serve during a rollout) never
		// came down c. A younger one may have: see sendCancels.
		h.sendCancels(ctx, c, daemonproto.CancelGrace)
	case *daemonproto.Hello:
		h.log().Info("a step daemon sent a second hello; skipped", "lease", c.lease)
	case *daemonproto.Started:
		at := f.StartedAt
		if at.IsZero() {
			at = h.now()
		}
		row, err := q.StartDaemonStep(ctx, store.StartDaemonStepParams{LeaseID: c.lease, Key: f.Key, StartedAt: &at})
		if err != nil {
			return err
		}
		if row.CancelRequestedAt != nil && row.State == Running {
			_ = c.send(ctx, daemonproto.Cancel{Type: daemonproto.TypeCancel, Key: f.Key})
		}
		h.notify(c.lease, f.Key, Outcome{Started: f})
		return c.send(ctx, daemonproto.Ack{Type: daemonproto.TypeAck, Of: daemonproto.TypeStarted, Keys: []string{f.Key}})
	case *daemonproto.Exited:
		if err := h.end(ctx, c.lease, f.Step); err != nil {
			return err
		}
		h.notify(c.lease, f.Key, Outcome{Exited: f})
		return c.send(ctx, daemonproto.Ack{Type: daemonproto.TypeAck, Of: daemonproto.TypeExited, Keys: []string{f.Key}})
	case *daemonproto.Refused:
		// Its waiter is told at once: the step waits, and is offered again. The
		// row goes only once it is certain that the daemon has not the step.
		h.notify(c.lease, f.Key, Outcome{Refused: f})
		go h.settleRefused(ctx, c, f.Key)
		return c.send(ctx, daemonproto.Ack{Type: daemonproto.TypeAck, Of: daemonproto.TypeRefused, Keys: []string{f.Key}})
	case *daemonproto.Usage:
		c.samples = append(c.samples, f.Samples...)
		if len(c.samples) >= usage.Batch {
			h.storeUsage(ctx, c)
		}
	case *daemonproto.LogPage:
		h.mu.Lock()
		ch := h.pages[f.RequestID]
		h.mu.Unlock()
		if ch != nil {
			select {
			case ch <- *f:
			default:
			}
		}
	default:
		h.log().Info("a step daemon sent a frame it does not send; skipped", "lease", c.lease, "frame", fmt.Sprintf("%T", f))
	}
	return nil
}
