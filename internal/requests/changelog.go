package requests

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/changelogs"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

const (
	changelogTokenKind     = "ci-run"
	changelogTokenLifetime = 5 * time.Minute
	changelogDeleteTimeout = 5 * time.Second
	maxTicketTitleLookups  = 50
	ticketLookupBudget     = 10 * time.Second
)

// ChangelogRequest carries everything gathered for generating and publishing
// one release's CHANGELOG.md. When Markdown is non-empty, Publish uploads that
// exact committed Markdown without re-rendering (qits-6230).
type ChangelogRequest struct {
	RepoID         string
	Repository     string
	ProjectID      string
	ProjectSlug    string
	RequestID      string
	QualifiedID    string
	Version        string
	ReleaseSha     string
	PrevTag        string
	Commits        []githost.Commit
	Truncated      bool
	SourceBranches []string
	Report         *changelogs.ReportHighlights
	Markdown       string
}

// ChangelogPublisher generates and publishes per-release Markdown release
// notes for a release once its artifacts have passed publishing (qits-6109).
type ChangelogPublisher interface {
	Publish(ctx context.Context, req ChangelogRequest) error
}

// ChangelogTokenSource commissions and deletes short-lived ci-run tokens;
// *idptokens.Client is one.
type ChangelogTokenSource interface {
	Commission(ctx context.Context, kind, contextID string, claims map[string]string, gitRefs []string, expiresIn time.Duration) (idptokens.Issued, error)
	Delete(ctx context.Context, tokenID string) bool
}

// TicketReader reads a work item's title for release notes; *projects.Client
// is one.
type TicketReader interface {
	WorkItem(ctx context.Context, qualifiedID string) (projects.WorkItem, error)
}

// ChangelogStore uploads a changelog bundle to qits-artifacts;
// *changelogs.Client is one.
type ChangelogStore interface {
	Publish(ctx context.Context, repository, version, markdown, bearer string, meta changelogs.PublishMeta) error
}

// RegistryChangelogPublisher renders Markdown release notes, best-effort
// enriches ticket titles from qits-projects, commissions a short-lived ci-run
// token (revoked via defer Delete), and publishes CHANGELOG.md to
// qits-artifacts under @changelog/<repository>/-/<version>.
type RegistryChangelogPublisher struct {
	Store   ChangelogStore
	Tokens  ChangelogTokenSource
	Tickets TicketReader
	Domain  string
	Log     *slog.Logger
}

// Publish generates (or reuses req.Markdown when already committed) and
// uploads req's changelog. Transient failures are wrapped so
// changelogs.IsTransient reports true; permanent refusals are not.
func (p *RegistryChangelogPublisher) Publish(ctx context.Context, req ChangelogRequest) error {
	if p == nil || p.Store == nil || p.Tokens == nil {
		return nil
	}
	md := req.Markdown
	if md == "" {
		tickets := changelogs.ExtractTickets(req.SourceBranches, req.Commits)
		titles := p.fetchTicketTitles(ctx, tickets)
		md = changelogs.Render(changelogs.Input{
			Repository:     req.Repository,
			Version:        req.Version,
			PrevTag:        req.PrevTag,
			Domain:         p.Domain,
			Commits:        req.Commits,
			Truncated:      req.Truncated,
			SourceBranches: req.SourceBranches,
			TicketTitles:   titles,
			Report:         req.Report,
		})
	}
	claims := map[string]string{"project": req.ProjectID, "repository": req.RepoID}
	contextID := "rel-" + req.QualifiedID + "-changelog-" + req.Version
	issued, err := p.Tokens.Commission(ctx, changelogTokenKind, contextID, claims, []string{}, changelogTokenLifetime)
	if err != nil {
		return classifyTokenErr(err)
	}
	defer func() {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), changelogDeleteTimeout)
		defer cancel()
		p.Tokens.Delete(delCtx, issued.TokenID)
	}()
	meta := changelogs.PublishMeta{
		CommitHash:                req.ReleaseSha,
		RepositoryName:            req.Repository,
		ProjectSlug:               req.ProjectSlug,
		ReleaseRequestID:          req.RequestID,
		ReleaseRequestQualifiedID: req.QualifiedID,
	}
	return p.Store.Publish(ctx, req.Repository, req.Version, md, issued.Token, meta)
}

