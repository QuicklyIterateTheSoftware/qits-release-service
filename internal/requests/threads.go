package requests

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/refs"
	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Review threads (qits-3639). Any participant comments on a request: the
// first comment starts a thread, later ones reply in it. A thread may be
// anchored to path:lines of the fold it was made on; the anchor follows
// later folds (reanchor). An unresolved thread blocks approval: Decide
// refuses THREADS_UNRESOLVED, and the approval gate stays PENDING. The Java
// flow has nothing like it.

// ReqThreadsResolved is the live approval requirement unresolved threads
// show as. It is computed when read and never stored in
// release_approval_requirement: it is no fact of the fold.
const ReqThreadsResolved = "threads-resolved"

// CodeThreadsUnresolved is the error code of an approval refused while a
// thread is unresolved.
const CodeThreadsUnresolved = "THREADS_UNRESOLVED"

// The rules a recipient of a comment is told by.
const (
	RuleStarter     = "starter"
	RuleParticipant = "participant"
	RuleMention     = "mention"
	RuleAnchor      = "anchor"
)

// maxBody caps a comment, in bytes.
const maxBody = 64 << 10

// excerptLen is the characters of a comment an event carries.
const excerptLen = 200

// ruleThread: comment and resolve. A bound agent, the desk too, is held to
// its own project, as every write here.
var ruleThread = rule{}

// endedStates are the states a request ends in; its unresolved threads are
// announced with requestEnded then.
var endedStates = []string{Withdrawn, Finalized, Obsolete}

// ThreadView is one thread as the API answers it.
type ThreadView struct {
	ID               string        `json:"id"`
	StartedBy        string        `json:"startedBy"`
	StartedAt        string        `json:"startedAt"`
	Resolved         bool          `json:"resolved"`
	ResolvedBy       *string       `json:"resolvedBy"`
	ResolvedAt       *string       `json:"resolvedAt"`
	Anchor           *AnchorView   `json:"anchor"`
	Original         *OriginalView `json:"original"`
	UnattendedTicket *string       `json:"unattendedTicket"`
	Comments         []CommentView `json:"comments"`
}

// AnchorView is where a thread stands now: on the fold sha, outdated once
// its lines were edited.
type AnchorView struct {
	Path      string `json:"path"`
	LineStart int    `json:"lineStart"`
	LineEnd   int    `json:"lineEnd"`
	Sha       string `json:"sha"`
	Outdated  bool   `json:"outdated"`
}

// OriginalView is the anchor as the thread was started on.
type OriginalView struct {
	Path      string `json:"path"`
	LineStart int    `json:"lineStart"`
	LineEnd   int    `json:"lineEnd"`
	Sha       string `json:"sha"`
}

// CommentView is one comment. Read says whether the caller had read it at
// this revision before this answer.
type CommentView struct {
	ID        string  `json:"id"`
	Author    string  `json:"author"`
	Body      string  `json:"body"`
	CreatedAt string  `json:"createdAt"`
	EditedAt  *string `json:"editedAt"`
	Revision  int     `json:"revision"`
	Read      bool    `json:"read"`
}

// AnchorAsked is the anchor a new thread asks for; LineEnd 0 is LineStart.
type AnchorAsked struct {
	Path      string `json:"path"`
	LineStart int    `json:"lineStart"`
	LineEnd   int    `json:"lineEnd"`
}

// Threads lists the request's threads for the caller. Without includeRead
// only the comments the caller has not read at their revision are listed,
// and threads with none are left out. Every comment listed is marked read
// for the caller at its revision.
func (s *Service) Threads(ctx context.Context, repoID, ref string, includeRead bool, c Caller) ([]ThreadView, error) {
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return nil, err
	}
	out := []ThreadView{}
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		threads, err := q.ListThreads(ctx, r.ID)
		if err != nil || len(threads) == 0 {
			return err
		}
		byThread, read, err := commentsOf(ctx, q, threads, c.Principal)
		if err != nil {
			return err
		}
		at := now()
		for _, t := range threads {
			v := threadView(t)
			for _, cm := range byThread[t.ID] {
				seen := read[cm.ID] >= cm.Revision
				if seen && !includeRead {
					continue
				}
				v.Comments = append(v.Comments, commentView(cm, seen))
				if c.Principal != "" && !seen {
					if err := q.MarkRead(ctx, store.MarkReadParams{CommentID: cm.ID, Reader: c.Principal, Revision: cm.Revision, ReadAt: at}); err != nil {
						return err
					}
				}
			}
			if len(v.Comments) > 0 || includeRead {
				out = append(out, v)
			}
		}
		return nil
	})
	return out, err
}

