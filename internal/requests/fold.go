package requests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/automations"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/shutdown"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The outcomes a fold attempt records.
const (
	FoldFolded        = "FOLDED"
	FoldUnchanged     = "UNCHANGED"
	FoldConflicted    = "CONFLICTED"
	FoldSourceMissing = "SOURCE_MISSING"
	FoldUnreachable   = "UNREACHABLE"
)

// head is one source of a fold and the commit the githost folded for it;
// SHA is empty where another source contains it.
type head struct {
	Branch string  `json:"branch"`
	SHA    *string `json:"sha"`
}

// Fold folds one request that owes a fold: its sources, main first, rebuilt onto
// rel/<qualified id>/fold by the githost. The outcome is the request's
// state: FOLDED with the sha, CONFLICTED naming the source, or
// SOURCE_MISSING naming the missing one. When the githost gives no answer
// that decides anything the request keeps its state and still owes the
// fold; retry is then true.
//
// A source that changed while the githost folded makes the answer stale:
// it is recorded and not applied, and the fold stays owed.
func (s *Service) Fold(ctx context.Context, id string) (retry bool, err error) {
	mu, _ := s.folding.LoadOrStore(id, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	// Across replicas: a fold another process is making stays owed here.
	unlock, held, err := pglock.For(s.DB).Try(ctx, "fold:"+id)
	if err != nil || !held {
		return err == nil, err
	}
	defer unlock()

	q := s.queries()
	started, err := q.Clock(ctx)
	if err != nil {
		return false, err
	}
	r, err := q.GetRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !isFoldable(r) || r.FoldOwedAt == nil {
		return false, nil
	}
	sources, err := q.ListSources(ctx, id)
	if err != nil {
		return false, err
	}
	branches := branchesOf(sources, r.MainBranch)
	rawTags, err := q.ListUnfinalizedReleasedTags(ctx, []string{r.RepoID})
	if err != nil {
		return false, err
	}
	implicitTags := implicitTagNames(rawTags, id)
	// The automations' output at the request's fold, each on its own
	// branch, folds in with the sources in the same round (qits-3378). Its
	// commit's parent is the fold, so with no source moved the githost
	// fast-forwards to it.
	var autos []store.ReleaseAutomation
	if r.MergedSha != nil {
		if autos, err = q.ListAutomationsToFold(ctx, store.ListAutomationsToFoldParams{RequestID: id, Sha: *r.MergedSha}); err != nil {
			return false, err
		}
	}
	// A source folds as its branch: the githost resolves each once, and the
	// fold's parents record the commit it took (headsOf). Any unfinalized
	// released tags of the repository fold right after main as implicit
	// RELEASED_TAG sources so every later fold is a superset of releases
	// still in flight (Java ReleaseRequests.implicitFor). An automation folds
	// as the commit this service recorded and checked when its publish step
	// ended (automations.follow), never as its branch: a push to the branch
	// after that check would fold content no allowlist saw.
	all := make([]string, 0, len(branches)+len(implicitTags)+len(autos))
	refs := make([]string, 0, len(branches)+len(implicitTags)+len(autos))
	if len(branches) > 0 {
		all = append(all, branches[0])
		refs = append(refs, "refs/heads/"+branches[0])
	}
	for _, tag := range implicitTags {
		all = append(all, tag)
		refs = append(refs, "refs/tags/"+tag)
	}
	for _, b := range branches[min(1, len(branches)):] {
		all = append(all, b)
		refs = append(refs, "refs/heads/"+b)
	}
	for _, a := range autos {
		all = append(all, AutomationBranch(r, a.Kind))
		refs = append(refs, *a.ResultSha)
	}
	m := githost.Merge{
		Target: "refs/heads/" + r.FoldBranch, Sources: refs, Message: foldMessage(r, branches), Author: foldAuthor,
		ProjectID: r.ProjectID, VersionPins: true, GitlinkPins: true, Rebuild: true,
	}
	if r.RepoName != nil {
		m.RepoName = *r.RepoName
	}
	// The fold branch's head is read and sent (qits-3586), and a fold branch
	// that moved meanwhile is read again and folded onto (mergeAt). A moved
	// fold branch never means another fold won: folds of one request are
	// serialized, by folding here and by the "fold:" lock across replicas.
	// What moves it between the read and the merge is a writer that is no
	// fold: the release commit (ReleasePass writes it onto the fold branch)
	// or a push by hand. The fold supersedes both by design: it rebuilds
	// from the sources, never onto the old fold, and a release whose fold
	// branch moved past its gated fold re-gates on the new fold (commit). So
	// stopping would only leave the fold owed, to be made the same way a
	// round later; it is retried at once instead, against the head it read
	// anew, so the expected sha stays an honest claim of what is replaced.
	// Each branch's head is read before folding: the githost leaves out a
	// source another one contains (res.Skipped, and not in res.Parents), so
	// the fold names no commit for it. That is main under a branch that
	// starts at its head, whose null head fails bound()'s "main moved" check
	// at release time (qits-3381), and a branch merged into another one of
	// the request (qits-5178). Read before, never after: a push meanwhile
	// owes another fold, and a head this fold did not take would let
	// deleteConsumedSources delete a commit nobody released.
	before := make(map[string]string, len(branches))
	for _, b := range branches {
		if head, err := s.Githost.Branch(ctx, r.RepoID, b); err == nil {
			before[b] = head.SHA
		}
	}
	res, mergeErr := s.mergeAt(ctx, r.RepoID, r.FoldBranch, m)
	finished := now()

	var box outbox
	// landed is the new fold commit, when one landed: the review threads'
	// anchors follow it once this write committed.
	var landed string
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		landed = ""
		cur, err := q.GetRequest(ctx, id)
		if err != nil {
			return err
		}
		current, err := q.ListSources(ctx, id)
		if err != nil {
			return err
		}
		curRawTags, err := q.ListUnfinalizedReleasedTags(ctx, []string{cur.RepoID})
		if err != nil {
			return err
		}
		stale := !isFoldable(cur) || !slices.Equal(branchesOf(current, cur.MainBranch), branches) || !slices.Equal(implicitTagNames(curRawTags, id), implicitTags)
		fold := store.InsertFoldParams{RequestID: id, StartedAt: started, FinishedAt: finished, Parents: []string{}}
		heads := headsOf(all, refs, res)
		after := cur
		switch {
		case mergeErr != nil:
			fold.Outcome, fold.Detail = FoldUnreachable, ptr(clip(mergeErr.Error()))
			retry = true
		case res.Outcome == githost.Conflicted && isAuto(autos, conflictHead(res.Conflict)),
			res.Outcome == githost.MissingSource && isAuto(autos, res.Source):
			// An automation's output does not fold: it fails, and the sources
			// fold again without it.
			fold.Outcome, fold.Detail = FoldUnreachable, ptr("an automation's output did not fold; the sources fold again without it")
			return failAutos(ctx, q, &box, s.Events, cur.QualifiedID, autos, finished, fmt.Sprintf("its output does not fold onto the sources (%s)", strings.ToLower(res.Outcome)), func() error {
				fold.Heads, _ = json.Marshal(heads)
				_, err := q.InsertFold(ctx, fold)
				return err
			})
		case res.Outcome == githost.Conflicted:
			fold.Outcome, fold.Conflict = FoldConflicted, res.Conflict
			after.State, after.Conflict, after.Detail = Conflicted, res.Conflict, ptr(conflictSentence(res.Conflict))
		case res.Outcome == githost.MissingSource:
			missing := strings.TrimPrefix(res.Source, "refs/heads/")
			fold.Outcome, fold.MissingSource = FoldSourceMissing, &missing
			after.State, after.Conflict = SourceMissing, nil
			after.Detail = ptr(fmt.Sprintf("The sources could not be folded: %s is not in the githost. A push of it folds again.", missing))
		default:
			fold.Outcome, fold.Sha, fold.Parents = FoldFolded, &res.SHA, nonNil(res.Parents)
			if res.Outcome == githost.Unchanged {
				fold.Outcome = FoldUnchanged
			}
			after.State, after.MergedSha, after.Conflict, after.Detail = Folded, &res.SHA, nil, nil
		}
		raw, _ := json.Marshal(heads)
		fold.Heads = raw
		if _, err := q.InsertFold(ctx, fold); err != nil {
			return err
		}
		if stale || retry {
			return nil
		}
		landedNow := mergeErr == nil && res.SHA != "" && res.Outcome != githost.Conflicted && res.Outcome != githost.MissingSource
		for _, h := range heads {
			sha := h.SHA
			if at, read := before[h.Branch]; sha == nil && landedNow && read {
				sha = &at
			}
			if sha == nil || !slices.Contains(branches, h.Branch) {
				continue
			}
			if err := q.SetSourceHead(ctx, store.SetSourceHeadParams{RequestID: id, Branch: h.Branch, HeadSha: sha}); err != nil {
				return err
			}
		}
		if landedNow {
			for _, a := range autos {
				if err := q.SetAutomationFolded(ctx, store.SetAutomationFoldedParams{ID: a.ID, FoldedSha: ptr(res.SHA), UpdatedAt: finished}); err != nil {
					return err
				}
			}
			if err := s.landNewerBump(ctx, q, cur, res.SHA, &box); err != nil {
				return err
			}
		}
		if err := s.save(ctx, q, cur, after, &box); err != nil {
			return err
		}
		if after.MergedSha != nil && (cur.MergedSha == nil || *cur.MergedSha != *after.MergedSha) {
			landed = *after.MergedSha
			e := events.Changed{
				ProjectID: events.IDUnnamed(after.ProjectID, text(after.ProjectSlug)), ProjectSlug: text(after.ProjectSlug),
				RepoID: events.IDUnnamed(after.RepoID, text(after.RepoName)), RepoName: after.RepoName, ReleaseRequestQualifiedID: after.QualifiedID, BackingBranch: after.FoldBranch, MergedSha: *after.MergedSha,
				ChangedAt: events.Instant(finished), Priority: priorityOfSources(current), PreRun: "PENDING",
			}
			box.add(func(ctx context.Context) { _ = s.Events.Publish(ctx, events.NameChanged, finished, e) })
		}
		return q.ClearOwedFold(ctx, store.ClearOwedFoldParams{ID: id, Started: started})
	})
	if err != nil {
		return false, err
	}
	box.send(ctx)
	if mergeErr != nil {
		s.log().Warn("a fold got no answer from the githost; it is folded again later", "request", r.QualifiedID, "error", mergeErr)
	}
	if landed != "" {
		if err := s.reanchor(ctx, id, landed); err != nil {
			shutdown.Log(s.log(), s.Lifetime, ctx, err, "the review threads' anchors could not follow the fold; the next fold moves them", "request", r.QualifiedID, "error", err)
		}
	}
	return retry, nil
}

