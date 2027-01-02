package requests_test

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

func strPtr(s string) *string { return &s }

func fileChange(path, oldPath, kind, oldMode, newMode, oldSha, newSha string) githost.FileChange {
	f := githost.FileChange{Path: path, ChangeType: kind}
	if oldPath != "" {
		f.OldPath = strPtr(oldPath)
	}
	if oldMode != "" {
		f.OldMode = strPtr(oldMode)
	}
	if newMode != "" {
		f.NewMode = strPtr(newMode)
	}
	if oldSha != "" {
		f.OldSha = strPtr(oldSha)
	}
	if newSha != "" {
		f.NewSha = strPtr(newSha)
	}
	return f
}

func enablePlatformDeskForAll(gh *testkit.Githost) {
	gh.AddRepository(testkit.Repo{ID: "w", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-qits", Archetype: "PROJECT"})
	gh.SetFile("w", ".config/qits/project.yml",
		"front_desk:\n  delivery:\n    enabled: true\n    approves: [review-paths, manual-review, config-directory, contract, automation, no-changes]\n")
}

// review-paths matching across directory prefixes, boundary entries, and exact
// files for add, modify, delete, mode change, and renames (into, out of, and
// within protected paths), without matching siblings or unrelated files.
func TestReviewPathsMatchingAndBoundaries(t *testing.T) {
	const settings = "review-paths:\n  - internal/policy/\n  - internal/acl\n  - cmd/secrets.go\n"

	cases := []struct {
		name       string
		files      []githost.FileChange
		wantDetail []string // nil means review-paths must NOT be emitted
	}{
		{
			name: "directory prefix add and nested file sorted",
			files: []githost.FileChange{
				fileChange("internal/policy/sub/z.go", "", "ADDED", "", "100644", "", "a1"),
				fileChange("internal/policy/acl.go", "", "MODIFIED", "100644", "100644", "b1", "b2"),
				fileChange("README.md", "", "MODIFIED", "100644", "100644", "c1", "c2"),
			},
			wantDetail: []string{"internal/policy/acl.go", "internal/policy/sub/z.go"},
		},
		{
			name: "boundary entry matches exact path and child",
			files: []githost.FileChange{
				fileChange("internal/acl", "", "MODIFIED", "100644", "100644", "a1", "a2"),
				fileChange("internal/acl/rules.go", "", "DELETED", "100644", "", "b1", ""),
			},
			wantDetail: []string{"internal/acl", "internal/acl/rules.go"},
		},
		{
			name: "exact file mode change",
			files: []githost.FileChange{
				fileChange("cmd/secrets.go", "", "MODIFIED", "100644", "100755", "a1", "a1"),
			},
			wantDetail: []string{"cmd/secrets.go"},
		},
		{
			name: "rename into protected path",
			files: []githost.FileChange{
				fileChange("internal/policy/moved.go", "pkg/moved.go", "RENAMED", "100644", "100644", "a1", "a1"),
			},
			wantDetail: []string{"internal/policy/moved.go"},
		},
		{
			name: "rename out of protected path records oldPath",
			files: []githost.FileChange{
				fileChange("pkg/escaped.go", "internal/policy/escaped.go", "RENAMED", "100644", "100644", "a1", "a1"),
			},
			wantDetail: []string{"internal/policy/escaped.go"},
		},
		{
			name: "rename within protected paths records both sorted",
			files: []githost.FileChange{
				fileChange("internal/policy/b.go", "internal/policy/a.go", "RENAMED", "100644", "100644", "a1", "a1"),
			},
			wantDetail: []string{"internal/policy/a.go", "internal/policy/b.go"},
		},
		{
			name: "siblings and unrelated files do not trigger review-paths",
			files: []githost.FileChange{
				fileChange("internal/policy", "", "ADDED", "", "100644", "", "a1"),
				fileChange("internal/policy2/x.go", "", "ADDED", "", "100644", "", "b1"),
				fileChange("internal/policy.go", "", "ADDED", "", "100644", "", "c1"),
				fileChange("internal/acl.go", "", "ADDED", "", "100644", "", "d1"),
				fileChange("internal/acl2/x.go", "", "ADDED", "", "100644", "", "e1"),
				fileChange("cmd/secrets.go.bak", "", "ADDED", "", "100644", "", "f1"),
				fileChange(".config/qits/release.yml", "", "MODIFIED", "100644", "100644", "g1", "g2"),
				fileChange("README.md", "", "MODIFIED", "100644", "100644", "h1", "h2"),
			},
			wantDetail: nil,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, s, gh, _ := gated(t)
			gh.SetFile(repo, ".config/qits/release-requests.yml", settings)
			gh.Push(repo, "ticket/qits-1")
			gh.Answer(testkit.ReadChanges, http.StatusOK, githost.Changes{Files: c.files, Total: len(c.files)})

			v := green(t, s, open(t, s, "ticket/qits-1").Request)
			req := need(v, "review-paths")
			if c.wantDetail == nil {
				if req != nil {
					t.Fatalf("unexpected review-paths requirement: %+v", req)
				}
				return
			}
			if req == nil {
				t.Fatalf("expected review-paths requirement, got %+v", v.ApprovalRequirements)
			}
			if req.Reason != "changes paths requiring manual review (.config/qits/release-requests.yml)" {
				t.Fatalf("unexpected reason: %q", req.Reason)
			}
			if !slices.Equal(req.Admits, []string{"person"}) || req.ExcludesAuthors {
				t.Fatalf("unexpected admission: admits=%v excludesAuthors=%v", req.Admits, req.ExcludesAuthors)
			}
			if !slices.Equal(req.Detail, c.wantDetail) {
				t.Fatalf("detail=%q, want %q", req.Detail, c.wantDetail)
			}
		})
	}
}

// Position ordering & independent composition: manual-review (100),
// config-directory (200), review-paths (300), contract (500).
func TestReviewPathsPositionAndIndependence(t *testing.T) {
	_, s, gh, _ := gated(t)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "manual-review: true\nreview-paths:\n  - internal/policy/\n")
	gh.PushFiles(repo, "ticket/qits-1", ".config/qits/release.yml", "internal/policy/acl.go", "golden-masters/index.json")

	v := green(t, s, open(t, s, "ticket/qits-1").Request)
	var ids []string
	for _, r := range v.ApprovalRequirements {
		ids = append(ids, r.ID)
	}
	want := []string{"manual-review", "config-directory", "review-paths", "contract:qits-ci-service"}
	if !slices.Equal(ids, want) {
		t.Fatalf("ids=%v, want %v", ids, want)
	}
}