// StartThread starts a thread on the request with its first comment,
// anchored when anchor is set: on the request's current fold, refused
// (400) where the path or the lines are not in it, and 409 with no fold.
func (s *Service) StartThread(ctx context.Context, repoID, ref, body string, anchor *AnchorAsked, c Caller) (ThreadView, error) {
	// The caller is admitted before its body is read: a bound caller of
	// another project learns nothing of the request.
	r, err := s.threadRequest(ctx, repoID, ref, c)
	if err != nil {
		return ThreadView{}, err
	}
	if body, err = commentBody(body); err != nil {
		return ThreadView{}, err
	}
	var at *events.ThreadAnchor
	var sha string
	if anchor != nil {
		if r.MergedSha == nil {
			return ThreadView{}, refuse(http.StatusConflict, "Release request %s has no fold yet, so there are no lines to anchor a thread to; "+
				"comment without an anchor, or once it folded.", r.QualifiedID)
		}
		sha = *r.MergedSha
		if at, err = s.checkAnchor(ctx, r, sha, *anchor); err != nil {
			return ThreadView{}, err
		}
	}
	branches := s.anchorBranches(ctx, r, sha, at)
	var box outbox
	var out store.ReleaseThread
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if !open(cur.State) {
			return s.closed(ctx, q, cur, "only an open request takes a new review thread")
		}
		if at != nil && (cur.MergedSha == nil || *cur.MergedSha != sha) {
			return refuse(http.StatusConflict, "Release request %s folded again while the anchor was read; read its fold and anchor the thread again.", r.QualifiedID)
		}
		stamp := now()
		p := store.InsertThreadParams{ID: uuid.Must(uuid.NewV7()).String(), RequestID: r.ID, StartedBy: c.Principal, StartedAt: stamp}
		if at != nil {
			p.AnchorPath, p.AnchorLineStart, p.AnchorLineEnd, p.AnchorSha = &at.Path, ptr(int32(at.LineStart)), ptr(int32(at.LineEnd)), &sha
		}
		if out, err = q.InsertThread(ctx, p); err != nil {
			return err
		}
		return s.writeComment(ctx, q, cur, out, nil, body, c.Principal, branches, &box)
	})
	if err != nil {
		return ThreadView{}, err
	}
	box.send(ctx)
	s.reevaluate(ctx, r.ID)
	return s.thread(ctx, out.ID, c.Principal)
}

// Reply adds a comment to a thread.
func (s *Service) Reply(ctx context.Context, repoID, ref, threadID, body string, c Caller) (CommentView, error) {
	// The caller is admitted before its body is read: a bound caller of
	// another project learns nothing of the request.
	r, err := s.threadRequest(ctx, repoID, ref, c)
	if err != nil {
		return CommentView{}, err
	}
	if body, err = commentBody(body); err != nil {
		return CommentView{}, err
	}
	t, err := threadOf(ctx, s.queries(), r, threadID)
	if err != nil {
		return CommentView{}, err
	}
	branches := s.anchorBranches(ctx, r, text(t.AnchorSha), anchorOf(t))
	var box outbox
	var written store.ReleaseThreadComment
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if !open(cur.State) {
			return s.closed(ctx, q, cur, "only an open request takes a reply on a review thread")
		}
		if t, err = q.GetThread(ctx, t.ID); err != nil {
			return err
		}
		return s.writeComment(ctx, q, cur, t, &written, body, c.Principal, branches, &box)
	})
	if err != nil {
		return CommentView{}, err
	}
	box.send(ctx)
	return commentView(written, true), nil
}