// mergeAttempts bounds the merges mergeAt asks while the target moves.
const mergeAttempts = 3

// implicitTagNames extracts the unfinalized release tag names of a repository
// belonging to requests other than exceptID, preserving order and deduplicating.
func implicitTagNames(rows []store.ListUnfinalizedReleasedTagsRow, exceptID string) []string {
	var out []string
	for _, row := range rows {
		if row.RequestID == exceptID || row.Tag == "" || slices.Contains(out, row.Tag) {
			continue
		}
		out = append(out, row.Tag)
	}
	return out
}

// mergeAt merges m into the branch target as it stands: it reads the
// branch's head and sends it as m's expected target sha, NoSha when the
// branch is not there yet. A target that moved before the merge landed
// (ErrRefMoved) is read again and merged again, mergeAttempts times at
// most; the last ErrRefMoved is then the answer. A read that fails is
// the answer too: nothing was merged.
func (s *Service) mergeAt(ctx context.Context, repoID, target string, m githost.Merge) (githost.MergeResult, error) {
	m.Target = "refs/heads/" + target
	var err error
	for range mergeAttempts {
		var head githost.Branch
		head, err = s.Githost.Branch(ctx, repoID, target)
		switch {
		case errors.Is(err, githost.ErrNotFound):
			m.ExpectedTargetSha = githost.NoSha
		case err != nil:
			return githost.MergeResult{}, fmt.Errorf("the githost did not answer where %s stands: %w", target, err)
		default:
			m.ExpectedTargetSha = head.SHA
		}
		var res githost.MergeResult
		res, err = s.Githost.Merge(ctx, repoID, m)
		if !errors.Is(err, githost.ErrRefMoved) {
			return res, err
		}
		s.log().Info("the merge target moved before the merge landed; it is read again", "repository", repoID, "target", target, "expected", m.ExpectedTargetSha)
	}
	return githost.MergeResult{}, err
}