// Tamper-resistance: when review-paths is non-empty at main, editing, deleting,
// or renaming .config/qits/release-requests.yml raises BOTH config-directory
// and person-only review-paths, blocking desk even when front_desk.delivery.approves
// includes config-directory and review-paths. When review-paths is absent at main,
// editing release-requests.yml raises only config-directory.
func TestReviewPathsTamperResistance(t *testing.T) {
	const activeSettings = "review-paths:\n  - internal/policy/\n"
	const rrPath = ".config/qits/release-requests.yml"

	for name, ch := range map[string]githost.FileChange{
		"modify release-requests.yml": fileChange(rrPath, "", "MODIFIED", "100644", "100644", "a1", "a2"),
		"delete release-requests.yml": fileChange(rrPath, "", "DELETED", "100644", "", "a1", ""),
		"rename release-requests.yml": fileChange(".config/qits/old.yml", rrPath, "RENAMED", "100644", "100644", "a1", "a1"),
	} {
		t.Run(name, func(t *testing.T) {
			_, s, gh, _ := gated(t)
			enablePlatformDeskForAll(gh)
			gh.SetFile(repo, rrPath, activeSettings)
			gh.Push(repo, "ticket/qits-1")
			gh.Answer(testkit.ReadChanges, http.StatusOK, githost.Changes{Files: []githost.FileChange{ch}, Total: 1})

			v := green(t, s, open(t, s, "ticket/qits-1").Request)
			var ids []string
			for _, r := range v.ApprovalRequirements {
				ids = append(ids, r.ID)
			}
			if !slices.Equal(ids, []string{"config-directory", "review-paths"}) {
				t.Fatalf("ids=%v, want [config-directory review-paths]", ids)
			}
			rp := need(v, "review-paths")
			if !slices.Equal(rp.Admits, []string{"person"}) || !slices.Equal(rp.Detail, []string{rrPath}) {
				t.Fatalf("review-paths=%+v", rp)
			}
			// Desk satisfies config-directory (admitted by front_desk.delivery.approves),
			// leaving review-paths open and keeping the fold FOLDED/WAITING.
			v, err := s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, desk)
			if err != nil {
				t.Fatalf("desk approve on config-directory failed: %v", err)
			}
			if v.State != requests.Folded || *v.ApprovalState != requests.ApprovalWaiting {
				t.Fatalf("desk bypassed review-paths: state=%s approval=%s", v.State, *v.ApprovalState)
			}
			if !need(v, "config-directory").Satisfied || need(v, "review-paths").Satisfied {
				t.Fatalf("unexpected satisfaction: %+v", v.ApprovalRequirements)
			}
			// A second desk call is rejected with 403 because only review-paths remains.
			_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, desk)
			refusal(t, err, http.StatusForbidden, "review-paths")

			// Person satisfies review-paths and moves fold to READY.
			v, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, alice)
			if err != nil || v.State != requests.Ready {
				t.Fatalf("person approve failed: err=%v state=%s", err, v.State)
			}
		})
	}

	t.Run("no review-paths at main only raises config-directory", func(t *testing.T) {
		_, s, gh, _ := gated(t)
		enablePlatformDeskForAll(gh)
		gh.PushFiles(repo, "ticket/qits-1", rrPath)
		v := green(t, s, open(t, s, "ticket/qits-1").Request)
		if len(v.ApprovalRequirements) != 1 || v.ApprovalRequirements[0].ID != "config-directory" {
			t.Fatalf("got %+v, want config-directory only", v.ApprovalRequirements)
		}
	})
}

