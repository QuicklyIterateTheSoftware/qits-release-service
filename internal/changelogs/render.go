package changelogs

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/refs"
	"qits.wohlben.eu/qits-release-service/internal/githost"
)

// ReportHighlights holds optional test and coverage metrics for a release,
// with an optional previous release baseline for deltas.
type ReportHighlights struct {
	Tests       int32
	Failed      int32
	Skipped     int32
	Lines       int64
	Covered     int64
	HasPrev     bool
	PrevVersion string
	PrevTests   int32
	PrevLines   int64
	PrevCovered int64
}

// Input describes everything used to render a release's CHANGELOG.md.
type Input struct {
	Repository     string
	Version        string
	PrevTag        string
	Domain         string
	Commits        []githost.Commit
	Truncated      bool
	SourceBranches []string
	// TicketTitles maps normalized ticket ID (lowercase) to its title.
	TicketTitles map[string]string
	Report       *ReportHighlights
}

var (
	releaseStampRe   = regexp.MustCompile(`^release\([^)]+\):`)
	finalizingRe     = regexp.MustCompile(`^Release [0-9A-Za-z._+-]+ is .+; finalizing `)
	foldMergeRe      = regexp.MustCompile(`^Release request [A-Za-z0-9][A-Za-z0-9-]*-rr-[0-9]{1,18}:`)
	conventionalRe   = regexp.MustCompile(`^([A-Za-z]+)(?:\(([^)]*)\))?(!)?:\s*(.+)$`)
	branchItemRe     = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9-]*?-[0-9]{1,18})(?:[-/].*)?$`)
	ticketSplitRe    = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9-]*)-([0-9]{1,18})$`)
	numSegmentRe     = regexp.MustCompile(`^[0-9]{1,18}$`)
	depLinkRe        = regexp.MustCompile(`^- ([0-9A-Za-z._-]+) ([0-9A-Za-z._+-]+): (https?://\S+)$`)
	depFallbackRe    = regexp.MustCompile(`^- ([0-9A-Za-z._-]+) ([0-9A-Za-z._+-]+) \(([^)]+)\)$`)
	maintenanceTypes = map[string]bool{
		"chore":     true,
		"build":     true,
		"ci":        true,
		"deps":      true,
		"refactor":  true,
		"perf":      true,
		"style":     true,
		"test":      true,
		"docs":      true,
		"contracts": true,
		"bump":      true,
	}
)

// subjectOf returns the trimmed first line of a commit message.
func subjectOf(message string) string {
	if i := strings.IndexByte(message, '\n'); i >= 0 {
		message = message[:i]
	}
	return strings.TrimSpace(message)
}

// isSynthetic reports whether c is a synthetic release-stamp, finalization
// merge, or fold merge commit that should be omitted from release notes.
func isSynthetic(c githost.Commit) bool {
	subj := subjectOf(c.Message)
	if subj == "" {
		return true
	}
	if releaseStampRe.MatchString(subj) || finalizingRe.MatchString(subj) {
		return true
	}
	if len(c.Parents) > 1 && foldMergeRe.MatchString(subj) {
		return true
	}
	return false
}

// isBumpSubject reports whether a commit subject is a dependency-bump commit
// whose transitive tickets must not be attributed to this release.
func isBumpSubject(subj string) bool {
	m := conventionalRe.FindStringSubmatch(subj)
	if m == nil {
		return false
	}
	typ := strings.ToLower(m[1])
	if typ == "bump" {
		return true
	}
	desc := strings.ToLower(strings.TrimSpace(m[4]))
	return strings.HasPrefix(desc, "bump(")
}

