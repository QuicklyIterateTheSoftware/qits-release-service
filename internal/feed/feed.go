// Package feed is what GET /release/api/live tells (qits-5566): the rows of one
// release request as its read doors answer them, whenever they change, or the
// qualified ids of a project's requests that changed or moved in the queue.
//
// Nothing that writes tells what it wrote. It only says that it did (Changed),
// which costs it no read and no wait, and nothing at all while no stream is
// open. One look then compares prints of the watched requests with the last
// ones, at most once every lookGap, and reads again what differs. The same look
// comes every five seconds on its own (live.Options.Look), for what another
// instance wrote: two run during a deployment.
package feed

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-integrations-golib/live"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The kinds of the frames. A request's stream has all but KindRequests, a
// project's has that one alone.
const (
	// KindRequest is the request, by its qualified id: getReleaseRequest's
	// request.
	KindRequest = "request"
	// KindStep is a step run, by its id: one of getReleaseRequestSteps.
	KindStep = "step"
	// KindAutomation is an automation of the request's fold, by its kind: one of
	// listReleaseRequestAutomations.
	KindAutomation = "automation"
	// KindWorktree is a worktree, by its id, and KindVolume the volume, by its
	// work key: both of getReleaseRequestCheckout.
	KindWorktree = "worktree"
	KindVolume   = "volume"
	// KindRequests carries the qualified ids of a project's requests that
	// changed.
	KindRequests = "requests"
	// The leases of a request's steps get a kind of their own, "lease". They
	// are qits-system's, so they are no part of a look: their listener
	// publishes them on Feed.Hub with the scope of their request (RequestScope).
)

const (
	// lookGap is the shortest time between two looks a write asked for.
	lookGap = time.Second
	// lookTimeout bounds such a look.
	lookTimeout = 30 * time.Second
	// rereadEvery is how often the rows of a watched open request are read
	// though its print is the same: what qits-system and qits-deployments say of
	// it is in no table here.
	rereadEvery = 30 * time.Second
	// endedFor is how long a project's stream still tells changes of a request
	// that ended.
	endedFor = time.Hour
)

// scope is what a frame belongs to.
type scope struct{ request, project string }

// RequestScope is the Scope of a frame for the streams of one request, by its
// id.
func RequestScope(id string) any { return scope{request: id} }

// Feed serves the live streams. Create it with New.
type Feed struct {
	// Hub holds the open streams.
	Hub *live.Hub

	db       *db.Pool
	requests *requests.Service
	checkout *checkout.Service
	log      *slog.Logger
	gap      time.Duration

	kick chan struct{}
	rev  atomic.Int64

	looking  sync.Mutex // one look at a time
	mu       sync.Mutex // the maps
	watched  map[string]*requestWatch
	projects map[string]*projectWatch
}

// requestWatch is a request that at least one stream follows.
type requestWatch struct {
	id, repo string
	streams  int

	mu   sync.Mutex // one read at a time, so that a later one has the higher Rev
	seen string     // its print when it was last read
	read time.Time
	rows map[rowKey]any // the rows as last read
}

type rowKey struct{ kind, id string }

// projectWatch is a project that at least one stream follows. key is its id or
// slug.
type projectWatch struct {
	key     string
	streams int

	mu   sync.Mutex
	seen map[string]string // the prints by request id; nil before the first look
}

// New returns a feed whose streams end with ctx, the service's: no deployment
// waits for an open page. Run has to run for changes to be told at once.
func New(ctx context.Context, pool *db.Pool, r *requests.Service, c *checkout.Service, log *slog.Logger) *Feed {
	f := &Feed{db: pool, requests: r, checkout: c, log: log, gap: lookGap, kick: make(chan struct{}, 1),
		watched: map[string]*requestWatch{}, projects: map[string]*projectWatch{}}
	f.rev.Store(time.Now().UnixMicro())
	f.Hub = live.NewHub(ctx, live.Options{Log: log, Look: func(ctx context.Context, _ time.Time) error { return f.look(ctx) }})
	return f
}

// Changed says that something of a release request was written and committed.
// It never waits.
func (f *Feed) Changed() {
	if f.Hub.Open() == 0 {
		return // a stream that opens from now on reads it
	}
	select {
	case f.kick <- struct{}{}:
	default:
	}
}