// Role admission: person (author or not) and admin-agent (author or not) are
// admitted for review-paths; workspace agent and delivery desk receive 403 even
// when front_desk.delivery.approves lists review-paths, manual-review, and
// config-directory.
func TestReviewPathsRoleAdmission(t *testing.T) {
	_, s, gh, _ := gated(t)
	enablePlatformDeskForAll(gh)
	gh.SetFile(repo, ".config/qits/release-requests.yml", "review-paths:\n  - internal/policy/\n")
	gh.PushFiles(repo, "ticket/qits-1", "internal/policy/acl.go")

	v := green(t, s, open(t, s, "ticket/qits-1").Request)
	sha := *v.MergedSha
	rp := need(v, "review-paths")
	if rp == nil || !slices.Equal(rp.Admits, []string{"person"}) {
		t.Fatalf("got %+v", v.ApprovalRequirements)
	}

	// Eligibility excludes desk and agent; includes person and admin-agent.
	for name, c := range map[string]requests.Caller{"desk": desk, "claimless desk": claimless, "agent": agent, "hen": hen} {
		e, err := s.EligibilityOf(ctx, repo, v.ID, c)
		if err != nil {
			t.Fatalf("%s eligibility: %v", name, err)
		}
		if slices.Contains(e.EligibleRequirementIds, "review-paths") {
			t.Fatalf("%s should not be eligible for review-paths: %+v", name, e)
		}
		_, err = s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha, nil, c)
		refusal(t, err, http.StatusForbidden, "review-paths")
	}

	// Admin-agent (even when author) succeeds.
	foxAuthor := fox
	foxAuthor.Principal, foxAuthor.Subject = "tester", "tester"
	foxAuthor.Roles = []string{"qits:agent", "qits:admin-agent", "clients/tester"}
	v, err := s.Decide(ctx, repo, v.ID, requests.DecisionApproved, sha, nil, foxAuthor)
	if err != nil || v.State != requests.Ready {
		t.Fatalf("admin-agent approve failed: err=%v state=%s", err, v.State)
	}

	// Person (author) succeeds on a fresh request.
	if _, err := s.Withdraw(ctx, repo, v.ID, "done", system); err != nil {
		t.Fatal(err)
	}
	gh.PushFiles(repo, "ticket/qits-2", "internal/policy/acl.go")
	v2 := green(t, s, open(t, s, "ticket/qits-2").Request)
	tester := alice
	tester.Principal, tester.Subject = "tester", "tester"
	v2, err = s.Decide(ctx, repo, v2.ID, requests.DecisionApproved, *v2.MergedSha, nil, tester)
	if err != nil || v2.State != requests.Ready {
		t.Fatalf("person author approve failed: err=%v state=%s", err, v2.State)
	}
}