// workIDFromBranch extracts a work-item ID from a ticket/<id> or epic/<id>
// branch name (including suffixed branches like ticket/<id>-notes); "" for
// main, maintenance/*, rel/*, or any other branch.
func workIDFromBranch(branch string) string {
	for _, prefix := range []string{"ticket/", "epic/"} {
		rest, ok := strings.CutPrefix(branch, prefix)
		if !ok {
			continue
		}
		m := branchItemRe.FindStringSubmatch(rest)
		if m == nil {
			return ""
		}
		found := refs.Scan(m[1])
		if len(found) == 1 && found[0].Kind == refs.KindWorkItem && found[0].Start == 0 && found[0].End == len(m[1]) {
			return strings.ToLower(found[0].Text)
		}
		return ""
	}
	return ""
}

// ExtractTickets returns the unique, deterministically sorted ticket IDs
// referenced by non-main source branches (ticket/<id>, epic/<id>) and
// non-synthetic, non-bump commit subjects, excluding release requests (*-rr-*),
// ideas (*-i-*), and transitive tickets in bump commits.
func ExtractTickets(sourceBranches []string, commits []githost.Commit) []string {
	seen := map[string]bool{}
	add := func(id string) {
		id = strings.ToLower(strings.TrimSpace(id))
		if ticketSplitRe.MatchString(id) {
			seen[id] = true
		}
	}
	for _, b := range sourceBranches {
		if id := workIDFromBranch(b); id != "" {
			add(id)
		}
	}
	for _, c := range commits {
		if isSynthetic(c) {
			continue
		}
		subj := subjectOf(c.Message)
		if isBumpSubject(subj) {
			continue
		}
		for _, r := range refs.Scan(subj) {
			if r.Kind == refs.KindWorkItem {
				add(r.Text)
			}
		}
	}
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return ticketLess(out[i], out[j]) })
	return out
}

// ticketLess orders ticket IDs by project slug, then numerically by ID.
func ticketLess(a, b string) bool {
	ma, mb := ticketSplitRe.FindStringSubmatch(a), ticketSplitRe.FindStringSubmatch(b)
	if ma == nil || mb == nil {
		return a < b
	}
	if ma[1] != mb[1] {
		return ma[1] < mb[1]
	}
	na, _ := strconv.ParseInt(ma[2], 10, 64)
	nb, _ := strconv.ParseInt(mb[2], 10, 64)
	return na < nb
}

// Render generates concise Markdown release notes for a release, always ending
// with the mandatory `associated tickets:` footer parseable by
// internal/automations.associatedTickets.
func Render(in Input) string {
	var features, fixes, maintenance, other []string
	for _, c := range in.Commits {
		if isSynthetic(c) {
			continue
		}
		subj := subjectOf(c.Message)
		bullet := formatCommitBullet(subj, shortHashOf(c))
		switch classifyCommit(subj) {
		case "feat":
			features = append(features, bullet)
		case "fix":
			fixes = append(fixes, bullet)
		case "maintenance":
			maintenance = append(maintenance, bullet)
		default:
			other = append(other, bullet)
		}
	}

	var sections []string
	heading := strings.TrimSpace(in.Repository + " " + in.Version)
	if heading != "" {
		sections = append(sections, "# "+heading)
	}

	hasChanges := len(features)+len(fixes)+len(maintenance)+len(other) > 0
	if !hasChanges {
		if in.PrevTag != "" {
			sections = append(sections, fmt.Sprintf("_No changes recorded since %s._", in.PrevTag))
		} else {
			sections = append(sections, "_Initial release._")
		}
	} else {
		if len(features) > 0 {
			sections = append(sections, "## Features\n\n"+strings.Join(features, "\n"))
		}
		if len(fixes) > 0 {
			sections = append(sections, "## Fixes\n\n"+strings.Join(fixes, "\n"))
		}
		if len(maintenance) > 0 {
			sections = append(sections, "## Maintenance\n\n"+strings.Join(maintenance, "\n"))
		}
		if len(other) > 0 {
			sections = append(sections, "## Other changes\n\n"+strings.Join(other, "\n"))
		}
	}

	if in.Truncated {
		sections = append(sections, "_Additional older commits omitted._")
	}

	if deps := ExtractDependencies(in.Commits); len(deps) > 0 {
		lines := make([]string, 0, len(deps))
		for _, d := range deps {
			lines = append(lines, formatDependencyBullet(d))
		}
		sections = append(sections, "## Dependencies\n\n"+strings.Join(lines, "\n"))
	}

	tickets := ExtractTickets(in.SourceBranches, in.Commits)
	if len(tickets) > 0 {
		lines := make([]string, 0, len(tickets))
		for _, id := range tickets {
			lines = append(lines, formatTicketBullet(id, in.TicketTitles[id], in.Domain))
		}
		sections = append(sections, "## Tickets\n\n"+strings.Join(lines, "\n"))
	}

	if reportLines := formatReportHighlights(in.Report); len(reportLines) > 0 {
		sections = append(sections, "## Report highlights\n\n"+strings.Join(reportLines, "\n"))
	}

	sections = append(sections, AssociatedTicketsLine(tickets))
	return strings.Join(sections, "\n\n") + "\n"
}

