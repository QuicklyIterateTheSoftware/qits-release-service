package requests

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// hunk is one hunk of a unified diff: the old side's first line and count,
// and the new side's. A count of 0 is a pure insertion (old) or a pure
// deletion (new); its start is then the line after which it happens.
type hunk struct {
	OldStart, OldLines int
	NewStart, NewLines int
}

var hunkHeader = regexp.MustCompile(`(?m)^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@`)

// parseHunks reads the hunk headers of a unified diff. A count left out is
// 1, as diff writes it.
func parseHunks(diff string) []hunk {
	var out []hunk
	for _, m := range hunkHeader.FindAllStringSubmatch(diff, -1) {
		n := func(s string, def int) int {
			if s == "" {
				return def
			}
			v, _ := strconv.Atoi(s)
			return v
		}
		out = append(out, hunk{OldStart: n(m[1], 0), OldLines: n(m[2], 1), NewStart: n(m[3], 0), NewLines: n(m[4], 1)})
	}
	return out
}

// remap follows the lines start..end of a file's old side through its
// hunks to the new side. Lines before or after every hunk keep their text
// and shift by the lines the hunks before them added or removed. A hunk
// that touches the range (its old lines overlap it, or it inserts between
// two of its lines) means the anchored lines were edited: outdated, and
// the range stays where it was.
func remap(start, end int, hunks []hunk) (newStart, newEnd int, outdated bool) {
	delta := 0
	for _, h := range hunks {
		if h.OldLines == 0 {
			// An insertion after line OldStart.
			switch {
			case h.OldStart < start:
				delta += h.NewLines
			case h.OldStart < end:
				return start, end, true
			}
			continue
		}
		last := h.OldStart + h.OldLines - 1
		switch {
		case last < start:
			delta += h.NewLines - h.OldLines
		case h.OldStart > end:
		default:
			return start, end, true
		}
	}
	return start + delta, end + delta, false
}

// touches says whether a hunk's new side covers any of the lines
// start..end: the lines a branch's change wrote there. A pure deletion
// covers the place it removed lines from, when that is inside the range.
func touches(start, end int, hunks []hunk) bool {
	for _, h := range hunks {
		if h.NewLines == 0 {
			if h.NewStart >= start && h.NewStart < end {
				return true
			}
			continue
		}
		if h.NewStart <= end && h.NewStart+h.NewLines-1 >= start {
			return true
		}
	}
	return false
}

// deleted says whether a githost change type is a deletion.
func deleted(changeType string) bool {
	return strings.HasPrefix(strings.ToUpper(changeType), "DELETE")
}

// reanchor moves the anchors of the request's unresolved, not outdated
// threads onto the fold sha that just landed: the githost's changes
// between the fold an anchor stands on and sha say whether its file was
// renamed or deleted, and the file's diff how its lines moved. It runs
// after the fold's own transaction, as the fold's follow-up; the moves go
// in one write of their own. A githost that cannot answer now leaves the
// thread where it is, and the next fold moves it from there.
func (s *Service) reanchor(ctx context.Context, id, sha string) error {
	r, err := s.queries().GetRequest(ctx, id)
	if err != nil {
		return err
	}
	threads, err := s.queries().ListThreadsToReanchor(ctx, store.ListThreadsToReanchorParams{RequestID: id, Sha: sha})
	if err != nil || len(threads) == 0 {
		return err
	}
	var moves []store.MoveAnchorParams
	for _, t := range threads {
		if t.AnchorSha == nil || t.AnchorLineStart == nil || t.AnchorLineEnd == nil {
			continue
		}
		m, ok := s.follow(ctx, r, *t.AnchorSha, sha, *t.AnchorPath, int(*t.AnchorLineStart), int(*t.AnchorLineEnd))
		if !ok {
			continue
		}
		m.ID, m.FromSha = t.ID, *t.AnchorSha
		moves = append(moves, m)
	}
	if len(moves) == 0 {
		return nil
	}
	return s.tx(ctx, r.RepoID, func(q *store.Queries) error {
		for _, m := range moves {
			if _, err := q.MoveAnchor(ctx, m); err != nil {
				return err
			}
		}
		return nil
	})
}

// follow maps path:start-end at the fold from onto the fold to. ok is
// false when the githost cannot tell now. An outdated anchor keeps its
// position and the fold it was read on.
func (s *Service) follow(ctx context.Context, r store.ReleaseRequest, from, to, path string, start, end int) (store.MoveAnchorParams, bool) {
	stay := store.MoveAnchorParams{Path: &path, LineStart: ptr(int32(start)), LineEnd: ptr(int32(end)), Sha: from, Outdated: true}
	gone := func(err error) bool {
		return errors.Is(err, githost.ErrNoSuchRev) || errors.Is(err, githost.ErrNotFound)
	}
	ch, err := s.Githost.Changes(ctx, r.RepoID, to, from)
	if gone(err) {
		return stay, true
	}
	if err != nil {
		s.log().Warn("a review thread's anchor waits for the githost", "request", r.QualifiedID, "error", err)
		return store.MoveAnchorParams{}, false
	}
	// The file the anchor's path was: renamed from it first, else changed in place.
	var change *githost.FileChange
	for i, f := range ch.Files {
		if f.OldPath != nil && *f.OldPath == path {
			change = &ch.Files[i]
			break
		}
	}
	for i, f := range ch.Files {
		if change == nil && f.Path == path {
			change = &ch.Files[i]
		}
	}
	if change == nil && !ch.Truncated {
		return store.MoveAnchorParams{Path: &path, LineStart: ptr(int32(start)), LineEnd: ptr(int32(end)), Sha: to}, true
	}
	newPath, oldPath := path, ""
	if change != nil {
		if deleted(change.ChangeType) {
			return stay, true
		}
		if change.Path != path {
			newPath, oldPath = change.Path, path
		}
	}
	d, err := s.Githost.DiffFrom(ctx, r.RepoID, to, from, newPath, oldPath)
	if gone(err) {
		return stay, true
	}
	if err != nil {
		s.log().Warn("a review thread's anchor waits for the githost", "request", r.QualifiedID, "error", err)
		return store.MoveAnchorParams{}, false
	}
	if d.Truncated || deleted(d.ChangeType) {
		return stay, true
	}
	ns, ne, outdated := remap(start, end, parseHunks(d.Diff))
	if outdated {
		return stay, true
	}
	return store.MoveAnchorParams{Path: &newPath, LineStart: ptr(int32(ns)), LineEnd: ptr(int32(ne)), Sha: to}, true
}