// EditComment rewrites a comment: its author only. The revision grows, the
// edit shows, and the comment is unread again for everyone else.
func (s *Service) EditComment(ctx context.Context, repoID, ref, threadID, commentID, body string, c Caller) (CommentView, error) {
	// The caller is admitted before its body is read: a bound caller of
	// another project learns nothing of the request.
	r, err := s.threadRequest(ctx, repoID, ref, c)
	if err != nil {
		return CommentView{}, err
	}
	if body, err = commentBody(body); err != nil {
		return CommentView{}, err
	}
	q := s.queries()
	t, err := threadOf(ctx, q, r, threadID)
	if err != nil {
		return CommentView{}, err
	}
	cm, err := q.GetComment(ctx, commentID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && cm.ThreadID != t.ID {
		return CommentView{}, refuse(http.StatusNotFound, "No comment %s on review thread %s.", commentID, threadID)
	}
	if err != nil {
		return CommentView{}, err
	}
	if cm.Author != c.Principal {
		return CommentView{}, refuse(http.StatusForbidden, "Only the author of a comment edits it; comment %s is %s's.", commentID, cm.Author)
	}
	branches := s.anchorBranches(ctx, r, text(t.AnchorSha), anchorOf(t))
	var box outbox
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if t, err = q.GetThread(ctx, t.ID); err != nil {
			return err
		}
		if cm, err = q.EditComment(ctx, store.EditCommentParams{ID: cm.ID, Body: body, EditedAt: ptr(now())}); err != nil {
			return err
		}
		return s.announceComment(ctx, q, cur, t, cm, branches, &box)
	})
	if err != nil {
		return CommentView{}, err
	}
	box.send(ctx)
	return commentView(cm, true), nil
}

// SetResolved resolves a thread or opens it again: a person, the delivery
// desk of the request's project, or the thread's starter; anyone else is
// 403. The gates of the request's fold are read again at once, as after a
// decision.
func (s *Service) SetResolved(ctx context.Context, repoID, ref, threadID string, asked *bool, c Caller) (ThreadView, error) {
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return ThreadView{}, err
	}
	if err := c.admit(ruleThread, r.ProjectID, ""); err != nil {
		return ThreadView{}, err
	}
	if asked == nil {
		return ThreadView{}, refuse(http.StatusBadRequest, "resolved is required: true resolves the thread, false opens it again.")
	}
	resolved := *asked
	t, err := threadOf(ctx, s.queries(), r, threadID)
	if err != nil {
		return ThreadView{}, err
	}
	if !c.mayResolve(r, t) {
		return ThreadView{}, refuse(http.StatusForbidden, "Only a person, the delivery desk of the request's project or the thread's starter (%s) "+
			"resolves review thread %s.", t.StartedBy, t.ID)
	}
	var box outbox
	err = s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		cur, err := q.GetRequest(ctx, r.ID)
		if err != nil {
			return err
		}
		if t, err = q.GetThread(ctx, t.ID); err != nil || t.Resolved == resolved {
			return err
		}
		p := store.SetThreadResolvedParams{ID: t.ID, Resolved: resolved}
		if resolved {
			p.ResolvedBy, p.ResolvedAt = c.principal(), ptr(now())
		}
		if t, err = q.SetThreadResolved(ctx, p); err != nil {
			return err
		}
		e := resolvedEvent(cur, t, resolved, c.Principal, false)
		at := now()
		box.add(func(ctx context.Context) { _ = s.Events.Publish(ctx, events.NameThreadResolved, at, e) })
		return nil
	})
	if err != nil {
		return ThreadView{}, err
	}
	box.send(ctx)
	s.reevaluate(ctx, r.ID)
	return s.thread(ctx, t.ID, c.Principal)
}

// mayResolve: a person, the request's own desk, or the starter.
func (c Caller) mayResolve(r store.ReleaseRequest, t store.ReleaseThread) bool {
	if c.person() {
		return true
	}
	if desk := c.deskOf(); desk != "" && ownProject(r, desk) {
		return true
	}
	return c.Principal != "" && c.Principal == t.StartedBy
}

// reevaluate reads the gates of the request's fold again, the path a
// decision takes, after the write's own transaction.
func (s *Service) reevaluate(ctx context.Context, id string) {
	if err := s.Evaluate(ctx, id); err != nil && !errors.Is(err, ErrGithost) {
		s.log().Error("the gates could not be read again after a review thread moved", "request", id, "error", err)
	}
}