// AssociatedTicketsLine formats the mandatory trailing footer line compatible
// with internal/automations.associatedTickets.
func AssociatedTicketsLine(tickets []string) string {
	if len(tickets) == 0 {
		return "associated tickets:"
	}
	var b strings.Builder
	b.WriteString("associated tickets:")
	for _, id := range tickets {
		b.WriteString(" `")
		b.WriteString(id)
		b.WriteByte('`')
	}
	return b.String()
}

func classifyCommit(subj string) string {
	m := conventionalRe.FindStringSubmatch(subj)
	if m == nil {
		return "other"
	}
	typ := strings.ToLower(m[1])
	switch {
	case typ == "feat":
		return "feat"
	case typ == "fix":
		return "fix"
	case maintenanceTypes[typ]:
		return "maintenance"
	default:
		return "other"
	}
}

func shortHashOf(c githost.Commit) string {
	if s := strings.TrimSpace(c.ShortHash); s != "" {
		return s
	}
	h := strings.TrimSpace(c.Hash)
	if len(h) > 7 {
		return h[:7]
	}
	return h
}

func formatCommitBullet(subject, shortHash string) string {
	if shortHash == "" {
		return "- " + subject
	}
	return fmt.Sprintf("- %s (`%s`)", subject, shortHash)
}

func formatTicketBullet(id, title, domain string) string {
	label := "`" + id + "`"
	if domain = strings.TrimSpace(domain); domain != "" {
		label = fmt.Sprintf("[`%s`](https://qits.%s/work/detail/%s)", id, domain, id)
	}
	title = cleanSingleLine(title)
	if title == "" {
		return "- " + label
	}
	return "- " + label + " — " + title
}

// DependencyNote is one upstream dependency release linked from a bump commit's
// `Release notes:` section (qits-6230).
type DependencyNote struct {
	Repository string
	Version    string
	URL        string
	Ref        string
}

// ExtractDependencies parses `Release notes:` entries from bump commit bodies,
// deduplicates them by (repository, version), and sorts them by repository then
// versionOrder.
func ExtractDependencies(commits []githost.Commit) []DependencyNote {
	type key struct{ repo, version string }
	byKey := map[key]DependencyNote{}
	for _, c := range commits {
		if isSynthetic(c) {
			continue
		}
		if !isBumpSubject(subjectOf(c.Message)) {
			continue
		}
		lines := strings.Split(strings.ReplaceAll(c.Message, "\r\n", "\n"), "\n")
		inSection := false
		for _, raw := range lines[1:] {
			line := strings.TrimSpace(raw)
			if !inSection {
				if line == "Release notes:" {
					inSection = true
				}
				continue
			}
			if line == "" {
				inSection = false
				continue
			}
			var note DependencyNote
			switch {
			case depLinkRe.MatchString(line):
				m := depLinkRe.FindStringSubmatch(line)
				note = DependencyNote{Repository: m[1], Version: m[2], URL: m[3]}
			case depFallbackRe.MatchString(line):
				m := depFallbackRe.FindStringSubmatch(line)
				note = DependencyNote{Repository: m[1], Version: m[2], Ref: m[3]}
			default:
				inSection = false
				continue
			}
			k := key{note.Repository, note.Version}
			prev, exists := byKey[k]
			if !exists || preferDependencyNote(note, prev) {
				byKey[k] = note
			}
		}
	}
	if len(byKey) == 0 {
		return nil
	}
	out := make([]DependencyNote, 0, len(byKey))
	for _, n := range byKey {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Repository != out[j].Repository {
			return out[i].Repository < out[j].Repository
		}
		if c := versionOrder(out[i].Version, out[j].Version); c != 0 {
			return c < 0
		}
		return out[i].Version < out[j].Version
	})
	return out
}

