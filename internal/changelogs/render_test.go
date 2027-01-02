package changelogs

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/githost"
)

// Same pattern as internal/automations/bump.go's ticketsLine.
var automationsTicketsLine = regexp.MustCompile("^associated tickets:((?: `[A-Za-z0-9][A-Za-z0-9-]*-[0-9]{1,18}`)*)$")

func lastNonEmptyLine(s string) string {
	last := ""
	for _, line := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			last = line
		}
	}
	return last
}

func TestRenderGroupingSyntheticFilteringAndFooter(t *testing.T) {
	commits := []githost.Commit{
		{Hash: "1111111aaaa", ShortHash: "1111111", Message: "release(2026.1231.120000): release request qrels-rr-540", Parents: []string{"2222222"}},
		{Hash: "2222222bbbb", ShortHash: "2222222", Message: "Release request qrels-rr-540: ticket/qits-6109, ticket/qits-9", Parents: []string{"p1", "p2"}},
		{Hash: "3333333cccc", ShortHash: "3333333", Message: "Release 2026.1230.100000 is deployed; finalizing refs/heads/main", Parents: []string{"p3", "p4"}},
		{Hash: "4444444dddd", ShortHash: "4444444", Message: "feat(qits-6109): publish per-release changelogs\n\nBody mentions qits-9999 which must not leak"},
		{Hash: "5555555eeee", ShortHash: "5555555", Message: "fix(qits-9)!: avoid crash on empty response (see qrels-rr-12, qits-i-7)"},
		{Hash: "6666666ffff", ShortHash: "6666666", Message: "chore(qits-500, qits-501): bump(targeted): 3 dependencies"},
		{Hash: "7777777aaaa", ShortHash: "7777777", Message: "bump(qits-502): 1 dependencies"},
		{Hash: "8888888bbbb", ShortHash: "8888888", Message: "docs(qits-10): document changelog format for 2026-12-31"},
		{Hash: "9999999cccc", ShortHash: "9999999", Message: "refactor(alpha-2): clean up helpers"},
		{Hash: "aaaaaaa1111", ShortHash: "aaaaaaa", Message: "Revert previous experiment"},
	}
	md := Render(Input{
		Repository:     "qits-release-service",
		Version:        "2026.1231.120000",
		PrevTag:        "2026.1230.100000",
		Domain:         "example.test",
		Commits:        commits,
		Truncated:      true,
		SourceBranches: []string{"ticket/qits-6109", "epic/alpha-10", "maintenance/bump", "main"},
		TicketTitles: map[string]string{
			"qits-6109": "Restore per-release changelog\npublication",
			"qits-9":    "Handle empty responses",
		},
		Report: &ReportHighlights{
			Tests:       150,
			Skipped:     2,
			Lines:       1000,
			Covered:     855,
			HasPrev:     true,
			PrevVersion: "2026.1230.100000",
			PrevTests:   146,
			PrevLines:   1000,
			PrevCovered: 850,
		},
	})

	// Synthetic commits must be filtered out.
	for _, forbidden := range []string{
		"release(2026.1231.120000)",
		"Release request qrels-rr-540",
		"finalizing refs/heads/main",
	} {
		if strings.Contains(md, forbidden) {
			t.Errorf("synthetic commit %q should be filtered out:\n%s", forbidden, md)
		}
	}

	// Required headings & grouped commits.
	for _, want := range []string{
		"# qits-release-service 2026.1231.120000",
		"## Features\n\n- feat(qits-6109): publish per-release changelogs (`4444444`)",
		"## Fixes\n\n- fix(qits-9)!: avoid crash on empty response (see qrels-rr-12, qits-i-7) (`5555555`)",
		"## Maintenance\n\n",
		"- chore(qits-500, qits-501): bump(targeted): 3 dependencies (`6666666`)",
		"- bump(qits-502): 1 dependencies (`7777777`)",
		"- docs(qits-10): document changelog format for 2026-12-31 (`8888888`)",
		"- refactor(alpha-2): clean up helpers (`9999999`)",
		"## Other changes\n\n- Revert previous experiment (`aaaaaaa`)",
		"_Additional older commits omitted._",
		"## Tickets\n\n",
		"- [`alpha-2`](https://qits.example.test/work/detail/alpha-2)",
		"- [`alpha-10`](https://qits.example.test/work/detail/alpha-10)",
		"- [`qits-9`](https://qits.example.test/work/detail/qits-9) — Handle empty responses",
		"- [`qits-10`](https://qits.example.test/work/detail/qits-10)",
		"- [`qits-6109`](https://qits.example.test/work/detail/qits-6109) — Restore per-release changelog publication",
		"## Report highlights\n\n",
		"- Tests: 150 (2 skipped) (+4 vs 2026.1230.100000)",
		"- Line coverage: 85.5% (855/1000) (+0.5% vs 2026.1230.100000)",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("missing %q in:\n%s", want, md)
		}
	}
	if strings.Contains(md, "/projects/") {
		t.Errorf("unexpected /projects/ path in:\n%s", md)
	}

	// Footer must exclude bump transitive tickets (qits-500/501/502), body-only
	// tickets (qits-9999), release requests (qrels-rr-12), ideas (qits-i-7),
	// and ISO dates (2026-12-31), sorted by project then numeric ID.
	wantFooter := "associated tickets: `alpha-2` `alpha-10` `qits-9` `qits-10` `qits-6109`"
	gotFooter := lastNonEmptyLine(md)
	if gotFooter != wantFooter {
		t.Fatalf("footer = %q, want %q\nfull:\n%s", gotFooter, wantFooter, md)
	}
	if !automationsTicketsLine.MatchString(gotFooter) {
		t.Fatalf("footer %q fails automations.ticketsLine", gotFooter)
	}
}