func (p *RegistryChangelogPublisher) fetchTicketTitles(ctx context.Context, ids []string) map[string]string {
	if p.Tickets == nil || len(ids) == 0 {
		return nil
	}
	limit := min(len(ids), maxTicketTitleLookups)
	tctx, cancel := context.WithTimeout(ctx, ticketLookupBudget)
	defer cancel()
	titles := make(map[string]string, limit)
	for _, id := range ids[:limit] {
		if tctx.Err() != nil {
			break
		}
		item, err := p.Tickets.WorkItem(tctx, id)
		if err != nil {
			if !errors.Is(err, projects.ErrNotFound) && p.Log != nil {
				p.Log.Debug("ticket title lookup failed; continuing without title", "ticket", id, "error", err)
			}
			continue
		}
		if title := strings.TrimSpace(item.Title); title != "" {
			titles[id] = title
		}
	}
	return titles
}

// classifyTokenErr classifies a token commission failure as transient
// (unreachable / 5xx / 429) or permanent (ErrNotWired / other 4xx).
func classifyTokenErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, idptokens.ErrNotWired) {
		return fmt.Errorf("%w: %v", changelogs.ErrRejected, err)
	}
	msg := err.Error()
	if strings.Contains(msg, "qits-idp unreachable") {
		return changelogs.Transient(err)
	}
	if _, rest, ok := strings.Cut(msg, "qits-idp answered "); ok {
		codeStr, _, _ := strings.Cut(rest, " ")
		if code, convErr := strconv.Atoi(codeStr); convErr == nil {
			if code >= 500 || code == 429 || code == 408 {
				return changelogs.Transient(err)
			}
			return fmt.Errorf("%w: %v", changelogs.ErrRejected, err)
		}
	}
	return changelogs.Transient(err)
}

// publishChangelog publishes rel's CHANGELOG.md through s.ChangelogPublisher,
// reusing the exact committed docs/release-notes/<version>/CHANGELOG.md (from
// rel.GeneratedFiles or githost at ReleaseSha) and falling back to legacy live
// rendering only for in-flight releases tagged before qits-6230.
func (s *Service) publishChangelog(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, p release.Plan) error {
	repo := repoName(r)
	if repo == "" && s.Githost != nil {
		if row, err := s.Githost.Repository(ctx, r.RepoID); err == nil && row.Name != nil {
			repo = strings.TrimSpace(*row.Name)
		}
	}
	if repo == "" {
		repo = r.RepoID
	}
	releaseSha := text(rel.ReleaseSha)
	if releaseSha == "" {
		releaseSha = rel.FoldSha
	}
	committedMD, err := s.committedChangelog(ctx, r.RepoID, rel, releaseSha)
	if err != nil {
		return err
	}
	if committedMD != "" {
		return s.ChangelogPublisher.Publish(ctx, ChangelogRequest{
			RepoID:      r.RepoID,
			Repository:  repo,
			ProjectID:   r.ProjectID,
			ProjectSlug: text(r.ProjectSlug),
			RequestID:   r.ID,
			QualifiedID: r.QualifiedID,
			Version:     rel.Version,
			ReleaseSha:  releaseSha,
			Markdown:    committedMD,
		})
	}
	prevTag, prevTagSha, err := s.previousReleaseTag(ctx, r.RepoID, rel.Tag, p.LastRelease)
	if err != nil {
		return err
	}
	log, err := s.Releases.Log(ctx, r.RepoID, releaseSha, prevTagSha)
	if err != nil && prevTagSha != "" && errors.Is(err, githost.ErrNoSuchRev) {
		prevTag, prevTagSha = "", ""
		log, err = s.Releases.Log(ctx, r.RepoID, releaseSha, "")
	}
	if err != nil {
		if errors.Is(err, githost.ErrNotFound) || errors.Is(err, githost.ErrNoSuchRev) || errors.Is(err, githost.ErrRefused) {
			return fmt.Errorf("%w: reading commits for %s: %v", changelogs.ErrRejected, rel.Version, err)
		}
		return changelogs.Transient(fmt.Errorf("reading commits for %s: %w", rel.Version, err))
	}
	var sourceBranches []string
	if sources, err := s.queries().ListSources(ctx, r.ID); err == nil {
		for _, src := range sources {
			if src.Branch != "" && src.Branch != r.MainBranch {
				sourceBranches = append(sourceBranches, src.Branch)
			}
		}
	}
	req := ChangelogRequest{
		RepoID:         r.RepoID,
		Repository:     repo,
		ProjectID:      r.ProjectID,
		ProjectSlug:    text(r.ProjectSlug),
		RequestID:      r.ID,
		QualifiedID:    r.QualifiedID,
		Version:        rel.Version,
		ReleaseSha:     releaseSha,
		PrevTag:        prevTag,
		Commits:        log.Commits,
		Truncated:      log.Truncated,
		SourceBranches: sourceBranches,
		Report:         s.readReportHighlightsAt(ctx, r, rel.FoldSha),
	}
	return s.ChangelogPublisher.Publish(ctx, req)
}

