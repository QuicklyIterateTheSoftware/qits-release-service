package checkout

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/holdings"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// Holdings says what qits-artifacts holds of a release (qits-5285).
// *holdings.Registry is one.
type Holdings interface {
	// Holds says whether it is held, and an image's digest. An error means
	// qits-artifacts did not say, never that it is missing.
	Holds(ctx context.Context, it holdings.Item) (held bool, digest string, err error)
}

// holdingsPatience is how long after a publish step, or an image's push,
// exited 0 qits-artifacts is asked what it holds. While it does not answer
// nothing is decided; past it the step or the image fails, and never passes.
const holdingsPatience = 30 * time.Minute

// noHoldings is what is asked where none is set: it never answers, so
// nothing passes unproven.
type noHoldings struct{}

func (noHoldings) Holds(context.Context, holdings.Item) (bool, string, error) {
	return false, "", errors.New("this service asks no registry")
}

func holdingsOf(h Holdings) Holdings {
	if h == nil {
		return noHoldings{}
	}
	return h
}

// heldRelease is how the artifacts of a release stand in qits-artifacts.
type heldRelease struct {
	// Artifacts are those of the manifest that stand as the release leaves
	// them: held at its version (published), or left out as unchanged.
	Artifacts []publish.Published
	// Missing are those the release always publishes and that are not held.
	Missing []string
	// Unknown are if-changed ones that are not held at the release's version
	// where nothing shows whether they were left out as unchanged.
	Unknown []publish.Published
}

// heldOf asks qits-artifacts for every artifact of the release: the
// packages of its manifest with their SBOMs, its contract docs and its
// images. An image's own SBOM is never missing: the publish step submits it
// where it can, and its failure fails nothing.
//
// An if-changed artifact that is not held may be unchanged, and which
// version holds its content only the publish step can say. The step
// publishes in order and stops at the first error, so something held that
// it publishes later proves that it went past the artifact.
func (s *Service) heldOf(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) (heldRelease, error) {
	var out heldRelease
	m, blocked, tree, err := s.manifest(ctx, r, rel)
	if err != nil {
		return out, err
	}
	reg := holdingsOf(s.Holdings)
	type undecided struct {
		at int
		p  publish.Published
	}
	var maybe []undecided
	reached := -1
	atVersion := map[string]bool{}
	for i, a := range m.Artifacts {
		it := holdings.Item{Type: a.Type, Name: a.Name, Version: m.Version}
		if a.Type == publish.TypeGo {
			it.Name, it.Version = a.Module, m.GoVersion
		}
		p := publish.Published{ID: a.ID, Type: a.Type, Name: a.Name, Version: it.Version}
		held, _, err := reg.Holds(ctx, it)
		switch {
		case err != nil:
			return out, err
		case !held && a.IfChanged:
			maybe = append(maybe, undecided{i, p})
			continue
		case !held:
			out.Missing = append(out.Missing, it.String())
			continue
		}
		p.Outcome = publish.OutcomePublished
		out.Artifacts = append(out.Artifacts, p)
		atVersion[a.ID] = true
		if a.LinkGroup == "" {
			reached = i // a link group's are published at its first member
		}
		if a.SubmitsSbom() {
			doc := holdings.Item{Type: a.Type, Name: a.Name, Version: m.Version, Sbom: true}
			if held, _, err := reg.Holds(ctx, doc); err != nil {
				return out, err
			} else if !held {
				out.Missing = append(out.Missing, doc.String())
			}
		}
	}
	if cd := m.ContractDocs; cd != nil {
		at := len(m.Artifacts)
		it := holdings.Item{Type: publish.TypeDocs, Name: cd.Site(), Version: m.Version}
		p := publish.Published{ID: publish.ContractDocsID, Type: it.Type, Name: it.Name, Version: it.Version}
		held, _, err := reg.Holds(ctx, it)
		switch {
		case err != nil:
			return out, err
		case held:
			p.Outcome, reached = publish.OutcomePublished, at
			out.Artifacts = append(out.Artifacts, p)
		case cd.Always() || slices.ContainsFunc(cd.Packages, func(d publish.ContractDocsPackage) bool { return atVersion[d.ArtifactID] }):
			out.Missing = append(out.Missing, it.String())
		default:
			maybe = append(maybe, undecided{at, p})
		}
	}
	images, err := s.pushedImages(ctx, r, rel, s.imageNames(ctx, r, text(rel.ReleaseSha), blocked), tree)
	if err != nil {
		return out, err
	}
	for _, name := range images {
		it := holdings.Item{Type: holdings.TypeImage, Name: name, Version: rel.Version}
		held, _, err := reg.Holds(ctx, it)
		if err != nil {
			return out, err
		}
		if !held {
			out.Missing = append(out.Missing, it.String())
		}
		if len(maybe) == 0 {
			continue
		}
		// The images' SBOMs are the last the step uploads.
		it.Sbom = true
		if held, _, err = reg.Holds(ctx, it); err != nil {
			return out, err
		} else if held {
			reached = len(m.Artifacts) + 1
		}
	}
	for _, u := range maybe {
		if u.at < reached {
			u.p.Outcome = publish.OutcomeUnchanged
			out.Artifacts = append(out.Artifacts, u.p)
			continue
		}
		out.Unknown = append(out.Unknown, u.p)
	}
	return out, nil
}

