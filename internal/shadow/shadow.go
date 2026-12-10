// Package shadow is the shadow run of feature qits-3380. While the Java flow
// (qits-projects-service) runs release requests, this service mirrors each
// one with a request of its own and keeps both verdicts, so the owner can
// compare the verdict and the time to verdict.
//
// The listener opens, joins and withdraws requests only, as qits:system.
// It never tags, publishes, deploys, merges or moves main: this service's
// release (qits-3379) is not built, and its events go out prefixed. The
// listener runs only while QITS_RELEASE_SHADOW_TRIGGER is on. Temporary:
// removed with the shadow code (qits-3382).
package shadow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// ListenerID keys the shadow listener's claims and watermark. It is
// storage: never rename it.
const ListenerID = "release-shadow"

// Self is the publisher this service names on its own events. Its events
// are skipped: at the cutover they carry the Java names unprefixed.
const Self = "qits-release-service"

// Principal is who the mirrored requests name as their opener.
const Principal = "qits-release-shadow"

// The names the listener hears, exactly and never prefixed: the Java
// flow's and qits-ci's.
const (
	NameStateChanged    = "ReleaseRequestStateChanged"
	NameChanged         = "ReleaseRequestChanged"
	NameBuildSuccessful = "BuildSuccessful"
	NameBuildFailed     = "BuildFailed"
)

// Names are every name the listener hears.
var Names = []string{NameStateChanged, NameChanged, NameBuildSuccessful, NameBuildFailed}

// EndedStates are the Java states a request does not leave. Every other
// Java state (PENDING, READY, CONFLICTED, REJECTED) is open.
var EndedStates = []string{"WITHDRAWN", "FINALIZED", "OBSOLETE", "RELEASED", "FAILED"}

// qaPhase is qits-ci's phase of a release request's QA run.
const qaPhase = "RELEASE_REQUEST"

// The verdicts.
const (
	Green = "GREEN"
	Red   = "RED"
)

// Requests is what the listener asks of this service's requests.
// *requests.Service is one.
type Requests interface {
	Open(ctx context.Context, repoID, branch, priority string, c requests.Caller) (requests.Asked, error)
	Join(ctx context.Context, repoID, ref, branch, priority string, c requests.Caller) (requests.Asked, error)
	Withdraw(ctx context.Context, repoID, ref, reason string, c requests.Caller) (requests.View, error)
	Get(ctx context.Context, repoID, ref string) (requests.View, error)
}