// foldUntilSettled folds id until it owes no fold, at most a few times. A
// githost that gives no answer leaves it to the folder's next round.
func (s *Service) foldUntilSettled(ctx context.Context, id string) {
	for range 5 {
		retry, err := s.Fold(ctx, id)
		if err != nil {
			shutdown.Log(s.log(), s.Lifetime, ctx, err, "a fold failed", "request", id, "error", err)
			return
		}
		if retry {
			return
		}
		r, err := s.queries().GetRequest(ctx, id)
		if err != nil || r.FoldOwedAt == nil || !isFoldable(r) {
			return
		}
	}
}

// FoldOwed folds every request that owes a fold.
func (s *Service) FoldOwed(ctx context.Context) {
	owed, err := s.queries().ListOwedFolds(ctx, FoldStates)
	if err != nil {
		shutdown.Log(s.log(), s.Lifetime, ctx, err, "the owed folds could not be read", "error", err)
		return
	}
	for _, id := range owed {
		if ctx.Err() != nil {
			return
		}
		s.foldUntilSettled(ctx, id)
	}
}

// Run folds what is owed every interval, and at once when Kick is called,
// until ctx ends. Every retirePassEvery, and on its first round, it
// corrects the repositories' names (NamesPass) and ends the requests of
// retired repositories (RetirePass).
func (s *Service) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	var retiredAt time.Time
	for {
		if time.Since(retiredAt) >= retirePassEvery {
			if err := s.NamesPass(ctx); err != nil {
				shutdown.Log(s.log(), ctx, ctx, err, "the repositories' names could not be compared with the githost's; a later pass tries again", "error", err)
			}
			if err := s.RetirePass(ctx); err != nil {
				shutdown.Log(s.log(), ctx, ctx, err, "the retired repositories' requests could not be ended; a later pass tries again", "error", err)
			} else {
				retiredAt = time.Now()
			}
		}
		if err := s.PromoteStranded(ctx); err != nil {
			shutdown.Log(s.log(), ctx, ctx, err, "the stranded queues could not be promoted; the next pass tries again", "error", err)
		}
		s.FoldOwed(ctx)
		if err := s.ReleasePass(ctx); err != nil {
			shutdown.Log(s.log(), ctx, ctx, err, "a release pass failed; the next one tries again", "error", err)
		}
		if err := s.DeleteEndedRefs(ctx); err != nil {
			shutdown.Log(s.log(), ctx, ctx, err, "the sweep of ended requests' refs failed; the next pass tries again", "error", err)
		}
		if err := s.StallPass(ctx); err != nil {
			shutdown.Log(s.log(), ctx, ctx, err, "the stall pass failed; the next one tries again", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.kicks():
		}
	}
}