// Run looks whenever something changed, until ctx ends.
func (f *Feed) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-f.kick:
		}
		one, cancel := context.WithTimeout(ctx, lookTimeout)
		err := f.look(one)
		cancel()
		if err != nil && ctx.Err() == nil {
			f.log.Warn("the live streams could not be told a change; the next look tells it", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(f.gap):
		}
	}
}

// ServeRequest streams every change of the request until the reader goes or
// until. An error means that nothing is written yet.
func (f *Feed) ServeRequest(w http.ResponseWriter, r *http.Request, repoID, id string, until time.Time) error {
	f.mu.Lock()
	rw := f.watched[id]
	if rw == nil {
		rw = &requestWatch{id: id, repo: repoID}
		f.watched[id] = rw
	}
	rw.streams++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if rw.streams--; rw.streams == 0 {
			delete(f.watched, id)
		}
	}()
	return f.Hub.Serve(w, r, live.Subscription{
		Until: until,
		Sees:  func(fr live.Frame) bool { s, ok := fr.Scope.(scope); return ok && s.request == id },
		State: func(ctx context.Context) ([]live.Frame, error) {
			// The prints first: what is written after them differs at the next
			// look.
			prints, err := f.prints(ctx, nil, []string{id})
			if err != nil {
				return nil, err
			}
			return f.reread(ctx, rw, prints[id].print)
		},
	})
}

// ServeProject streams the qualified ids of the project's requests (its id or
// slug) that change, at most once a second. It has no present rows: the reader
// reads its list once the stream is ready.
func (f *Feed) ServeProject(w http.ResponseWriter, r *http.Request, project string, until time.Time) error {
	f.mu.Lock()
	pw := f.projects[project]
	if pw == nil {
		pw = &projectWatch{key: project}
		f.projects[project] = pw
	}
	pw.streams++
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if pw.streams--; pw.streams == 0 {
			delete(f.projects, project)
		}
	}()
	return f.Hub.Serve(w, r, live.Subscription{
		Until: until,
		Sees: func(fr live.Frame) bool {
			s, ok := fr.Scope.(scope)
			return ok && fr.Kind == KindRequests && s.project == project
		},
		State: func(ctx context.Context) ([]live.Frame, error) {
			pw.mu.Lock()
			defer pw.mu.Unlock()
			if pw.seen != nil {
				return nil, nil
			}
			prints, err := f.prints(ctx, []string{project}, nil)
			if err != nil {
				return nil, err
			}
			pw.seen = printsOf(prints, project)
			return nil, nil
		},
	})
}