// Fail-closed behavior:
//   - Malformed YAML at main: person-only manual-review with Items: nil (rejects
//     desk even when deskApproves["manual-review"] is set; does not carry across folds).
//   - Invalid review-paths at main: person-only review-paths with error in Detail
//     and Items: nil (rejects desk; does not carry across folds).
//   - Truncated changes with non-empty review-paths: person-only review-paths with
//     cut-off sentinel in Detail and Items: nil (rejects desk; does not carry).
//   - Transient githost error reading release-requests.yml: returns ErrGithost.
func TestReviewPathsFailClosed(t *testing.T) {
	t.Run("malformed YAML is person-only and never carries", func(t *testing.T) {
		_, s, gh, _ := gated(t)
		enablePlatformDeskForAll(gh)
		gh.SetFile(repo, ".config/qits/release-requests.yml", "manual-review: [\n")
		gh.PushFiles(repo, "ticket/qits-1", "code.go")

		v := green(t, s, open(t, s, "ticket/qits-1").Request)
		mr := need(v, "manual-review")
		if mr == nil || !slices.Equal(mr.Admits, []string{"person"}) {
			t.Fatalf("malformed YAML requirement: %+v", v.ApprovalRequirements)
		}
		// Desk is rejected even though front_desk.delivery.approves includes manual-review.
		_, err := s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, desk)
		refusal(t, err, http.StatusForbidden, "manual-review")

		// Person REQUEST approval satisfies current fold, but does NOT carry (Items == nil).
		v = approveRequest(t, s, v)
		v = green(t, s, refold(t, s, gh, v, "ticket/qits-1", "other.go"))
		if v.State != requests.Folded || *v.ApprovalState != requests.ApprovalWaiting || need(v, "manual-review").Satisfied {
			t.Fatalf("malformed YAML approval carried: %s %+v", v.State, v.ApprovalRequirements)
		}
	})

	t.Run("invalid review-paths is person-only with error detail and never carries", func(t *testing.T) {
		_, s, gh, _ := gated(t)
		enablePlatformDeskForAll(gh)
		gh.SetFile(repo, ".config/qits/release-requests.yml", "review-paths:\n  - internal/policy/*\n")
		gh.PushFiles(repo, "ticket/qits-1", "code.go")

		v := green(t, s, open(t, s, "ticket/qits-1").Request)
		rp := need(v, "review-paths")
		if rp == nil || !slices.Equal(rp.Admits, []string{"person"}) ||
			rp.Reason != "invalid review-paths in .config/qits/release-requests.yml" ||
			len(rp.Detail) != 1 || !strings.Contains(rp.Detail[0], "not supported") {
			t.Fatalf("invalid review-paths requirement: %+v", v.ApprovalRequirements)
		}
		_, err := s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, desk)
		refusal(t, err, http.StatusForbidden, "review-paths")

		// Person REQUEST approval does not carry to a new fold (Items == nil).
		v = approveRequest(t, s, v)
		v = green(t, s, refold(t, s, gh, v, "ticket/qits-1", "other.go"))
		if v.State != requests.Folded || *v.ApprovalState != requests.ApprovalWaiting || need(v, "review-paths").Satisfied {
			t.Fatalf("invalid review-paths approval carried: %s %+v", v.State, v.ApprovalRequirements)
		}
	})

	t.Run("truncated changes with non-empty review-paths fails closed", func(t *testing.T) {
		_, s, gh, _ := gated(t)
		enablePlatformDeskForAll(gh)
		gh.SetFile(repo, ".config/qits/release-requests.yml", "review-paths:\n  - internal/policy/\n")
		gh.PushFiles(repo, "ticket/qits-1", "internal/policy/b.go", "internal/policy/a.go")
		gh.Answer(testkit.ReadChanges, http.StatusOK, githost.Changes{
			Truncated: true,
			Total:     5000,
			Files: []githost.FileChange{
				fileChange("internal/policy/b.go", "", "ADDED", "", "100644", "", "b1"),
				fileChange("internal/policy/a.go", "", "ADDED", "", "100644", "", "a1"),
			},
		})

		v := green(t, s, open(t, s, "ticket/qits-1").Request)
		rp := need(v, "review-paths")
		wantDetail := []string{"internal/policy/a.go", "internal/policy/b.go", "(the list of changes is cut off)"}
		if rp == nil || !slices.Equal(rp.Admits, []string{"person"}) || !slices.Equal(rp.Detail, wantDetail) {
			t.Fatalf("truncated review-paths: %+v", rp)
		}
		_, err := s.Decide(ctx, repo, v.ID, requests.DecisionApproved, *v.MergedSha, nil, desk)
		refusal(t, err, http.StatusForbidden, "review-paths")

		// REQUEST approval holds only for that exact fold, never carries.
		v = approveRequest(t, s, v)
		gh.Answer(testkit.ReadChanges, 0, nil)
		v = green(t, s, refold(t, s, gh, v, "main", "unrelated.go"))
		if v.State != requests.Folded || need(v, "review-paths").Satisfied {
			t.Fatalf("truncated approval carried: %s %+v", v.State, v.ApprovalRequirements)
		}
	})

	t.Run("transient githost error returns ErrGithost", func(t *testing.T) {
		_, s, gh, _ := gated(t)
		gh.PushFiles(repo, "ticket/qits-1", "code.go")
		v := open(t, s, "ticket/qits-1").Request
		verdict(t, s, v, requests.VerdictGreen, "")
		gh.Answer(testkit.ReadFile, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
		if err := s.Evaluate(ctx, v.ID); !errors.Is(err, requests.ErrGithost) {
			t.Fatalf("got err=%v, want ErrGithost", err)
		}
		got := get(t, s, v.ID)
		if got.State != requests.Folded || gateOf(got, requests.KindApproval).State != requests.GatePending {
			t.Fatalf("unexpected state while githost down: %s %+v", got.State, got.QualityGates)
		}
	})
}