// Service mirrors the Java requests and reads the comparison.
type Service struct {
	DB       *db.Pool
	Requests Requests
	Log      *slog.Logger
	// Hold is how long a mirror builds on after its Java request was
	// released before it is withdrawn without a verdict; DefaultHold when 0.
	Hold time.Duration
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

// DefaultHold is the default of Hold.
const DefaultHold = 2 * time.Hour

// HeldStates are the Java ends whose fold was built green and shipped: the
// mirror builds that fold on to its own verdict, so the two can be
// compared, and only then closes. Every other end withdraws it at once.
var HeldStates = []string{"RELEASED", "FINALIZED"}

// stateChanged is the part of the Java ReleaseRequestStateChanged read here.
type stateChanged struct {
	ReleaseRequestID          string   `json:"releaseRequestId"`
	ReleaseRequestQualifiedID string   `json:"releaseRequestQualifiedId"`
	ProjectID                 string   `json:"projectId"`
	RepoID                    string   `json:"repoId"`
	RepoName                  *string  `json:"repoName"`
	State                     string   `json:"state"`
	ChangedAt                 string   `json:"changedAt"`
	Version                   string   `json:"version"`
	Branches                  []string `json:"branches"`
}

// changed is the part of the Java ReleaseRequestChanged read here.
type changed struct {
	ReleaseRequestID          string  `json:"releaseRequestId"`
	ReleaseRequestQualifiedID string  `json:"releaseRequestQualifiedId"`
	ProjectID                 string  `json:"projectId"`
	RepoID                    string  `json:"repoId"`
	RepoName                  *string `json:"repoName"`
	MergedSha                 string  `json:"mergedSha"`
	ChangedAt                 string  `json:"changedAt"`
}

// build is the part of qits-ci's BuildSuccessful and BuildFailed read here.
type build struct {
	ReleaseRequestID string `json:"releaseRequestId"`
	CommitSha        string `json:"commitSha"`
	Phase            string `json:"phase"`
	FinishedAt       string `json:"finishedAt"`
}

// Listener hears the Java flow's request events and qits-ci's build
// verdicts. It starts at the head of the log: an older Java request is
// not mirrored.
func (s *Service) Listener() eventstream.Listener {
	return eventstream.Listener{ConsumerID: ListenerID, Names: Names, Handle: s.handle}
}

func (s *Service) handle(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
	if f.Publisher == Self {
		return nil
	}
	switch f.Name {
	case NameStateChanged:
		var e stateChanged
		if s.decode(f, &e) {
			return s.stateChanged(ctx, e, f.OccurredAt)
		}
	case NameChanged:
		var e changed
		if s.decode(f, &e) {
			return s.changed(ctx, e, f.OccurredAt)
		}
	case NameBuildSuccessful, NameBuildFailed:
		var e build
		if s.decode(f, &e) {
			verdict := Green
			if f.Name == NameBuildFailed {
				verdict = Red
			}
			return s.built(ctx, e, verdict, f.OccurredAt)
		}
	}
	return nil
}

// decode reads f into v. A payload that never decodes is never handled; it
// is no reason to stop the listener.
func (s *Service) decode(f eventstream.Frame, v any) bool {
	if err := f.Decode(v); err != nil {
		s.log().Warn("a shadow event that does not decode is skipped", "event", f.ID, "name", f.Name, "error", err)
		return false
	}
	return true
}

// stateChanged keeps the Java state, mirrors an open request's branches and
// withdraws the mirror once the Java request ended.
func (s *Service) stateChanged(ctx context.Context, e stateChanged, occurred time.Time) error {
	if e.ReleaseRequestID == "" || e.RepoID == "" || e.State == "" {
		return nil
	}
	ended := slices.Contains(EndedStates, e.State)
	at := instant(e.ChangedAt, occurred)
	p, found, err := s.pair(ctx, e.ReleaseRequestID)
	if err != nil {
		return err
	}
	if !found {
		if ended {
			// Never mirrored: there is nothing to end.
			return nil
		}
		if p, err = s.insert(ctx, e.ReleaseRequestID, e.ReleaseRequestQualifiedID, e.RepoID, e.RepoName, e.ProjectID, at); err != nil {
			return err
		}
	}
	var endedState *string
	if ended {
		endedState = &e.State
	}
	if err := s.queries().SetShadowJavaState(ctx, store.SetShadowJavaStateParams{
		JavaRequestID: p.JavaRequestID, State: e.State, QualifiedID: nonEmpty(e.ReleaseRequestQualifiedID),
		RepoName: e.RepoName, EndedState: endedState, Version: nonEmpty(e.Version), At: s.now(),
	}); err != nil {
		return err
	}
	if ended && slices.Contains(HeldStates, e.State) {
		// Built on to its own verdict; Settle closes it.
		return s.Settle(ctx)
	}
	if ended {
		return s.end(ctx, p, e.State)
	}
	return s.mirror(ctx, p, e.Branches)
}

// changed records a Java fold and its time.
func (s *Service) changed(ctx context.Context, e changed, occurred time.Time) error {
	if e.ReleaseRequestID == "" || e.RepoID == "" || e.MergedSha == "" {
		return nil
	}
	at := instant(e.ChangedAt, occurred)
	p, found, err := s.pair(ctx, e.ReleaseRequestID)
	if err != nil {
		return err
	}
	if !found {
		if p, err = s.insert(ctx, e.ReleaseRequestID, e.ReleaseRequestQualifiedID, e.RepoID, e.RepoName, e.ProjectID, at); err != nil {
			return err
		}
	}
	q := s.queries()
	if err := q.InsertShadowJavaFold(ctx, store.InsertShadowJavaFoldParams{JavaRequestID: p.JavaRequestID, Sha: e.MergedSha, FoldedAt: at}); err != nil {
		return err
	}
	return q.SetShadowJavaFold(ctx, store.SetShadowJavaFoldParams{JavaRequestID: p.JavaRequestID, Sha: e.MergedSha, FoldedAt: &at, At: now()})
}

// built records Java's verdict: qits-ci's QA run of a Java request's
// newest fold. A run of an older fold no longer counts.
func (s *Service) built(ctx context.Context, e build, verdict string, occurred time.Time) error {
	if e.Phase != qaPhase || e.ReleaseRequestID == "" || e.CommitSha == "" {
		return nil
	}
	p, found, err := s.pair(ctx, e.ReleaseRequestID)
	if err != nil || !found {
		return err
	}
	q := s.queries()
	if p.JavaFoldSha == nil {
		// The fold's own event was not heard: its time is not known.
		if err := q.SetShadowJavaFold(ctx, store.SetShadowJavaFoldParams{JavaRequestID: p.JavaRequestID, Sha: e.CommitSha, At: now()}); err != nil {
			return err
		}
	}
	return q.SetShadowJavaVerdict(ctx, store.SetShadowJavaVerdictParams{
		JavaRequestID: p.JavaRequestID, Verdict: verdict, Sha: e.CommitSha, VerdictAt: instant(e.FinishedAt, occurred), At: now(),
	})
}

// mirror puts every branch the Java request names on this service's
// request, opening it with the first. The other branches come before main,
// so the freeze and queue rules place the request; main alone opens a
// main-only request. A refusal is kept as the pair's detail; a githost out
// of reach, or any other failure, is returned, so the event comes again.
func (s *Service) mirror(ctx context.Context, p store.ShadowPair, branches []string) error {
	c := requests.SystemCaller(Principal)
	id, qid := p.ReleaseRequestID, p.ReleaseQualifiedID
	have := map[string]bool{}
	if id != nil {
		v, err := s.Requests.Get(ctx, p.RepoID, *id)
		if refusal(err) != "" {
			return s.record(ctx, p, id, qid, []string{refusal(err)})
		}
		if err != nil {
			return err
		}
		if !slices.Contains(requests.OpenStates, v.State) {
			return nil
		}
		have = sourcesOf(v)
	}
	var refusals []string
	opened := false
	for _, b := range ordered(branches) {
		if have[b] {
			continue
		}
		if id == nil {
			if err := s.releaseHeld(ctx, p.RepoID); err != nil {
				return err
			}
			a, err := s.Requests.Open(ctx, p.RepoID, b, "", c)
			if why := refusal(err); why != "" {
				// Every further branch would be refused the same way.
				refusals = append(refusals, fmt.Sprintf("open with %s: %s", b, why))
				break
			}
			if err != nil {
				return err
			}
			id, qid, opened, have = &a.Request.ID, &a.Request.QualifiedID, true, sourcesOf(a.Request)
			continue
		}
		_, err := s.Requests.Join(ctx, p.RepoID, *id, b, "", c)
		if why := refusal(err); why != "" {
			refusals = append(refusals, fmt.Sprintf("join %s: %s", b, why))
			continue
		}
		if err != nil {
			// Keep what was mirrored, then have the event offered again.
			_ = s.save(ctx, p, id, qid, p.Detail)
			return err
		}
		have[b] = true
	}
	switch {
	case len(refusals) > 0:
		return s.record(ctx, p, id, qid, refusals)
	case opened:
		return s.save(ctx, p, id, qid, nil)
	}
	return s.save(ctx, p, id, qid, p.Detail)
}

// end withdraws this service's request once the Java request ended, unless
// it already ended.
func (s *Service) end(ctx context.Context, p store.ShadowPair, state string) error {
	if p.ReleaseRequestID == nil {
		return nil
	}
	v, err := s.Requests.Get(ctx, p.RepoID, *p.ReleaseRequestID)
	if why := refusal(err); why != "" {
		return s.record(ctx, p, p.ReleaseRequestID, p.ReleaseQualifiedID, []string{why})
	}
	if err != nil {
		return err
	}
	if !slices.Contains(requests.OpenStates, v.State) {
		return nil
	}
	reason := fmt.Sprintf("Withdrawn: the Java request %s ended %s", javaName(p), state)
	_, err = s.Requests.Withdraw(ctx, p.RepoID, v.ID, reason, requests.SystemCaller(Principal))
	if why := refusal(err); why != "" {
		return s.record(ctx, p, p.ReleaseRequestID, p.ReleaseQualifiedID, []string{"withdraw: " + why})
	}
	return err
}

// Settle closes the mirrors held after their Java request was released:
// one whose fold has a build verdict, with that verdict in its detail, and
// one that reached none within Hold, counted from the stored end. A
// mirror is never taken past its verdict: in shadow no release is made,
// and nobody approves a mirror.
func (s *Service) Settle(ctx context.Context) error {
	held, err := s.queries().ListHeldShadowPairs(ctx, store.ListHeldShadowPairsParams{Held: HeldStates, Open: requests.OpenStates})
	if err != nil {
		return err
	}
	for _, h := range held {
		java := "Java released " + text(h.JavaVersion)
		if h.JavaVersion == nil {
			java = "Java ended " + text(h.JavaEndedState)
		}
		var reason string
		switch {
		case h.BuildState != nil && (*h.BuildState == Green || *h.BuildState == Red):
			reason = "shadow: " + java + "; mirror verdict " + *h.BuildState
		case h.BuildState != nil && *h.BuildState == requests.VerdictBlocked:
			reason = "shadow: " + java + "; mirror build " + *h.BuildState
		case s.now().Sub(h.EndedAt) > s.hold():
			reason = fmt.Sprintf("shadow: %s; the mirror reached no verdict within %s", java, s.hold())
		default:
			// A mirror whose source branch was deleted (or conflicted) after
			// Java released can never reach a verdict; close it at once so it
			// neither lingers for the hold nor traps the next Java request.
			if v, err := s.Requests.Get(ctx, h.RepoID, h.ReleaseRequestID); err == nil &&
				(v.State == requests.SourceMissing || v.State == requests.Conflicted) {
				reason = fmt.Sprintf("shadow: %s; mirror is %s", java, v.State)
			} else {
				continue
			}
		}
		p := store.ShadowPair{JavaRequestID: h.JavaRequestID, JavaQualifiedID: h.JavaQualifiedID, RepoID: h.RepoID,
			ReleaseRequestID: &h.ReleaseRequestID}
		_, err := s.Requests.Withdraw(ctx, h.RepoID, h.ReleaseRequestID, reason, requests.SystemCaller(Principal))
		if why := refusal(err); why != "" {
			full, _, ferr := s.pair(ctx, h.JavaRequestID)
			if ferr != nil {
				return ferr
			}
			if err := s.record(ctx, full, full.ReleaseRequestID, full.ReleaseQualifiedID, []string{"withdraw: " + why}); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			s.log().Warn("a held shadow mirror could not be withdrawn; the next pass tries again", "javaRequest", javaName(p), "error", err)
		}
	}
	return nil
}

// releaseHeld withdraws any open mirror of repoID that is only being held
// after its own Java request already ended, so a newer Java request on the
// same repository opens a fresh mirror instead of joining onto the old one.
func (s *Service) releaseHeld(ctx context.Context, repoID string) error {
	held, err := s.queries().ListHeldShadowPairs(ctx, store.ListHeldShadowPairsParams{Held: HeldStates, Open: requests.OpenStates})
	if err != nil {
		return err
	}
	for _, h := range held {
		if h.RepoID != repoID {
			continue
		}
		java := "Java released " + text(h.JavaVersion)
		if h.JavaVersion == nil {
			java = "Java ended " + text(h.JavaEndedState)
		}
		reason := "shadow: " + java + "; superseded by a newer Java request"
		_, err := s.Requests.Withdraw(ctx, h.RepoID, h.ReleaseRequestID, reason, requests.SystemCaller(Principal))
		if why := refusal(err); why != "" {
			full, _, ferr := s.pair(ctx, h.JavaRequestID)
			if ferr == nil {
				_ = s.record(ctx, full, full.ReleaseRequestID, full.ReleaseQualifiedID, []string{"withdraw: " + why})
			}
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Run settles the held mirrors every interval until ctx ends.
func (s *Service) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		if err := s.Settle(ctx); err != nil && ctx.Err() == nil {
			s.log().Error("a shadow settle pass failed; the next one tries again", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Service) hold() time.Duration {
	if s.Hold > 0 {
		return s.Hold
	}
	return DefaultHold
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC().Truncate(time.Microsecond)
	}
	return now()
}

func text(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// record keeps the refusals as the pair's detail.
func (s *Service) record(ctx context.Context, p store.ShadowPair, id, qid *string, refusals []string) error {
	detail := strings.Join(refusals, "; ")
	if len(detail) > 4000 {
		detail = strings.ToValidUTF8(detail[:4000], "")
	}
	s.log().Info("the shadow mirror of a Java request is not whole", "javaRequest", javaName(p), "detail", detail)
	return s.save(ctx, p, id, qid, &detail)
}

func (s *Service) save(ctx context.Context, p store.ShadowPair, id, qid, detail *string) error {
	return s.queries().SetShadowMirror(ctx, store.SetShadowMirrorParams{
		JavaRequestID: p.JavaRequestID, ReleaseRequestID: id, ReleaseQualifiedID: qid, Detail: detail, At: now(),
	})
}

// pair reads the pair of a Java request; found says there is one.
func (s *Service) pair(ctx context.Context, javaID string) (store.ShadowPair, bool, error) {
	p, err := s.queries().GetShadowPair(ctx, javaID)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, false, nil
	}
	return p, err == nil, err
}

// insert makes the pair of a Java request at its first event, and reads it.
func (s *Service) insert(ctx context.Context, javaID, javaQID, repoID string, repoName *string, projectID string, opened time.Time) (store.ShadowPair, error) {
	q := s.queries()
	if err := q.InsertShadowPair(ctx, store.InsertShadowPairParams{
		JavaRequestID: javaID, JavaQualifiedID: nonEmpty(javaQID), RepoID: repoID, RepoName: repoName,
		ProjectID: projectID, JavaOpenedAt: opened, CreatedAt: now(),
	}); err != nil {
		return store.ShadowPair{}, err
	}
	return q.GetShadowPair(ctx, javaID)
}

// refusal is the sentence of a refusal this service gave, or "" for no
// error or one that is no refusal. A githost out of reach is no refusal.
func refusal(err error) string {
	var p *requests.Problem
	if errors.As(err, &p) {
		return fmt.Sprintf("%d %s", p.Status, p.Message)
	}
	return ""
}

// ordered puts main last and drops blanks and doubles: main is a source of
// every request, so it joins nothing, and opening with it alone would put
// the branches in the active request past its freeze. With main alone, main
// is the one branch.
func ordered(branches []string) []string {
	var out []string
	var main []string
	for _, b := range branches {
		b = strings.TrimSpace(b)
		switch {
		case b == "" || slices.Contains(out, b) || slices.Contains(main, b):
		case b == "main" || b == "master":
			main = append(main, b)
		default:
			out = append(out, b)
		}
	}
	return append(out, main...)
}

func sourcesOf(v requests.View) map[string]bool {
	have := map[string]bool{}
	for _, src := range v.Sources {
		have[src.Name] = true
	}
	return have
}

func javaName(p store.ShadowPair) string {
	if p.JavaQualifiedID != nil {
		return *p.JavaQualifiedID
	}
	return p.JavaRequestID
}

// instant reads a Java Instant; without one, the frame's time; without
// that, now.
func instant(raw string, occurred time.Time) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw)); err == nil {
		return t.UTC()
	}
	if !occurred.IsZero() {
		return occurred.UTC()
	}
	return now()
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (s *Service) queries() *store.Queries { return store.Open(s.DB) }

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

func now() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }
