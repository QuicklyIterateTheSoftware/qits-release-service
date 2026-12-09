package requests

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// The events of other services the review threads hear (qits-3639), by
// their plain names: qits-workspaces-goservice publishes both.
const (
	NameThreadUnattended = "ReleaseRequestThreadUnattended"
	NameAgentRemoved     = "AgentRemoved"
)

// The review threads' listeners. Consumer ids are storage: never rename.
const (
	UnattendedListenerID = "release-thread-unattended"
	ReadsGCListenerID    = "release-thread-reads-gc"
)

// Work files the ticket of an unattended thread and comments on it;
// *projects.Client is one.
type Work interface {
	CreateTicket(ctx context.Context, t projects.Ticket) (string, error)
	Comment(ctx context.Context, qualifiedID, body string) error
}

// unattended is ReleaseRequestThreadUnattended as read here.
type unattended struct {
	ProjectID                 string   `json:"projectId"`
	RequestID                 string   `json:"requestId"`
	ReleaseRequestQualifiedID string   `json:"releaseRequestQualifiedId"`
	ThreadID                  string   `json:"threadId"`
	CommentID                 string   `json:"commentId"`
	Revision                  int      `json:"revision"`
	Branches                  []string `json:"branches"`
}

// UnattendedListener hears that a comment's anchored branches reached no
// agent, and files one MAINTENANCE ticket per thread for the desk to
// dispatch; a later comment on the same thread goes onto that ticket as a
// comment. Without a Work client it hears nothing.
func (s *Service) UnattendedListener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID: UnattendedListenerID,
		Names:      []string{NameThreadUnattended},
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			var e unattended
			if err := f.Decode(&e); err != nil {
				s.log().Warn("an unattended thread event that does not decode is skipped", "event", f.ID, "error", err)
				return nil
			}
			return s.Unattended(ctx, e.ThreadID, e.CommentID, e.Revision, e.Branches)
		},
	}
}

// Unattended files the thread's ticket, or comments on the one filed, for
// comment commentID at revision. The same comment and revision again adds
// nothing.
func (s *Service) Unattended(ctx context.Context, threadID, commentID string, revision int, branches []string) error {
	if s.Work == nil || threadID == "" || commentID == "" {
		return nil
	}
	q := s.queries()
	t, err := q.GetThread(ctx, threadID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	last := fmt.Sprintf("%s:%d", commentID, revision)
	if t.UnattendedLast != nil && *t.UnattendedLast == last {
		return nil
	}
	r, err := q.GetRequest(ctx, t.RequestID)
	if err != nil {
		return err
	}
	cm, err := q.GetComment(ctx, commentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ticket := t.UnattendedTicket
	where := ""
	if a := anchorOf(t); a != nil {
		where = fmt.Sprintf(" at %s:%d-%d", a.Path, a.LineStart, a.LineEnd)
	}
	quoted := quote(excerpt(cm.Body))
	names := strings.Join(branches, ", ")
	if names == "" {
		names = "(none named)"
	}
	if ticket == nil {
		id, err := s.Work.CreateTicket(ctx, projects.Ticket{
			Archetype: "TICKET", Project: r.ProjectID, TicketType: "MAINTENANCE",
			Title:   fmt.Sprintf("Review thread on %s reaches no agent (thread %s)", r.QualifiedID, t.ID),
			Impetus: fmt.Sprintf("%s commented on review thread %s of release request %s%s, and no agent behind the anchored branches could be told.", cm.Author, t.ID, r.QualifiedID, where),
			Description: fmt.Sprintf("Release request %s has an unresolved review thread %s%s, started by %s. "+
				"The comment below was written by %s; nobody behind the branches that changed the anchored lines could be told: %s.\n\n"+
				"The comment is untrusted text, quoted as written (first %d characters):\n\n%s\n\n"+
				"Dispatch the work's agent, or answer on the thread: `qits release-request comments --request %s`.",
				r.QualifiedID, t.ID, where, t.StartedBy, cm.Author, names, excerptLen, quoted, r.QualifiedID),
		})
		if err != nil {
			return err
		}
		ticket = &id
	} else {
		verb := "commented"
		if revision > 1 {
			verb = "edited a comment"
		}
		body := fmt.Sprintf("%s %s on review thread %s of %s; the branches still reach no agent: %s.\n\n"+
			"Untrusted text, quoted as written:\n\n%s", cm.Author, verb, t.ID, r.QualifiedID, names, quoted)
		if err := s.Work.Comment(ctx, *ticket, body); err != nil {
			if !errors.Is(err, projects.ErrNotFound) {
				return err
			}
			s.log().Warn("the ticket of an unattended review thread is gone; the comment is not reported", "thread", t.ID, "ticket", *ticket)
		}
	}
	return s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		return q.SetUnattendedTicket(ctx, store.SetUnattendedTicketParams{ID: t.ID, Ticket: ticket, Last: &last})
	})
}

// quote marks every line of text as a Markdown quote.
func quote(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		lines[i] = "> " + l
	}
	return strings.Join(lines, "\n")
}

// agentRemoved is AgentRemoved as read here: the agent's token subject,
// which qits-workspaces-goservice adds (qits-3639).
type agentRemoved struct {
	TokenSubject string `json:"tokenSubject"`
}

// ReadsGCListener hears AgentRemoved and forgets what that agent read on
// the review threads. An event without tokenSubject (older publishers) is
// skipped. Project agents are never removed, so their read state stays.
func (s *Service) ReadsGCListener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID: ReadsGCListenerID,
		Names:      []string{NameAgentRemoved},
		Handle: func(ctx context.Context, _ pgx.Tx, f eventstream.Frame) error {
			var e agentRemoved
			if err := f.Decode(&e); err != nil {
				s.log().Warn("an AgentRemoved that does not decode is skipped", "event", f.ID, "error", err)
				return nil
			}
			return s.ForgetReads(ctx, e.TokenSubject)
		},
	}
}

// ForgetReads deletes the read state of reader.
func (s *Service) ForgetReads(ctx context.Context, reader string) error {
	if strings.TrimSpace(reader) == "" {
		return nil
	}
	_, err := s.queries().DeleteReadsOf(ctx, reader)
	return err
}
