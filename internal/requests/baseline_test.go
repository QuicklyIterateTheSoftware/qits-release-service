package requests_test

import (
	"fmt"
	"slices"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// What a request is compared with (qits-5227): the base of its changes by its
// version, and the last release before it.

// The base is named by the release whose commit it is, for an open request and
// for one that was released on it; a push to main is no release.
func TestTheBaseNamesItsRelease(t *testing.T) {
	_, s, gh := merging(t)
	one, before := ship(t, s, open(t, s, branch(gh, "ticket/qits-1")).Request)
	if before.changes.Base == nil || before.changes.BaseTag != nil {
		t.Fatalf("no release came before: %+v", before.changes)
	}
	two, before := ship(t, s, open(t, s, branch(gh, "ticket/qits-2")).Request)
	if text(before.changes.BaseTag) != *one.Version || *before.changes.Base != *one.Release.ReleaseSha {
		t.Fatalf("%s: %+v", *one.Version, before.changes)
	}
	if after := readAll(t, s, two.ID).changes; text(after.BaseTag) != *one.Version {
		t.Fatalf("released: %+v", after)
	}
	pushed := gh.Push(repo, "main")
	if c, err := s.ChangesOf(ctx, repo, open(t, s, branch(gh, "ticket/qits-3")).Request.ID, 0); err != nil || *c.Base != pushed || c.BaseTag != nil {
		t.Fatalf("%v %+v", err, c)
	}
}

// The changes are read page by page, each page with the number of them all.
func TestTheChangesByPage(t *testing.T) {
	_, s, gh := setup(t)
	gh.PushFiles(repo, "ticket/qits-1", "a", "b", "c", "d", "e")
	open(t, s, "ticket/qits-1")
	gh.ChangesPage(2)
	for offset, want := range map[int]struct {
		files  []string
		more   bool
		detail string
	}{
		0: {[]string{"a", "b"}, true, "This release touches 5 files; the first 2 are listed"},
		2: {[]string{"c", "d"}, true, "This release touches 5 files; 3 to 4 are listed"},
		4: {[]string{"e"}, false, "This release touches 5 files; 5 to 5 are listed"},
		5: {[]string{}, false, "This release touches 5 files; none is listed from 5 on"},
	} {
		c, err := s.ChangesOf(ctx, repo, "ci-rr-1", offset)
		if err != nil || !slices.Equal(paths(c), want.files) || c.Truncated != want.more || c.Total != 5 || text(c.Detail) != want.detail {
			t.Errorf("from %d: %v %+v %s", offset, err, c, text(c.Detail))
		}
	}
	_, err := s.ChangesOf(ctx, repo, "ci-rr-1", -1)
	refusal(t, err, 400, "offset")
}

// The release a request's numbers are compared with is the last one before it,
// never its own nor a later one.
func TestTheNumbersOfTheReleaseBefore(t *testing.T) {
	env, s, gh := merging(t)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := env.Deps.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	tests := 0
	report := func(v requests.View) {
		tests++
		exec(`insert into release_report (request_id, step_run_id, sha, stored_at, tests, failed, skipped, duration_ms, payload, bytes) values ($1, 1, $2, now(), $3, 0, 0, 1, '{}', 0)`, v.ID, *v.MergedSha, tests)
	}
	released := func(v requests.View) string {
		t.Helper()
		got, err := s.TestReport(ctx, repo, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Released == nil {
			return "none"
		}
		return fmt.Sprintf("%s %s %d", got.Released.Request, text(got.Released.Version), got.Released.Numbers.Tests)
	}
	// release is what a release writes, without the wait for a version of its
	// own second.
	release := func(v requests.View, version string) {
		exec(`insert into release_release (request_id, fold_sha, mode, stage, version, tag, plan, created_at, updated_at, tagged_at)
			values ($1, $2, 'REAL', 'FINALIZED', $3, $3, '{}', now(), now(), now())`, v.ID, *v.MergedSha, version)
		exec(`update release_request set state = 'FINALIZED', version = $2 where id = $1`, v.ID, version)
	}
	var shipped []requests.View
	var want []string
	last := "none"
	for i := range 3 {
		v := open(t, s, branch(gh, fmt.Sprintf("ticket/qits-%d", i))).Request
		if got := released(v); got != last {
			t.Fatalf("open: %s, want %s", got, last)
		}
		report(v)
		release(v, fmt.Sprintf("1.0.%d", i))
		shipped, want = append(shipped, v), append(want, last)
		last = fmt.Sprintf("%s 1.0.%d %d", v.QualifiedID, i, tests)
	}
	// Withdrawn before the next release went out.
	gone := open(t, s, branch(gh, "ticket/gone")).Request
	report(gone)
	if _, err := s.Withdraw(ctx, repo, gone.ID, "", system); err != nil {
		t.Fatal(err)
	}
	shipped, want = append(shipped, gone), append(want, last)
	next := open(t, s, branch(gh, "ticket/next")).Request
	report(next)
	release(next, "1.0.9")
	for i, v := range shipped {
		if got := released(v); got != want[i] {
			t.Errorf("%s: %s, want %s", v.QualifiedID, got, want[i])
		}
	}
}