func preferDependencyNote(candidate, existing DependencyNote) bool {
	rank := func(n DependencyNote) int {
		switch {
		case n.URL != "" && strings.Contains(n.URL, "/code?"):
			return 3
		case n.URL != "":
			return 2
		case n.Ref != "":
			return 1
		default:
			return 0
		}
	}
	return rank(candidate) > rank(existing)
}

func formatDependencyBullet(d DependencyNote) string {
	if d.URL != "" {
		return fmt.Sprintf("- `%s` [`%s`](%s)", d.Repository, d.Version, d.URL)
	}
	if d.Ref != "" {
		return fmt.Sprintf("- `%s` `%s` (`%s`)", d.Repository, d.Version, d.Ref)
	}
	return fmt.Sprintf("- `%s` `%s`", d.Repository, d.Version)
}

func versionOrder(a, b string) int {
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(left), len(right)); i++ {
		if i >= len(left) {
			return -1
		}
		if i >= len(right) {
			return 1
		}
		var c int
		if numSegmentRe.MatchString(left[i]) && numSegmentRe.MatchString(right[i]) {
			x, _ := strconv.ParseInt(left[i], 10, 64)
			y, _ := strconv.ParseInt(right[i], 10, 64)
			switch {
			case x < y:
				c = -1
			case x > y:
				c = 1
			}
		} else {
			c = strings.Compare(left[i], right[i])
		}
		if c != 0 {
			return c
		}
	}
	return 0
}

func cleanSingleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func formatReportHighlights(r *ReportHighlights) []string {
	if r == nil || (r.Tests == 0 && r.Lines == 0) {
		return nil
	}
	var lines []string
	if r.Tests > 0 {
		line := fmt.Sprintf("- Tests: %d", r.Tests)
		var extras []string
		if r.Failed > 0 {
			extras = append(extras, fmt.Sprintf("%d failed", r.Failed))
		}
		if r.Skipped > 0 {
			extras = append(extras, fmt.Sprintf("%d skipped", r.Skipped))
		}
		if len(extras) > 0 {
			line += " (" + strings.Join(extras, ", ") + ")"
		}
		if r.HasPrev && r.PrevTests > 0 {
			delta := r.Tests - r.PrevTests
			vs := ""
			if r.PrevVersion != "" {
				vs = " vs " + r.PrevVersion
			}
			if delta == 0 {
				line += fmt.Sprintf(" (no change%s)", vs)
			} else {
				line += fmt.Sprintf(" (%+d%s)", delta, vs)
			}
		}
		lines = append(lines, line)
	}
	if r.Lines > 0 {
		pct := float64(r.Covered) * 100.0 / float64(r.Lines)
		line := fmt.Sprintf("- Line coverage: %.1f%% (%d/%d)", pct, r.Covered, r.Lines)
		if r.HasPrev && r.PrevLines > 0 {
			prevPct := float64(r.PrevCovered) * 100.0 / float64(r.PrevLines)
			diff := pct - prevPct
			vs := ""
			if r.PrevVersion != "" {
				vs = " vs " + r.PrevVersion
			}
			if math.Abs(diff) < 0.05 {
				line += fmt.Sprintf(" (no change%s)", vs)
			} else {
				line += fmt.Sprintf(" (%+.1f%%%s)", diff, vs)
			}
		}
		lines = append(lines, line)
	}
	return lines
}