// look tells what changed since the last look.
func (f *Feed) look(ctx context.Context) error {
	f.looking.Lock()
	defer f.looking.Unlock()
	f.mu.Lock()
	watched := make([]*requestWatch, 0, len(f.watched))
	ids := make([]string, 0, len(f.watched))
	for id, rw := range f.watched {
		watched, ids = append(watched, rw), append(ids, id)
	}
	projects := make([]*projectWatch, 0, len(f.projects))
	keys := make([]string, 0, len(f.projects))
	for key, pw := range f.projects {
		projects, keys = append(projects, pw), append(keys, key)
	}
	f.mu.Unlock()
	if len(ids)+len(keys) == 0 {
		return nil
	}
	prints, err := f.prints(ctx, keys, ids)
	if err != nil {
		return err
	}
	for _, pw := range projects {
		f.touch(pw, prints)
	}
	var failed error
	for _, rw := range watched {
		p, ok := prints[rw.id]
		rw.mu.Lock()
		due := ok && (rw.seen != p.print || p.open && time.Since(rw.read) >= rereadEvery)
		rw.mu.Unlock()
		if !due {
			continue
		}
		// One request that cannot be read holds up no other; it is due again at
		// the next look.
		if _, err := f.reread(ctx, rw, p.print); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// touch tells the project's streams which requests have another print.
func (f *Feed) touch(pw *projectWatch, prints map[string]printed) {
	pw.mu.Lock()
	defer pw.mu.Unlock()
	if pw.seen == nil {
		return // its first stream is about to read them
	}
	now := printsOf(prints, pw.key)
	var changed []string
	for id, print := range now {
		if pw.seen[id] != print {
			changed = append(changed, prints[id].qualifiedID)
		}
	}
	pw.seen = now
	slices.Sort(changed)
	f.Hub.Touch(KindRequests, scope{project: pw.key}, changed...)
}

// printed is a request's print: what is stored of it, and its place.
type printed struct {
	qualifiedID, projectID, projectSlug, print string
	open                                       bool
}

func printsOf(all map[string]printed, project string) map[string]string {
	out := map[string]string{}
	for id, p := range all {
		if p.projectID == project || p.projectSlug == project {
			out[id] = p.print
		}
	}
	return out
}

// prints reads the prints of the projects' requests and of the named ones: one
// statement, and one for the queue of each project with an open one.
func (f *Feed) prints(ctx context.Context, projects, ids []string) (map[string]printed, error) {
	q := store.Open(f.db)
	rows, err := q.ListRequestPrints(ctx, store.ListRequestPrintsParams{Requests: append([]string{}, ids...), Projects: append([]string{}, projects...),
		Ended: requests.EndedStates, Since: time.Now().Add(-endedFor)})
	if err != nil {
		return nil, err
	}
	out := make(map[string]printed, len(rows))
	places := map[string]map[string]queue.Summary{}
	for _, r := range rows {
		p := printed{qualifiedID: r.QualifiedID, projectID: r.ProjectID, projectSlug: r.ProjectSlug, print: r.Print,
			open: !slices.Contains(requests.EndedStates, r.State)}
		if p.open {
			if places[r.ProjectID] == nil {
				plan, err := f.requests.QueueReader().PlanAt(ctx, q, r.ProjectID, time.Time{})
				if err != nil {
					return nil, err
				}
				places[r.ProjectID] = plan.Requests()
			}
			if s, ok := places[r.ProjectID][r.ID]; ok {
				p.print += placePrint(s)
			}
		}
		out[r.ID] = p
	}
	return out, nil
}

// placePrint is a request's place in the queue. Its predictions are made at no
// time of day: a step that takes longer than expected moves nobody every
// second.
func placePrint(s queue.Summary) string {
	at := func(t *time.Time) int64 {
		if t == nil {
			return 0
		}
		return t.Unix()
	}
	position := int32(0)
	if s.Position != nil {
		position = *s.Position
	}
	return fmt.Sprintf("|%s|%d|%d|%d", s.Group, position, at(s.PredictedStartAt), at(s.PredictedFinishAt))
}

// reread reads the request's rows as its read doors answer them, tells the
// streams what is not as it was, and answers all of them. print is the
// request's from before the read.
func (f *Feed) reread(ctx context.Context, rw *requestWatch, print string) ([]live.Frame, error) {
	rw.mu.Lock()
	defer rw.mu.Unlock()
	rev := f.rev.Add(1)
	began := time.Now()
	rows, order, err := f.rowsOf(ctx, rw.repo, rw.id)
	if err != nil {
		return nil, err
	}
	state := make([]live.Frame, 0, len(order))
	var changed []live.Frame
	for _, k := range order {
		fr := live.Frame{Kind: k.kind, ID: k.id, Row: rows[k], Rev: rev, Scope: scope{request: rw.id}}
		state = append(state, fr)
		if before, ok := rw.rows[k]; !ok || !reflect.DeepEqual(before, rows[k]) {
			changed = append(changed, fr)
		}
	}
	for k := range rw.rows {
		if _, ok := rows[k]; !ok {
			changed = append(changed, live.Frame{Kind: k.kind, ID: k.id, Gone: true, Rev: rev})
		}
	}
	rw.rows, rw.seen, rw.read = rows, print, began
	f.Hub.Publish(changed...)
	return state, nil
}

func (f *Feed) rowsOf(ctx context.Context, repoID, id string) (map[rowKey]any, []rowKey, error) {
	rows := map[rowKey]any{}
	var order []rowKey
	add := func(kind, id string, row any) {
		k := rowKey{kind, id}
		rows[k] = row
		order = append(order, k)
	}
	v, err := f.requests.Get(ctx, repoID, id)
	if err != nil {
		return nil, nil, err
	}
	add(KindRequest, v.QualifiedID, v.ReleaseRequestDto)
	w, err := f.checkout.Watch(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if w.Volume != nil {
		add(KindVolume, w.Volume.WorkKey, *w.Volume)
	}
	for _, tree := range w.Worktrees {
		add(KindWorktree, strconv.FormatInt(tree.ID, 10), tree)
	}
	for _, step := range w.Steps {
		add(KindStep, strconv.FormatInt(step.ID, 10), step)
	}
	a, err := f.requests.AutomationList(ctx, repoID, id)
	if err != nil {
		return nil, nil, err
	}
	for _, one := range a.Automations {
		add(KindAutomation, one.Kind, one)
	}
	return rows, order, nil
}
