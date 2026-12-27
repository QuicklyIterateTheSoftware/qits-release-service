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
// what the daemon holds. Forget is never sent (a step's log lives as long as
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
	// OnPreparer, when set, is called once a preparer's daemon is connected:
	// commands may wait for it (qits-5451). It must not block.
	OnPreparer func()

	mu    sync.Mutex
	conns map[string]*conn
	// offered is the last Run offered per lease/key, to offer it again
	// after a reconnect. A restart loses it: the row is then deleted and
	// the checkout offers it again.
	offered map[string]daemonproto.Run
	waiters map[string][]chan Outcome
	pages   map[string]chan daemonproto.LogPage
	seq     atomic.Int64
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
	wmu   sync.Mutex
	// samples wait to be stored; only the goroutine that reads ws has them.
	samples []daemonproto.UsageSample
}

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
	b, err := daemonproto.Encode(frame)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.ws.Write(ctx, websocket.MessageText, b)
}

// Offer offers run to lease's daemon and waits at most wait for its
// Started, Exited or Refused. The run is kept to be offered again after a
// reconnect. found is false when nothing came in time.
func (h *Hub) Offer(ctx context.Context, lease string, run daemonproto.Run, wait time.Duration) (Outcome, bool, error) {
	run.Type = daemonproto.TypeRun
	k := stepKey(lease, run.Key)
	ch := make(chan Outcome, 1)
	h.mu.Lock()
	if h.offered == nil {
		h.offered, h.waiters = map[string]daemonproto.Run{}, map[string][]chan Outcome{}
	}
	h.offered[k] = run
	h.waiters[k] = append(h.waiters[k], ch)
	h.mu.Unlock()
	defer h.unwait(k, ch)
	if err := h.send(ctx, lease, run); err != nil {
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

// ForgetOffer drops the kept Run of lease/key: it is never offered again
// on a reconnect (a cancelled step).
func (h *Hub) ForgetOffer(lease, key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.offered, stepKey(lease, key))
}

func (h *Hub) offeredRun(lease, key string) (daemonproto.Run, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.offered[stepKey(lease, key)]
	return r, ok
}

// Cancel sends Cancel for key to lease's daemon.
func (h *Hub) Cancel(ctx context.Context, lease, key string) error {
	return h.send(ctx, lease, daemonproto.Cancel{Type: daemonproto.TypeCancel, Key: key})
}

// ReadLog asks lease's daemon for a page of key's log from offset, at most
// max bytes, and waits at most 10 s for it.
func (h *Hub) ReadLog(ctx context.Context, lease, key string, offset int64, max int) (daemonproto.LogPage, error) {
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
	if err := h.send(ctx, lease, daemonproto.ReadLog{Type: daemonproto.TypeReadLog, RequestID: id, Key: key, Offset: offset, Max: max}); err != nil {
		return daemonproto.LogPage{}, err
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case p := <-ch:
		return p, nil
	case <-timer.C:
		return daemonproto.LogPage{}, fmt.Errorf("daemonhost: the step daemon of %s did not answer a log read of %s in 10s", lease, key)
	case <-ctx.Done():
		return daemonproto.LogPage{}, ctx.Err()
	}
}

// Drop closes lease's connection and forgets its offers: its container
// ended.
func (h *Hub) Drop(lease string) {
	h.mu.Lock()
	c := h.conns[lease]
	delete(h.conns, lease)
	delete(h.newest, lease)
	delete(h.binding, lease)
	for k := range h.offered {
		if len(k) > len(lease) && k[:len(lease)+1] == lease+"/" {
			delete(h.offered, k)
		}
	}
	h.mu.Unlock()
	if c != nil {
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
	h.serve(ctx, ws, row, order)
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

func (h *Hub) serve(ctx context.Context, ws *websocket.Conn, row store.ReleaseDaemonToken, order int64) {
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
	if why != "" {
		h.log().Info("a step daemon was refused", "owner_ref", row.OwnerRef, "hello_lease", hello.LeaseID, "reason", why)
		refuse(ws, code, why)
		return
	}
	c := &conn{ws: ws, order: order, lease: lease, peer: Peer{Spec: hello.Spec, At: at}}
	preparer := row.OwnerRef == PreparerOwnerRef
	defer func() {
		h.mu.Lock()
		if h.conns[lease] == c {
			delete(h.conns, lease)
		}
		h.mu.Unlock()
		_ = ws.CloseNow()
		// The request's context has ended with the connection.
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		h.storeUsage(uctx, c)
	}()
	if err := c.send(ctx, daemonproto.Ack{Type: daemonproto.TypeAck, Hello: true}); err != nil {
		return
	}
	if !h.register(ctx, c, hello, preparer) {
		return
	}
	h.log().Info("a step daemon connected", "lease", lease, "version", hello.Version, "steps", len(hello.Steps))
	if preparer && h.OnPreparer != nil {
		h.OnPreparer()
	}
	for {
		f, err := h.read(ctx, ws)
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
			h.log().Warn("a step daemon's frame could not be stored; it is sent again on the next connection", "lease", lease, "error", err)
		}
	}
}

// register reconciles the lease with c's Hello and makes c its connection;
// false when it refused c.
func (h *Hub) register(ctx context.Context, c *conn, hello *daemonproto.Hello, preparer bool) bool {
	stale, err := h.takeOver(ctx, c, hello, preparer)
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

func (h *Hub) takeOver(ctx context.Context, c *conn, hello *daemonproto.Hello, preparer bool) (stale bool, err error) {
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
	if err := h.reconcile(ctx, c, hello, preparer); err != nil {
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
		if err != nil {
			return "", websocket.StatusTryAgainLater, "the preparers cannot be read now"
		}
		for _, p := range live {
			if p.ID == hello.LeaseID && p.State != target.Ended {
				return p.ID, 0, ""
			}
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

// reconcile makes the lease's rows what the daemon holds. A preparer's daemon
// is sent no step again from here: its container may be the one that is being
// exchanged, which only Target.Run looks at (qits-5451).
func (h *Hub) reconcile(ctx context.Context, c *conn, hello *daemonproto.Hello, preparer bool) error {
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
			row, err := q.StartDaemonStep(ctx, store.StartDaemonStepParams{LeaseID: c.lease, Key: s.Key, StartedAt: &at})
			if err != nil {
				return err
			}
			if row.CancelRequestedAt != nil && row.State == Running {
				_ = c.send(ctx, daemonproto.Cancel{Type: daemonproto.TypeCancel, Key: s.Key})
			}
			continue
		}
		if err := h.end(ctx, c.lease, s); err != nil {
			return err
		}
	}
	for _, r := range rows {
		if held[r.Key] {
			continue
		}
		switch r.State {
		case Offered:
			run, kept := h.offeredRun(c.lease, r.Key)
			switch {
			case r.CancelRequestedAt != nil:
				now := h.now()
				if _, err := q.EndDaemonStep(ctx, store.EndDaemonStepParams{LeaseID: c.lease, Key: r.Key, State: Cancelled,
					Detail: ptr("cancelled before the step daemon took it"), EndedAt: &now}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
					return err
				}
			case kept && !preparer:
				if err := c.send(ctx, run); err != nil {
					return err
				}
			default:
				// This process lost the offer, or it is a preparer's: the
				// checkout offers it again under the same key.
				if err := q.DeleteOfferedDaemonStep(ctx, store.DeleteOfferedDaemonStepParams{LeaseID: c.lease, Key: r.Key}); err != nil {
					return err
				}
				if kept {
					h.ForgetOffer(c.lease, r.Key)
					h.notify(c.lease, r.Key, Outcome{Refused: &daemonproto.Refused{Key: r.Key, Reason: "it reconnected; the step is offered again"}})
				}
			}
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
	if errors.Is(err, pgx.ErrNoRows) {
		// It ended already: the frame came again.
		err = nil
	}
	if err == nil {
		h.ForgetOffer(lease, s.Key)
	}
	return err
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
		if err := q.DeleteOfferedDaemonStep(ctx, store.DeleteOfferedDaemonStepParams{LeaseID: c.lease, Key: f.Key}); err != nil {
			return err
		}
		h.ForgetOffer(c.lease, f.Key)
		h.notify(c.lease, f.Key, Outcome{Refused: f})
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