// Kick asks Run to fold what is owed now.
func (s *Service) Kick() {
	select {
	case s.kicks() <- struct{}{}:
	default:
	}
}

func (s *Service) kicks() chan struct{} {
	s.once.Do(func() { s.kick = make(chan struct{}, 1) })
	return s.kick
}

// headsOf pairs each branch with the commit the githost folded for it;
// spellings are the sources as the merge named them. A merged fold's
// parents are its effective heads in order; one effective head is the
// fold's own sha.
func headsOf(branches, spellings []string, res githost.MergeResult) []head {
	out := make([]head, len(branches))
	var effective []int
	for i, b := range branches {
		out[i].Branch = b
		if !slices.Contains(res.Skipped, spellings[i]) {
			effective = append(effective, i)
		}
	}
	switch {
	case res.SHA == "":
	case len(effective) == 1:
		out[effective[0]].SHA = ptr(res.SHA)
	case len(effective) == len(res.Parents):
		for k, i := range effective {
			out[i].SHA = ptr(res.Parents[k])
		}
	}
	return out
}

func foldMessage(r store.ReleaseRequest, branches []string) string {
	var named []string
	for _, b := range branches {
		if b != r.MainBranch {
			named = append(named, b)
		}
	}
	if len(named) == 0 {
		named = []string{r.MainBranch}
	}
	return fmt.Sprintf("Release request %s: %s", r.QualifiedID, strings.Join(named, ", "))
}

// conflictSentence names the source that broke the fold and its paths.
func conflictSentence(raw []byte) string {
	var c conflictView
	_ = json.Unmarshal(raw, &c)
	if len(c.Conflicts) == 0 {
		return "The sources do not fold: the githost answered a merge conflict."
	}
	source := strings.TrimPrefix(c.Conflicts[0].Head, "refs/heads/")
	var paths []string
	for _, p := range c.Conflicts {
		if len(paths) == 5 {
			paths = append(paths, "…")
			break
		}
		paths = append(paths, p.Path)
	}
	return fmt.Sprintf("The sources do not fold: %s conflicts with the sources before it in %s.", source, strings.Join(paths, ", "))
}

// priorityOfSources is the highest priority of the sources.
func priorityOfSources(sources []store.ReleaseRequestSource) string {
	best := 0
	found := false
	for _, src := range sources {
		if i := slices.Index(Priorities, src.Priority); i >= 0 && (!found || i > best) {
			best, found = i, true
		}
	}
	if !found {
		return DefaultPriority
	}
	return Priorities[best]
}

func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// clip bounds a detail to 1000 bytes; the columns it lands in are
// varchar(4000).
func clip(s string) string { return clipTo(s, 1000) }

// clipTo bounds s to n bytes, cut on a rune boundary: a cut inside a rune
// would be invalid UTF-8, which the database refuses.
func clipTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// AutomationBranch is a kind's own branch of the request:
// rel/<qualified id>/auto/<kind>.
func AutomationBranch(r store.ReleaseRequest, kind string) string {
	return automations.Branch(r.FoldBranch, kind)
}

// isAuto says whether a merge source is one of the automations' commits
// being folded in.
func isAuto(autos []store.ReleaseAutomation, source string) bool {
	return slices.ContainsFunc(autos, func(a store.ReleaseAutomation) bool { return *a.ResultSha == source })
}

// conflictHead is the source a conflict names first, as the merge named it.
func conflictHead(raw []byte) string {
	var c conflictView
	_ = json.Unmarshal(raw, &c)
	if len(c.Conflicts) == 0 {
		return ""
	}
	return strings.TrimPrefix(c.Conflicts[0].Head, "refs/heads/")
}

// failAutos fails the automations whose output did not fold; the fold
// stays owed, so the folder folds the sources again without them.
func failAutos(ctx context.Context, q *store.Queries, box *outbox, pub *events.Publisher, qualifiedID string, autos []store.ReleaseAutomation, at time.Time, why string, record func() error) error {
	if err := record(); err != nil {
		return err
	}
	for _, a := range autos {
		row, err := q.UpdateAutomation(ctx, store.UpdateAutomationParams{ID: a.ID, State: "FAILED", Detail: ptr(why), Generation: a.Generation,
			ResultSha: a.ResultSha, Paths: a.Paths, Failure: a.Failure, Changes: a.Changes, UpdatedAt: at})
		if err != nil {
			return err
		}
		box.add(func(ctx context.Context) {
			_ = pub.Publish(ctx, events.NameAutomationChanged, at, automations.AutomationEvent(row, qualifiedID))
		})
	}
	return nil
}