// pushedImages are the names the release's image builds push, of names.
func (s *Service) pushedImages(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease, names, tree []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	asks, why, err := s.imageAsks(ctx, r, rel, 0, dockerfileDirOf(tree), names)
	if err != nil {
		return nil, err
	}
	if why != "" {
		return nil, errors.New(why)
	}
	var out []string
	for _, b := range asks {
		if b.pushes() {
			out = append(out, b.Name)
		}
	}
	return out, nil
}

// unreadPublish is what is known of a publish step that exited 0 and whose
// log could not be read: exactly one of summary, failed and again, or wait
// while qits-artifacts does not say and it is asked again.
type unreadPublish struct {
	summary             *publish.Summary
	failed, again, wait string
}

// settleUnread asks qits-artifacts what run, a publish step that exited 0
// at run.ExitedAt with logErr on its log, left of its release (qits-5285:
// before, its exit code alone passed the phase, qits-3937).
func (s *Service) settleUnread(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun, logErr error) (unreadPublish, error) {
	rel, err := s.queries().GetLatestRelease(ctx, r.ID)
	if err != nil {
		return unreadPublish{}, err
	}
	var h heldRelease
	if rel.Version != w.Name || text(rel.ReleaseSha) != run.Sha {
		err = errors.New("the step is not of the request's latest release")
	} else {
		h, err = s.heldOf(ctx, r, rel)
	}
	unread := "it exited 0 and its log could not be read (" + logErr.Error() + ")"
	switch {
	case err != nil && s.now().Sub(*run.ExitedAt) < holdingsPatience:
		return unreadPublish{wait: "Not decided: " + unread + ", and what qits-artifacts holds of the release is not known yet; it is asked again: " + err.Error()}, nil
	case err != nil:
		return unreadPublish{failed: fmt.Sprintf("%s, and for %s nothing said whether qits-artifacts holds the release; run the publish phase again: %v", unread, holdingsPatience, err)}, nil
	case len(h.Missing) > 0:
		return unreadPublish{failed: unread + ", and qits-artifacts does not hold: " + strings.Join(h.Missing, "; ")}, nil
	case len(h.Unknown) > 0:
		return unreadPublish{again: unread + ", and whether these if-changed artifacts were published or are unchanged is unknown: " + strings.Join(namesOf(h.Unknown), "; ")}, nil
	}
	return unreadPublish{summary: &publish.Summary{Artifacts: h.Artifacts}}, nil
}

func namesOf(ps []publish.Published) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Type+" "+p.Name+" "+p.Version)
	}
	return out
}

// MissingArtifacts names the release's artifacts that qits-artifacts does
// not hold (requests.ArtifactPublisher). An if-changed one that is not there
// is unchanged when the publish step's summary says so, and missing when the
// summary says it was published. When nothing says which, it is named too:
// only publishing again can tell.
func (s *Service) MissingArtifacts(ctx context.Context, r store.ReleaseRequest, rel store.ReleaseRelease) ([]string, error) {
	h, err := s.heldOf(ctx, r, rel)
	if err != nil {
		return nil, err
	}
	outcomes, err := s.publishedOutcomes(ctx, r.ID, rel)
	if err != nil {
		return nil, err
	}
	var gone []publish.Published
	for _, p := range h.Artifacts {
		if o := outcomes[p.ID]; p.Outcome == publish.OutcomeUnchanged && (o == publish.OutcomePublished || o == publish.OutcomePresent) {
			gone = append(gone, p)
		}
	}
	for _, p := range h.Unknown {
		if outcomes[p.ID] != publish.OutcomeUnchanged {
			gone = append(gone, p)
		}
	}
	return append(h.Missing, namesOf(gone)...), nil
}

// publishedOutcomes is what the release's last publish step said of each
// artifact, by its id in the manifest; empty when it left no summary.
func (s *Service) publishedOutcomes(ctx context.Context, requestID string, rel store.ReleaseRelease) (map[string]string, error) {
	w, err := s.queries().GetWorktreeByName(ctx, store.GetWorktreeByNameParams{RequestID: requestID, Kind: apigen.ReleaseWorktreeKindRelease.String(), Name: rel.Version})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	runs, err := s.queries().ListStepsOfMove(ctx, store.ListStepsOfMoveParams{WorktreeID: w.ID, Generation: w.Generation})
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, run := range runs {
		if !isPublishArtifacts(run) {
			continue
		}
		sum, _ := publish.ParseSummary(text(run.LogTail))
		for _, p := range sum.Artifacts {
			out[p.ID] = p.Outcome
		}
	}
	return out, nil
}