func TestRenderAllMaintenanceTypesAndOmittedSections(t *testing.T) {
	types := []string{"chore", "build", "ci", "deps", "refactor", "perf", "style", "test", "docs", "contracts"}
	var commits []githost.Commit
	for _, typ := range types {
		commits = append(commits, githost.Commit{Hash: "abcdef1234567890", Message: typ + ": sample work"})
	}
	md := Render(Input{
		Repository: "qits-sample",
		Version:    "2026.1231.1",
		Commits:    commits,
	})
	if !strings.Contains(md, "## Maintenance") {
		t.Fatalf("expected ## Maintenance:\n%s", md)
	}
	for _, absent := range []string{"## Features", "## Fixes", "## Other changes", "## Tickets", "## Report highlights", "_Additional older commits omitted._"} {
		if strings.Contains(md, absent) {
			t.Errorf("empty section %q should be omitted:\n%s", absent, md)
		}
	}
	if got := lastNonEmptyLine(md); got != "associated tickets:" || !automationsTicketsLine.MatchString(got) {
		t.Fatalf("empty footer = %q", got)
	}
}

func TestRenderFirstReleaseAndEmptyDiffFallbacks(t *testing.T) {
	first := Render(Input{
		Repository: "qits-new-app",
		Version:    "2026.1231.1",
		Commits: []githost.Commit{
			{Hash: "1111111", Message: "release(2026.1231.1): release request new-rr-1"},
		},
	})
	if !strings.Contains(first, "_Initial release._") {
		t.Errorf("expected initial release fallback:\n%s", first)
	}
	if got := lastNonEmptyLine(first); got != "associated tickets:" || !automationsTicketsLine.MatchString(got) {
		t.Fatalf("footer = %q", got)
	}

	empty := Render(Input{
		Repository: "qits-existing-app",
		Version:    "2026.1231.2",
		PrevTag:    "2026.1231.1",
		Commits:    nil,
	})
	if !strings.Contains(empty, "_No changes recorded since 2026.1231.1._") {
		t.Errorf("expected empty diff fallback:\n%s", empty)
	}
	if got := lastNonEmptyLine(empty); got != "associated tickets:" || !automationsTicketsLine.MatchString(got) {
		t.Fatalf("footer = %q", got)
	}
}

func TestExtractTicketsBranchFormsAndSorting(t *testing.T) {
	ids := ExtractTickets(
		[]string{
			"main",
			"ticket/qits-100",
			"ticket/qits-20-extra-work",
			"epic/qits-3",
			"ticket/beta-2/sub",
			"maintenance/bump",
			"rel/ci-rr-1/fold",
		},
		[]githost.Commit{
			{Message: "feat(QITS-20, beta-11): uppercase dedup and numeric sort"},
			{Message: "chore(qits-777): bump(qits-888): 2 dependencies"},
			{Message: "fix: mention qrels-rr-99 and qits-i-42 and @worker-38"},
		},
	)
	want := []string{"beta-2", "beta-11", "qits-3", "qits-20", "qits-100"}
	if !slices.Equal(ids, want) {
		t.Fatalf("ExtractTickets = %v, want %v", ids, want)
	}
}