// threadRequest resolves the request a comment is written on, and admits
// the caller.
func (s *Service) threadRequest(ctx context.Context, repoID, ref string, c Caller) (store.ReleaseRequest, error) {
	if c.Principal == "" {
		return store.ReleaseRequest{}, refuse(http.StatusForbidden, "A comment names its author, and this bearer names nobody.")
	}
	r, err := resolve(ctx, s.queries(), repoID, ref)
	if err != nil {
		return r, err
	}
	return r, c.admit(ruleThread, r.ProjectID, "")
}

// threadOf reads a thread of request r; 404 for one of another request.
func threadOf(ctx context.Context, q *store.Queries, r store.ReleaseRequest, id string) (store.ReleaseThread, error) {
	t, err := q.GetThread(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && t.RequestID != r.ID {
		return t, refuse(http.StatusNotFound, "No review thread %s on release request %s.", id, r.QualifiedID)
	}
	return t, err
}

func commentBody(raw string) (string, error) {
	body := strings.TrimSpace(raw)
	switch {
	case body == "":
		return "", refuse(http.StatusBadRequest, "body is required: a comment says something.")
	case len(body) > maxBody:
		return "", refuse(http.StatusBadRequest, "A comment is at most %d bytes; this one is %d.", maxBody, len(body))
	case !utf8.ValidString(body):
		return "", refuse(http.StatusBadRequest, "A comment is UTF-8 text.")
	}
	return body, nil
}

// checkAnchor checks an anchor against the fold at sha: the path is a file
// there, and the lines are in it.
func (s *Service) checkAnchor(ctx context.Context, r store.ReleaseRequest, sha string, a AnchorAsked) (*events.ThreadAnchor, error) {
	path := strings.TrimPrefix(strings.TrimSpace(a.Path), "/")
	if path == "" {
		return nil, refuse(http.StatusBadRequest, "anchor.path is required: the file the thread is about.")
	}
	end := a.LineEnd
	if end == 0 {
		end = a.LineStart
	}
	if a.LineStart < 1 || end < a.LineStart {
		return nil, refuse(http.StatusBadRequest, "anchor.lineStart is a line from 1, and anchor.lineEnd, when given, is no smaller than it.")
	}
	content, err := s.Githost.File(ctx, r.RepoID, sha, path)
	switch {
	case errors.Is(err, githost.ErrNotFound):
		return nil, refuse(http.StatusBadRequest, "%s is not a file of the fold %s of release request %s.", path, short(sha), r.QualifiedID)
	case err != nil:
		return nil, fmt.Errorf("%w: %s at %s: %v", ErrGithost, path, short(sha), err)
	}
	if n := lineCount(content); end > n {
		return nil, refuse(http.StatusBadRequest, "%s has %d lines in the fold %s; lines %d-%d are not in it.", path, n, short(sha), a.LineStart, end)
	}
	return &events.ThreadAnchor{Path: path, LineStart: a.LineStart, LineEnd: end}, nil
}

func lineCount(content string) int {
	if content == "" {
		return 0
	}
	n := strings.Count(content, "\n")
	if !strings.HasSuffix(content, "\n") {
		n++
	}
	return n
}

// writeComment writes a new comment on thread t, marks it read for its
// author and queues its event. written, when set, receives the comment.
func (s *Service) writeComment(ctx context.Context, q *store.Queries, r store.ReleaseRequest, t store.ReleaseThread,
	written *store.ReleaseThreadComment, body, author string, branches []events.AnchorBranch, box *outbox) error {
	cm, err := q.InsertComment(ctx, store.InsertCommentParams{ID: uuid.Must(uuid.NewV7()).String(), ThreadID: t.ID, Author: author,
		Body: body, CreatedAt: now()})
	if err != nil {
		return err
	}
	if written != nil {
		*written = cm
	}
	return s.announceComment(ctx, q, r, t, cm, branches, box)
}

// announceComment marks comment cm read for its author at its revision
// and queues ReleaseRequestThreadCommented, with its recipients.
func (s *Service) announceComment(ctx context.Context, q *store.Queries, r store.ReleaseRequest, t store.ReleaseThread,
	cm store.ReleaseThreadComment, branches []events.AnchorBranch, box *outbox) error {
	at := now()
	if err := q.MarkRead(ctx, store.MarkReadParams{CommentID: cm.ID, Reader: cm.Author, Revision: cm.Revision, ReadAt: at}); err != nil {
		return err
	}
	all, err := q.ListComments(ctx, t.ID)
	if err != nil {
		return err
	}
	var earlier []string
	first := len(all) > 0 && all[0].ID == cm.ID
	for _, other := range all {
		if other.ID == cm.ID {
			break
		}
		earlier = append(earlier, other.Author)
	}
	known, err := knownPrincipals(ctx, q, r)
	if err != nil {
		return err
	}
	mentions := refs.Mentions(cm.Body)
	e := events.ThreadCommented{
		ProjectID: r.ProjectID, RepoID: r.RepoID, RepoName: text(r.RepoName), RequestID: r.ID, ReleaseRequestQualifiedID: r.QualifiedID,
		ThreadID: t.ID, CommentID: cm.ID, Revision: int(cm.Revision), First: first && cm.Revision == 1, Edited: cm.Revision > 1,
		Author: cm.Author, StartedBy: t.StartedBy, Anchor: anchorOf(t), Excerpt: excerpt(cm.Body), Mentions: nonNil(mentions),
		Recipients:     recipientsOf(cm.Author, t.StartedBy, earlier, mentions, known, branches),
		AnchorBranches: branches,
	}
	if e.AnchorBranches == nil {
		e.AnchorBranches = []events.AnchorBranch{}
	}
	box.add(func(ctx context.Context) { _ = s.Events.Publish(ctx, events.NameThreadCommented, at, e) })
	return nil
}

// knownPrincipals are the principals the request knows: its participants,
// who added its sources, and who wrote on its threads. A mention of one of
// them names a principal literally.
func knownPrincipals(ctx context.Context, q *store.Queries, r store.ReleaseRequest) ([]string, error) {
	var out []string
	parts, err := q.ListParticipantsOf(ctx, []string{r.ID})
	if err != nil {
		return nil, err
	}
	for _, p := range parts {
		out = append(out, p.Principal)
	}
	sources, err := q.ListSources(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	for _, src := range sources {
		if src.AddedBy != nil {
			out = append(out, *src.AddedBy)
		}
	}
	threads, err := q.ListThreads(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(threads))
	for _, t := range threads {
		out = append(out, t.StartedBy)
		ids = append(ids, t.ID)
	}
	comments, err := q.ListCommentsOfThreads(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, cm := range comments {
		out = append(out, cm.Author)
	}
	return out, nil
}

// recipientsOf is who a comment is told to, each principal once with
// every rule that names it (principals compared without case), the
// author never: the thread's starter, the
// authors of the earlier comments of the thread (participants), the
// mentions that name a principal literally (a token subject, tok-…, or a
// principal the request knows; roster names and @desk are their
// consumers'), and the agents behind the anchored branches (a source's
// adder when it is an agent's token subject; the others are reached by
// their consumers through workQualifiedId).
func recipientsOf(author, starter string, earlier, mentions, known []string, branches []events.AnchorBranch) []events.Recipient {
	out := []events.Recipient{}
	add := func(principal, rule string) {
		if principal == "" || strings.EqualFold(principal, author) {
			return
		}
		for i := range out {
			if strings.EqualFold(out[i].Principal, principal) {
				if !slices.Contains(out[i].Rules, rule) {
					out[i].Rules = append(out[i].Rules, rule)
				}
				return
			}
		}
		out = append(out, events.Recipient{Principal: principal, Rules: []string{rule}})
	}
	add(starter, RuleStarter)
	for _, p := range earlier {
		add(p, RuleParticipant)
	}
	for _, m := range mentions {
		if p, ok := literalPrincipal(m, known); ok {
			add(p, RuleMention)
		}
	}
	for _, b := range branches {
		if agentSubject(b.AddedBy) {
			add(b.AddedBy, RuleAnchor)
		}
	}
	return out
}

// literalPrincipal answers the principal a mention names literally: a
// token subject (tok-…), or a principal the request knows, matched without
// case. @desk is never one: the desk trigger reads mentions.
func literalPrincipal(mention string, known []string) (string, bool) {
	if mention == "desk" {
		return "", false
	}
	for _, k := range known {
		if strings.EqualFold(k, mention) {
			return k, true
		}
	}
	if strings.HasPrefix(mention, "tok-") {
		return mention, true
	}
	return "", false
}

// agentSubject says whether a principal is an agent's token subject.
func agentSubject(p string) bool {
	return strings.HasPrefix(p, "tok-workspace-agent-") || strings.HasPrefix(p, "tok-project-agent-")
}

func excerpt(body string) string {
	if utf8.RuneCountInString(body) <= excerptLen {
		return body
	}
	return string([]rune(body)[:excerptLen])
}

// anchorBranches are the sources of the fold at sha whose change covers
// the anchor: for each source but main, its head is diffed against its
// merge base with main, and kept when a hunk writes the anchored lines.
// What the githost cannot answer is left out: the anchor rule is a notice,
// not a gate.
func (s *Service) anchorBranches(ctx context.Context, r store.ReleaseRequest, sha string, a *events.ThreadAnchor) []events.AnchorBranch {
	out := []events.AnchorBranch{}
	if a == nil || sha == "" {
		return out
	}
	heads, err := s.headsOf(ctx, r.ID, sha)
	if err != nil || len(heads) == 0 {
		return out
	}
	base, err := s.baseOf(ctx, r, heads)
	if err != nil {
		s.log().Warn("the anchored branches of a comment could not be read", "request", r.QualifiedID, "error", err)
		return out
	}
	sources, err := s.queries().ListSources(ctx, r.ID)
	if err != nil {
		return out
	}
	for _, h := range heads {
		if h.Branch == r.MainBranch || h.SHA == nil || strings.HasPrefix(h.Branch, "rel/") {
			continue
		}
		mb, ok := s.mergeBase(ctx, r.RepoID, *h.SHA, base.SHA)
		if !ok {
			continue
		}
		d, err := s.Githost.Diff(ctx, r.RepoID, *h.SHA, mb, a.Path)
		if err != nil {
			if !errors.Is(err, githost.ErrNotFound) && !errors.Is(err, githost.ErrNoSuchRev) {
				s.log().Warn("a source's diff could not be read for a comment's anchor", "request", r.QualifiedID, "branch", h.Branch, "error", err)
			}
			continue
		}
		if !touches(a.LineStart, a.LineEnd, parseHunks(d.Diff)) {
			continue
		}
		b := events.AnchorBranch{Branch: h.Branch, WorkQualifiedID: workOf(h.Branch)}
		for _, src := range sources {
			if src.Branch == h.Branch && src.AddedBy != nil {
				b.AddedBy = *src.AddedBy
			}
		}
		out = append(out, b)
	}
	return out
}

// mergeBase is where tip left main: the parent of the oldest commit of
// main..tip that is not in that range. ok is false when tip adds nothing
// to main or the githost cannot tell.
func (s *Service) mergeBase(ctx context.Context, repoID, tip, main string) (string, bool) {
	log, err := s.Githost.Log(ctx, repoID, tip, main)
	if err != nil || len(log.Commits) == 0 {
		return "", false
	}
	in := map[string]bool{}
	for _, c := range log.Commits {
		in[c.Hash] = true
	}
	for i := len(log.Commits) - 1; i >= 0; i-- {
		for _, p := range log.Commits[i].Parents {
			if !in[p] {
				return p, true
			}
		}
	}
	return "", false
}

// workOf is the work item a ticket/<id> or epic/<id> branch names, read
// with the shared parser; "" for any other branch. A second branch of the
// same item, ticket/<id>-<name> (the workspace's naming), names it too.
func workOf(branch string) string {
	for _, prefix := range []string{"ticket/", "epic/"} {
		rest, ok := strings.CutPrefix(branch, prefix)
		if !ok {
			continue
		}
		m := branchItem.FindStringSubmatch(rest)
		if m == nil {
			return ""
		}
		refsOf := refs.Scan(m[1])
		if len(refsOf) == 1 && refsOf[0].Kind == refs.KindWorkItem && refsOf[0].Start == 0 && refsOf[0].End == len(m[1]) {
			return refsOf[0].Text
		}
		return ""
	}
	return ""
}

// branchItem is the work item at the start of a ticket/ or epic/ branch's
// rest: the shortest <slug>-<n> followed by the end, a '-' or a '/'.
var branchItem = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9-]*?-[0-9]{1,18})(?:[-/].*)?$`)

func anchorOf(t store.ReleaseThread) *events.ThreadAnchor {
	if t.AnchorPath == nil || t.AnchorLineStart == nil || t.AnchorLineEnd == nil {
		return nil
	}
	return &events.ThreadAnchor{Path: *t.AnchorPath, LineStart: int(*t.AnchorLineStart), LineEnd: int(*t.AnchorLineEnd), Outdated: t.AnchorOutdated}
}

func resolvedEvent(r store.ReleaseRequest, t store.ReleaseThread, resolved bool, by string, ended bool) events.ThreadResolved {
	return events.ThreadResolved{ProjectID: r.ProjectID, RepoID: r.RepoID, RequestID: r.ID, ReleaseRequestQualifiedID: r.QualifiedID,
		ThreadID: t.ID, StartedBy: t.StartedBy, Resolved: resolved, By: by, RequestEnded: ended}
}

// announceEnded queues requestEnded for every unresolved thread of r,
// which just moved from previous into an ended state.
func (s *Service) announceEnded(ctx context.Context, q *store.Queries, r store.ReleaseRequest, previous string, box *outbox) error {
	if !slices.Contains(endedStates, r.State) || slices.Contains(endedStates, previous) {
		return nil
	}
	open, err := q.ListUnresolvedThreads(ctx, r.ID)
	if err != nil {
		return err
	}
	at := now()
	for _, t := range open {
		e := resolvedEvent(r, t, false, "", true)
		box.add(func(ctx context.Context) { _ = s.Events.Publish(ctx, events.NameThreadResolved, at, e) })
	}
	return nil
}

// thread answers one thread with all its comments, read as reader had.
func (s *Service) thread(ctx context.Context, id, reader string) (ThreadView, error) {
	q := s.queries()
	t, err := q.GetThread(ctx, id)
	if err != nil {
		return ThreadView{}, err
	}
	byThread, read, err := commentsOf(ctx, q, []store.ReleaseThread{t}, reader)
	if err != nil {
		return ThreadView{}, err
	}
	v := threadView(t)
	for _, cm := range byThread[t.ID] {
		v.Comments = append(v.Comments, commentView(cm, read[cm.ID] >= cm.Revision))
	}
	return v, nil
}

// commentsOf reads the comments of threads, by thread, and the revision
// reader read each at (0: never).
func commentsOf(ctx context.Context, q *store.Queries, threads []store.ReleaseThread, reader string) (map[string][]store.ReleaseThreadComment, map[string]int32, error) {
	ids := make([]string, 0, len(threads))
	for _, t := range threads {
		ids = append(ids, t.ID)
	}
	comments, err := q.ListCommentsOfThreads(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	byThread := map[string][]store.ReleaseThreadComment{}
	cids := make([]string, 0, len(comments))
	for _, cm := range comments {
		byThread[cm.ThreadID] = append(byThread[cm.ThreadID], cm)
		cids = append(cids, cm.ID)
	}
	read := map[string]int32{}
	if reader == "" {
		return byThread, read, nil
	}
	rows, err := q.ListReadsOf(ctx, store.ListReadsOfParams{Reader: reader, CommentIds: cids})
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		read[row.CommentID] = row.Revision
	}
	return byThread, read, nil
}

func threadView(t store.ReleaseThread) ThreadView {
	v := ThreadView{ID: t.ID, StartedBy: t.StartedBy, StartedAt: events.Instant(t.StartedAt), Resolved: t.Resolved, ResolvedBy: t.ResolvedBy,
		ResolvedAt: instantOf(t.ResolvedAt), UnattendedTicket: t.UnattendedTicket, Comments: []CommentView{}}
	if a := anchorOf(t); a != nil {
		v.Anchor = &AnchorView{Path: a.Path, LineStart: a.LineStart, LineEnd: a.LineEnd, Sha: text(t.AnchorSha), Outdated: a.Outdated}
	}
	if t.OriginalPath != nil && t.OriginalLineStart != nil && t.OriginalLineEnd != nil {
		v.Original = &OriginalView{Path: *t.OriginalPath, LineStart: int(*t.OriginalLineStart), LineEnd: int(*t.OriginalLineEnd), Sha: text(t.OriginalSha)}
	}
	return v
}

func commentView(cm store.ReleaseThreadComment, read bool) CommentView {
	return CommentView{ID: cm.ID, Author: cm.Author, Body: cm.Body, CreatedAt: events.Instant(cm.CreatedAt), EditedAt: instantOf(cm.EditedAt),
		Revision: int(cm.Revision), Read: read}
}

// unresolvedOf reads the request's unresolved threads, each with the first
// line of its first comment, as one sentence per thread.
func unresolvedOf(ctx context.Context, q *store.Queries, requestID string) ([]string, error) {
	open, err := q.ListUnresolvedThreads(ctx, requestID)
	if err != nil || len(open) == 0 {
		return nil, err
	}
	byThread, _, err := commentsOf(ctx, q, open, "")
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(open))
	for _, t := range open {
		line := "thread " + t.ID
		if a := anchorOf(t); a != nil {
			line += fmt.Sprintf(" at %s:%d", a.Path, a.LineStart)
			if a.LineEnd != a.LineStart {
				line += fmt.Sprintf("-%d", a.LineEnd)
			}
			if a.Outdated {
				line += " (outdated)"
			}
		}
		if cs := byThread[t.ID]; len(cs) > 0 {
			first, _, _ := strings.Cut(cs[0].Body, "\n")
			if utf8.RuneCountInString(first) > 80 {
				first = string([]rune(first)[:80]) + "…"
			}
			line += ": " + first
		}
		out = append(out, line)
	}
	return out, nil
}

// unresolvedReason is the requirement's sentence for n unresolved threads.
func unresolvedReason(n int) string {
	if n == 1 {
		return "1 unresolved review thread"
	}
	return fmt.Sprintf("%d unresolved review threads", n)
}

// threadsView adds the live requirement threads-resolved to v while the
// request has review threads: open while one is unresolved, which also
// makes the request need approval and its approval WAITING.
func threadsView(ctx context.Context, q *store.Queries, r store.ReleaseRequest, v *View) error {
	all, err := q.ListThreads(ctx, r.ID)
	if err != nil || len(all) == 0 {
		return err
	}
	open, err := unresolvedOf(ctx, q, r.ID)
	if err != nil {
		return err
	}
	rv := RequirementView{ID: ReqThreadsResolved, Reason: "every review thread is resolved", Admits: []string{rolePerson, roleDeskA},
		Detail: nonNil(open), Satisfied: len(open) == 0}
	if len(open) > 0 {
		rv.Reason = unresolvedReason(len(open))
		v.ApprovalRequired = true
		if v.ApprovalState == nil || *v.ApprovalState == ApprovalNotRequired || *v.ApprovalState == ApprovalApproved {
			v.ApprovalState = ptr(ApprovalWaiting)
		}
	}
	v.ApprovalRequirements = append(v.ApprovalRequirements, rv)
	return nil
}

// threadsEligibility fills e's unresolved threads, and threads-resolved
// among its eligible requirements when the caller may resolve them all.
func threadsEligibility(ctx context.Context, q *store.Queries, r store.ReleaseRequest, c Caller, e *Eligibility) error {
	open, err := q.ListUnresolvedThreads(ctx, r.ID)
	if err != nil || len(open) == 0 {
		return err
	}
	lines, err := unresolvedOf(ctx, q, r.ID)
	if err != nil {
		return err
	}
	e.UnresolvedThreads = lines
	for _, t := range open {
		if !c.mayResolve(r, t) {
			return nil
		}
	}
	e.EligibleRequirementIDs = append(e.EligibleRequirementIDs, ReqThreadsResolved)
	return nil
}