// REQUEST approval carry & invalidation for review-paths:
//   - Carries across unrelated branch pushes, main moves, and joins.
//   - Invalidates when an approved protected file changes again, another
//     protected file is added, deleted, renamed, mode-changed, or its base
//     changes on reread.
func TestReviewPathsCarryAndInvalidation(t *testing.T) {
	const settings = "review-paths:\n  - internal/policy/\n"
	const aclFile = "internal/policy/acl.go"
	const secondFile = "internal/policy/secrets.go"

	t.Run("carries across unrelated pushes, main moves, and joins", func(t *testing.T) {
		env, s, gh, _ := gated(t)
		gh.SetFile(repo, ".config/qits/release-requests.yml", settings)
		gh.PushContent(repo, configBranch, aclFile, "v1")
		v := approveRequest(t, s, green(t, s, open(t, s, configBranch).Request))
		first := *v.MergedSha

		for name, by := range map[string]refoldBy{
			"unrelated branch push": func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
				return refold(t, s, gh, v, configBranch, "README.md")
			},
			"main moved": func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
				return refold(t, s, gh, v, "main", "other.go")
			},
			"main moved in protected dir": func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
				return refold(t, s, gh, v, "main", secondFile)
			},
			"unrelated branch joined": byJoin("ticket/qits-2"),
		} {
			old := *v.MergedSha
			v = green(t, s, by(t, s, gh, v))
			if *v.MergedSha == old {
				t.Fatalf("%s: no new fold", name)
			}
			rp := need(v, "review-paths")
			if rp == nil || !rp.Satisfied || rp.SatisfiedBy == nil || rp.SatisfiedBy.MergedSha != first || v.State != requests.Ready {
				t.Fatalf("%s: did not carry: state=%s rp=%+v", name, v.State, rp)
			}
			if got := notices(env, *v.MergedSha); slices.Contains(got, "review-paths=OPEN") {
				t.Fatalf("%s: announced OPEN: %v", name, got)
			}
		}
	})

	t.Run("invalidates on second edit, new protected file, or join touching protected path", func(t *testing.T) {
		for name, after := range map[string]refoldBy{
			"same protected file modified again": func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
				gh.PushContent(repo, configBranch, aclFile, "v2")
				return refold(t, s, gh, v, "main")
			},
			"another protected file added": func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
				gh.PushContent(repo, configBranch, secondFile, "v1")
				return refold(t, s, gh, v, "main")
			},
			"joined branch touches protected path": func(t *testing.T, s *requests.Service, gh *testkit.Githost, v requests.View) requests.View {
				gh.PushContent(repo, "ticket/qits-2", secondFile, "v1")
				return byJoin("ticket/qits-2")(t, s, gh, v)
			},
		} {
			t.Run(name, func(t *testing.T) {
				env, s, gh, _ := gated(t)
				gh.SetFile(repo, ".config/qits/release-requests.yml", settings)
				gh.PushContent(repo, configBranch, aclFile, "v1")
				v := approveRequest(t, s, green(t, s, open(t, s, configBranch).Request))

				v = green(t, s, after(t, s, gh, v))
				rp := need(v, "review-paths")
				if v.State != requests.Folded || *v.ApprovalState != requests.ApprovalWaiting || rp == nil || rp.Satisfied {
					t.Fatalf("expected invalidation: state=%s rp=%+v", v.State, rp)
				}
				if got := notices(env, *v.MergedSha); !slices.Contains(got, "review-paths=OPEN") {
					t.Fatalf("expected review-paths=OPEN notice, got %v", got)
				}
			})
		}
	})

	t.Run("invalidates on delete, rename, and mode change", func(t *testing.T) {
		initial := githost.Changes{
			Files: []githost.FileChange{fileChange(aclFile, "", "MODIFIED", "100644", "100644", "111", "222")},
			Total: 1,
		}
		mutations := map[string]githost.Changes{
			"deleted": {
				Files: []githost.FileChange{fileChange(aclFile, "", "DELETED", "100644", "", "111", "")},
				Total: 1,
			},
			"renamed out": {
				Files: []githost.FileChange{fileChange("docs/acl.go", aclFile, "RENAMED", "100644", "100644", "111", "222")},
				Total: 1,
			},
			"mode changed": {
				Files: []githost.FileChange{fileChange(aclFile, "", "MODIFIED", "100644", "100755", "111", "222")},
				Total: 1,
			},
		}
		for name, mutated := range mutations {
			t.Run(name, func(t *testing.T) {
				_, s, gh, _ := gated(t)
				gh.SetFile(repo, ".config/qits/release-requests.yml", settings)
				gh.Push(repo, configBranch)
				gh.Answer(testkit.ReadChanges, http.StatusOK, initial)

				v := approveRequest(t, s, green(t, s, open(t, s, configBranch).Request))
				gh.Answer(testkit.ReadChanges, http.StatusOK, mutated)
				v = green(t, s, refold(t, s, gh, v, "main"))
				rp := need(v, "review-paths")
				if v.State != requests.Folded || *v.ApprovalState != requests.ApprovalWaiting || rp == nil || rp.Satisfied {
					t.Fatalf("%s did not invalidate: state=%s rp=%+v", name, v.State, rp)
				}
			})
		}
	})

	t.Run("invalidates when protected file base changes on reread", func(t *testing.T) {
		_, s, gh, v := onItsBase(t, changing(aclFile+"=1", secondFile+"=1"))
		gh.SetFile(repo, ".config/qits/release-requests.yml", settings)
		// Trigger a reread with review-paths active on main.
		mainMoves(gh, changing(aclFile+"=1", secondFile+"=1"))
		v = evaluate(t, s, v)
		if rp := need(v, "review-paths"); rp == nil || rp.Satisfied {
			t.Fatalf("expected open review-paths: %+v", v.ApprovalRequirements)
		}
		v = decide(t, s, v, apigen.ApprovalKindRequest)
		if v.State != requests.Ready {
			t.Fatalf("expected READY, got %s", v.State)
		}
		// Narrowing (aclFile already on main, secondFile unchanged): stays READY.
		mainMoves(gh, changing(secondFile+"=1"))
		if v = evaluate(t, s, v); v.State != requests.Ready || !slices.Equal(need(v, "review-paths").Detail, []string{secondFile}) {
			t.Fatalf("narrowing failed: state=%s reqs=%+v", v.State, v.ApprovalRequirements)
		}
		// Base of secondFile changes on reread: invalidates review-paths!
		mainMoves(gh, changing(secondFile+"=2"))
		if v = evaluate(t, s, v); v.State != requests.Folded || need(v, "review-paths").Satisfied {
			t.Fatalf("base change did not invalidate: state=%s reqs=%+v", v.State, v.ApprovalRequirements)
		}
	})
}