func TestRenderTicketWithoutDomainAndReportNoChange(t *testing.T) {
	md := Render(Input{
		Repository:     "qits-x",
		Version:        "2026.1231.3",
		SourceBranches: []string{"ticket/qits-5"},
		TicketTitles:   map[string]string{"qits-5": "Plain title"},
		Report: &ReportHighlights{
			Tests:       10,
			Lines:       100,
			Covered:     80,
			HasPrev:     true,
			PrevVersion: "2026.1231.2",
			PrevTests:   10,
			PrevLines:   100,
			PrevCovered: 80,
		},
	})
	if !strings.Contains(md, "- `qits-5` — Plain title") {
		t.Errorf("expected plain ticket bullet without domain:\n%s", md)
	}
	ws := Render(Input{
		Repository:     "qits-x",
		Version:        "2026.1231.3",
		Domain:         "   ",
		SourceBranches: []string{"ticket/qits-5"},
		TicketTitles:   map[string]string{"qits-5": "Plain title"},
	})
	if !strings.Contains(ws, "- `qits-5` — Plain title") {
		t.Errorf("expected plain ticket bullet with whitespace-only domain:\n%s", ws)
	}
	if !strings.Contains(md, "- Tests: 10 (no change vs 2026.1231.2)") ||
		!strings.Contains(md, "- Line coverage: 80.0% (80/100) (no change vs 2026.1231.2)") {
		t.Errorf("expected no-change report highlights:\n%s", md)
	}
}

func TestRenderDependenciesSectionDeduplicatedAndWithoutTransitiveTickets(t *testing.T) {
	commits := []githost.Commit{
		{
			Hash: "aaaa111",
			Message: "chore(qits-900, qits-901): bump(platform): 2 dependencies\n\n" +
				"- go qits.example.test/qits-lib v0.20261231.1 -> v0.20270102.100 (go.mod)\n\n" +
				"Release notes:\n" +
				"- qits-lib 2027.102.100: https://qits.example.test/projects/qits/components/qits-lib/code?tag=2027.102.100&path=docs%2Frelease-notes%2F2027.102.100%2FCHANGELOG.md\n" +
				"- qits-lib 2027.102.20: https://qits.example.test/projects/qits/components/qits-lib/code?tag=2027.102.20&path=docs%2Frelease-notes%2F2027.102.20%2FCHANGELOG.md\n" +
				"- alpha-lib 2026.1201.1: https://qits.example.test/projects/qits/components/alpha-lib/docs/@changelog/alpha-lib/-/2026.1201.1\n",
		},
		{
			Hash: "bbbb222",
			Message: "chore(qits-902): bump(platform): 1 dependencies\n\n" +
				"Release notes:\n" +
				"- qits-lib 2027.102.20: https://qits.example.test/projects/qits/components/qits-lib/docs/@changelog/qits-lib/-/2027.102.20\n" +
				"- beta-lib 2027.102.5 (docs/release-notes/2027.102.5/CHANGELOG.md)\n",
		},
		{
			Hash:    "cccc333",
			Message: "feat(qits-6230): direct change",
		},
	}
	md := Render(Input{
		Repository:     "qits-consumer-service",
		Version:        "2027.102.140000",
		Domain:         "example.test",
		Commits:        commits,
		SourceBranches: []string{"ticket/qits-6230"},
	})
	wantDeps := "## Dependencies\n\n" +
		"- `alpha-lib` [`2026.1201.1`](https://qits.example.test/projects/qits/components/alpha-lib/docs/@changelog/alpha-lib/-/2026.1201.1)\n" +
		"- `beta-lib` `2027.102.5` (`docs/release-notes/2027.102.5/CHANGELOG.md`)\n" +
		"- `qits-lib` [`2027.102.20`](https://qits.example.test/projects/qits/components/qits-lib/code?tag=2027.102.20&path=docs%2Frelease-notes%2F2027.102.20%2FCHANGELOG.md)\n" +
		"- `qits-lib` [`2027.102.100`](https://qits.example.test/projects/qits/components/qits-lib/code?tag=2027.102.100&path=docs%2Frelease-notes%2F2027.102.100%2FCHANGELOG.md)"
	if !strings.Contains(md, wantDeps) {
		t.Fatalf("missing or misordered ## Dependencies section:\n%s", md)
	}
	// Transitive bump tickets qits-900/901/902 must never leak into ## Tickets or associated tickets:.
	for _, leaked := range []string{"qits-900", "qits-901", "qits-902"} {
		if strings.Contains(md, "[`"+leaked+"`]") || strings.Contains(lastNonEmptyLine(md), leaked) {
			t.Fatalf("transitive bump ticket %s leaked:\n%s", leaked, md)
		}
	}
	if got := lastNonEmptyLine(md); got != "associated tickets: `qits-6230`" {
		t.Fatalf("footer = %q, want associated tickets: `qits-6230`", got)
	}
}