func (s *Service) committedChangelog(ctx context.Context, repoID string, rel store.ReleaseRelease, releaseSha string) (string, error) {
	changelogPath := release.ReleaseNotesPrefix(rel.Version) + "CHANGELOG.md"
	if files, err := decodeGeneratedFiles(rel.GeneratedFiles); err == nil {
		if md := files[changelogPath]; md != "" {
			return md, nil
		}
	}
	if s.Githost != nil && releaseSha != "" {
		md, err := s.Githost.File(ctx, repoID, releaseSha, changelogPath)
		switch {
		case err == nil && md != "":
			return md, nil
		case err == nil, errors.Is(err, githost.ErrNotFound), errors.Is(err, githost.ErrNoSuchRev):
			return "", nil
		default:
			return "", changelogs.Transient(fmt.Errorf("reading committed %s at %s: %w", changelogPath, short(releaseSha), err))
		}
	}
	return "", nil
}

func (s *Service) previousReleaseTag(ctx context.Context, repoID, currentTag, plannedLast string) (tag, sha string, err error) {
	tags, err := s.Releases.TagList(ctx, repoID)
	if err != nil {
		if errors.Is(err, githost.ErrNotFound) {
			return "", "", fmt.Errorf("%w: listing tags: %v", changelogs.ErrRejected, err)
		}
		return "", "", changelogs.Transient(fmt.Errorf("listing tags: %w", err))
	}
	byName := make(map[string]string, len(tags))
	others := make([]string, 0, len(tags))
	for _, t := range tags {
		byName[t.Name] = t.CommitSha
		if t.Name != currentTag {
			others = append(others, t.Name)
		}
	}
	if plannedLast != "" && plannedLast != currentTag {
		if commitSha := byName[plannedLast]; commitSha != "" {
			return plannedLast, commitSha, nil
		}
	}
	newest := parity.Newest(others)
	if newest == "" {
		return "", "", nil
	}
	return newest, byName[newest], nil
}

func (s *Service) readReportHighlightsAt(ctx context.Context, r store.ReleaseRequest, foldSha string) *changelogs.ReportHighlights {
	q := s.queries()
	row, err := q.GetStepReport(ctx, r.ID)
	if err != nil || row.Sha != foldSha {
		return nil
	}
	lines, covered := int64Val(row.Lines), int64Val(row.Covered)
	if row.Tests == 0 && lines == 0 {
		return nil
	}
	h := &changelogs.ReportHighlights{
		Tests:   row.Tests,
		Failed:  row.Failed,
		Skipped: row.Skipped,
		Lines:   lines,
		Covered: covered,
	}
	if prev, err := q.GetReleasedNumbers(ctx, store.GetReleasedNumbersParams{
		RepoID:      r.RepoID,
		NotRequest:  r.ID,
		EndedStates: EndedStates,
	}); err == nil {
		h.HasPrev = true
		h.PrevVersion = prev.Version
		h.PrevTests = prev.Tests
		h.PrevLines = int64Val(prev.Lines)
		h.PrevCovered = int64Val(prev.Covered)
	}
	return h
}

func int64Val(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
