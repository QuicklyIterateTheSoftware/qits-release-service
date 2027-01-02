package requests

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/changelogs"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/projects"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/reports"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

const (
	// ReleaseNotesSchemaVersion is the schemaVersion written in meta.json.
	ReleaseNotesSchemaVersion = 1

	maxReleaseNotesFileBytes   = 256 << 10
	maxReleaseNotesTotalBytes  = 1 << 20
	maxExportedNonPassingTests = 200
)

var (
	reportKindRule     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	reportFilenameRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	reservedNotesFiles = map[string]bool{
		"CHANGELOG.md": true,
		"meta.json":    true,
	}
)

// ReportFile is one deterministic report file emitted under
// docs/release-notes/<version>/<Filename>.
type ReportFile struct {
	Filename string
	// FallbackFilename, when non-empty, is used if Filename collides with a
	// reserved release-notes file or an earlier exporter's file.
	FallbackFilename string
	Content          []byte
}

// ReportExporter exports zero or more deterministic report files for a
// release's fold (qits-6230).
type ReportExporter interface {
	Name() string
	Export(ctx context.Context, in ReleaseNotesInput) ([]ReportFile, error)
}

// ReleaseNotesInput carries all immutable fold inputs gathered outside the
// repository DB lock before stamping a release version.
type ReleaseNotesInput struct {
	Request        store.ReleaseRequest
	Repository     string
	ProjectSlug    string
	FoldSha        string
	Version        string
	Tag            string
	PrevTag        string
	Domain         string
	Commits        []githost.Commit
	Truncated      bool
	SourceBranches []string
	TicketTitles   map[string]string
	Report         *changelogs.ReportHighlights

	RequestReports  []store.ReleaseRequestReport
	ParityBaseline  *parityBaseline
	StepReport      *stepReportData
	ChangedCoverage *apigen.ReleaseRequestChangedCoverageDto
	SizeData        *sizeReportData
	ContractChanges *apigen.ReleaseRequestContractChangesDto
}

type parityBaseline struct {
	Version string
	Sha     string
	Report  parity.Report
}

type stepReportData struct {
	Row             store.GetStepReportRow
	Payload         *apigen.StepReport
	Baseline        *store.GetReleasedNumbersRow
	NonPassingTests []store.ListStepReportTestsRow
}

type sizeReportData struct {
	Current  reports.CompactSizeSummary
	Baseline *sizeBaselineData
}

type sizeBaselineData struct {
	Version string
	Sha     string
	Summary reports.CompactSizeSummary
}

// DefaultReportExporters returns the built-in report exporters in deterministic
// registration order.
func DefaultReportExporters() []ReportExporter {
	return []ReportExporter{
		testsReportExporter{},
		changedCoverageReportExporter{},
		sizesReportExporter{},
		contractsReportExporter{},
		requestReportsExporter{},
	}
}

func (s *Service) reportExporters() []ReportExporter {
	if len(s.ReportExporters) > 0 {
		return s.ReportExporters
	}
	return DefaultReportExporters()
}

func (s *Service) releaseNotesDomain() string {
	if d := strings.TrimSpace(s.Domain); d != "" {
		return d
	}
	if pub, ok := s.ChangelogPublisher.(*RegistryChangelogPublisher); ok && pub != nil {
		return strings.TrimSpace(pub.Domain)
	}
	return ""
}

func (s *Service) releaseNotesTickets() TicketReader {
	if s.Tickets != nil {
		return s.Tickets
	}
	if pub, ok := s.ChangelogPublisher.(*RegistryChangelogPublisher); ok && pub != nil && pub.Tickets != nil {
		return pub.Tickets
	}
	if tr, ok := s.Work.(TicketReader); ok {
		return tr
	}
	return nil
}

// gatherReleaseNotesInput reads immutable fold inputs outside the repository
// lock so stamp() never holds the DB lock during githost/projects/report I/O.
func (s *Service) gatherReleaseNotesInput(ctx context.Context, r store.ReleaseRequest, foldSha, plannedLast string) (ReleaseNotesInput, error) {
	repo := repoName(r)
	if repo == "" && s.Githost != nil {
		if row, err := s.Githost.Repository(ctx, r.RepoID); err == nil && row.Name != nil {
			repo = strings.TrimSpace(*row.Name)
		}
	}
	if repo == "" {
		repo = r.RepoID
	}
	prevTag, prevTagSha, err := s.previousReleaseTag(ctx, r.RepoID, "", plannedLast)
	if err != nil {
		return ReleaseNotesInput{}, err
	}
	log, err := s.Releases.Log(ctx, r.RepoID, foldSha, prevTagSha)
	if err != nil && prevTagSha != "" && errors.Is(err, githost.ErrNoSuchRev) {
		prevTag, prevTagSha = "", ""
		log, err = s.Releases.Log(ctx, r.RepoID, foldSha, "")
	}
	if err != nil {
		return ReleaseNotesInput{}, fmt.Errorf("reading commits for %s: %w", short(foldSha), err)
	}
	var sourceBranches []string
	if sources, err := s.queries().ListSources(ctx, r.ID); err == nil {
		for _, src := range sources {
			if src.Branch != "" && src.Branch != r.MainBranch {
				sourceBranches = append(sourceBranches, src.Branch)
			}
		}
	}
	slices.Sort(sourceBranches)
	tickets := changelogs.ExtractTickets(sourceBranches, log.Commits)
	titles := fetchTicketTitlesWith(ctx, s.releaseNotesTickets(), tickets, s.log())

	in := ReleaseNotesInput{
		Request:        r,
		Repository:     repo,
		ProjectSlug:    strings.TrimSpace(text(r.ProjectSlug)),
		FoldSha:        foldSha,
		PrevTag:        prevTag,
		Domain:         s.releaseNotesDomain(),
		Commits:        log.Commits,
		Truncated:      log.Truncated,
		SourceBranches: sourceBranches,
		TicketTitles:   titles,
		Report:         s.readReportHighlightsAt(ctx, r, foldSha),
	}

	q := s.queries()
	if reqReports, err := q.ListRequestReports(ctx, store.ListRequestReportsParams{RequestID: r.ID, Sha: foldSha}); err == nil {
		in.RequestReports = reqReports
		for _, rr := range reqReports {
			if rr.Kind == parity.ReportKind {
				if baseRow, berr := q.GetReleasedReport(ctx, store.GetReleasedReportParams{RepoID: r.RepoID, Kind: parity.ReportKind, NotRequest: r.ID}); berr == nil {
					var baseReport parity.Report
					if json.Unmarshal(baseRow.Payload, &baseReport) == nil {
						in.ParityBaseline = &parityBaseline{Version: baseRow.Version, Sha: baseRow.Sha, Report: baseReport}
					}
				} else if !errors.Is(berr, pgx.ErrNoRows) {
					s.log().Warn("reading previous parity report for release notes failed; continuing without baseline", "request", r.QualifiedID, "error", berr)
				}
				break
			}
		}
	} else {
		s.log().Warn("listing request reports for release notes failed; continuing without request reports", "request", r.QualifiedID, "error", err)
	}

	if sr, err := q.GetStepReport(ctx, r.ID); err == nil && sr.Sha == foldSha {
		data := &stepReportData{Row: sr}
		if base, berr := q.GetReleasedNumbers(ctx, store.GetReleasedNumbersParams{RepoID: r.RepoID, NotRequest: r.ID, EndedStates: EndedStates}); berr == nil {
			data.Baseline = &base
		} else if !errors.Is(berr, pgx.ErrNoRows) {
			s.log().Warn("reading previous test report baseline for release notes failed; continuing without baseline", "request", r.QualifiedID, "error", berr)
		}
		if sr.PrunedAt == nil {
			if payload, perr := reportPayload(ctx, q, r.ID); perr == nil {
				data.Payload = &payload
			} else {
				s.log().Warn("reading test report payload for release notes failed; continuing with numbers only", "request", r.QualifiedID, "error", perr)
			}
			if nonPassing, terr := q.ListStepReportTests(ctx, store.ListStepReportTestsParams{
				RequestID: r.ID,
				Statuses:  []string{apigen.StepReportTestStatusFailed.String(), apigen.StepReportTestStatusError.String(), apigen.StepReportTestStatusSkipped.String()},
			}); terr == nil {
				data.NonPassingTests = nonPassing
			} else {
				s.log().Warn("listing non-passing tests for release notes failed; continuing without test list", "request", r.QualifiedID, "error", terr)
			}
		}
		in.StepReport = data

		if sz, serr := s.gatherSizeReportData(ctx, q, r, data); serr == nil && sz != nil {
			in.SizeData = sz
		} else if serr != nil {
			s.log().Warn("reading build sizes for release notes failed; continuing without sizes.json", "request", r.QualifiedID, "error", serr)
		}

		if sr.PrunedAt == nil && data.Payload != nil && data.Payload.Coverage != nil && len(data.Payload.Coverage.Files) > 0 {
			if cc, cerr := s.ChangedCoverage(ctx, r.RepoID, r.ID); cerr == nil && cc.Report != nil && cc.Report.Sha == foldSha {
				in.ChangedCoverage = &cc
			} else if cerr != nil {
				s.log().Warn("computing changed-line coverage for release notes failed; continuing without changed-coverage.json", "request", r.QualifiedID, "error", cerr)
			}
		}
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.log().Warn("reading step report for release notes failed; continuing without tests.json", "request", r.QualifiedID, "error", err)
	}

	if s.Githost != nil {
		if cc, cerr := s.ContractChanges(ctx, r.RepoID, r.ID); cerr == nil && text(cc.MergedSha) == foldSha {
			in.ContractChanges = &cc
		} else if cerr != nil {
			s.log().Warn("computing contract changes for release notes failed; continuing without contracts.json", "request", r.QualifiedID, "error", cerr)
		}
	}

	return in, nil
}

func (s *Service) gatherSizeReportData(ctx context.Context, q *store.Queries, r store.ReleaseRequest, step *stepReportData) (*sizeReportData, error) {
	raw, err := q.GetStepReportSizeData(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	var current *reports.CompactSizeSummary
	if len(raw.SizeSummary) > 0 {
		var sum reports.CompactSizeSummary
		if err := json.Unmarshal(raw.SizeSummary, &sum); err != nil {
			return nil, err
		}
		current = &sum
	} else if step.Payload != nil && step.Payload.Sizes != nil {
		sum := reports.BuildCompactSizeSummary(step.Payload.Sizes)
		current = &sum
	}
	if current == nil {
		return nil, nil
	}
	out := &sizeReportData{Current: *current}
	if base, berr := q.GetReleasedSizeBaseline(ctx, store.GetReleasedSizeBaselineParams{
		RepoID: r.RepoID, NotRequest: r.ID, EndedStates: EndedStates,
	}); berr == nil && len(base.SizeSummary) > 0 {
		var sum reports.CompactSizeSummary
		if json.Unmarshal(base.SizeSummary, &sum) == nil {
			out.Baseline = &sizeBaselineData{Version: base.Version, Sha: base.Sha, Summary: sum}
		}
	} else if berr != nil && !errors.Is(berr, pgx.ErrNoRows) {
		s.log().Warn("reading previous size baseline for release notes failed; continuing without baseline", "request", r.QualifiedID, "error", berr)
	}
	return out, nil
}

func fetchTicketTitlesWith(ctx context.Context, reader TicketReader, ids []string, log interface{ Debug(string, ...any) }) map[string]string {
	if reader == nil || len(ids) == 0 {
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
		item, err := reader.WorkItem(tctx, id)
		if err != nil {
			if !errors.Is(err, projects.ErrNotFound) && log != nil {
				log.Debug("ticket title lookup failed; continuing without title", "ticket", id, "error", err)
			}
			continue
		}
		if title := strings.TrimSpace(item.Title); title != "" {
			titles[id] = title
		}
	}
	return titles
}

// RenderReleaseNotes deterministically renders docs/release-notes/<version>/*
// files from in and exporters, enforcing per-file (256 KiB) and total (1 MiB)
// caps and isolating exporter failures.
func RenderReleaseNotes(ctx context.Context, in ReleaseNotesInput, exporters []ReportExporter, warn func(msg string, args ...any)) map[string]string {
	in.Version = strings.TrimSpace(in.Version)
	if in.Tag == "" {
		in.Tag = in.Version
	}
	if len(exporters) == 0 {
		exporters = DefaultReportExporters()
	}

	reportFiles := map[string][]byte{}
	for _, exp := range exporters {
		if exp == nil {
			continue
		}
		exported, err := exp.Export(ctx, in)
		if err != nil {
			if warn != nil {
				warn("report exporter failed; skipping its output", "exporter", exp.Name(), "version", in.Version, "error", err)
			}
			continue
		}
		for _, rf := range exported {
			name, ok := resolveReportFilename(rf.Filename, rf.FallbackFilename, reportFiles)
			if !ok {
				if warn != nil {
					warn("report exporter produced invalid or colliding filename; skipping", "exporter", exp.Name(), "filename", rf.Filename)
				}
				continue
			}
			content := ensureTrailingNewline(rf.Content)
			if len(content) > maxReleaseNotesFileBytes {
				content = truncatedReportJSON("report exceeded 256 KiB limit", len(content))
			}
			reportFiles[name] = content
		}
	}

	changelogMD := changelogs.Render(changelogs.Input{
		Repository:     in.Repository,
		Version:        in.Version,
		PrevTag:        in.PrevTag,
		Domain:         in.Domain,
		Commits:        in.Commits,
		Truncated:      in.Truncated,
		SourceBranches: in.SourceBranches,
		TicketTitles:   in.TicketTitles,
		Report:         in.Report,
	})
	if len(changelogMD) > maxReleaseNotesFileBytes {
		changelogMD = truncateChangelog(changelogMD, maxReleaseNotesFileBytes)
	}

	tickets := changelogs.ExtractTickets(in.SourceBranches, in.Commits)
	if tickets == nil {
		tickets = []string{}
	}
	branches := slices.Clone(in.SourceBranches)
	slices.Sort(branches)
	if branches == nil {
		branches = []string{}
	}

	buildMeta := func(names []string) []byte {
		reqMeta := releaseNotesMetaRequest{
			ID:          in.Request.ID,
			QualifiedID: in.Request.QualifiedID,
		}
		if d := strings.TrimSpace(in.Domain); d != "" && in.Request.QualifiedID != "" {
			reqMeta.URL = fmt.Sprintf("https://qits.%s/releases/requests/%s", d, in.Request.QualifiedID)
		}
		meta := releaseNotesMeta{
			SchemaVersion:  ReleaseNotesSchemaVersion,
			Repository:     in.Repository,
			ProjectSlug:    in.ProjectSlug,
			Version:        in.Version,
			Tag:            in.Tag,
			PreviousTag:    in.PrevTag,
			FoldSha:        in.FoldSha,
			ReleaseRequest: reqMeta,
			SourceBranches: branches,
			Tickets:        tickets,
			Reports:        names,
		}
		b, _ := marshalCanonicalJSON(meta)
		return b
	}

	// Enforce total bundle cap (1 MiB), keeping CHANGELOG.md and meta.json intact.
	truncatedReports := map[string]bool{}
	for {
		names := sortedKeys(reportFiles)
		metaBytes := buildMeta(names)
		total := len(changelogMD) + len(metaBytes)
		for _, content := range reportFiles {
			total += len(content)
		}
		if total <= maxReleaseNotesTotalBytes || len(reportFiles) == 0 {
			prefix := release.ReleaseNotesPrefix(in.Version)
			out := make(map[string]string, len(reportFiles)+2)
			out[prefix+"CHANGELOG.md"] = changelogMD
			out[prefix+"meta.json"] = string(metaBytes)
			for _, name := range names {
				out[prefix+name] = string(reportFiles[name])
			}
			return out
		}
		// Prefer summarizing the largest non-truncated report first.
		victim := ""
		victimSize := -1
		for name, content := range reportFiles {
			if truncatedReports[name] {
				continue
			}
			if len(content) > victimSize || (len(content) == victimSize && name > victim) {
				victim, victimSize = name, len(content)
			}
		}
		if victim != "" {
			reportFiles[victim] = truncatedReportJSON("release-notes bundle exceeded 1 MiB limit", victimSize)
			truncatedReports[victim] = true
			continue
		}
		// Every remaining report is already a compact stub; drop the largest.
		for name, content := range reportFiles {
			if len(content) > victimSize || (len(content) == victimSize && name > victim) {
				victim, victimSize = name, len(content)
			}
		}
		delete(reportFiles, victim)
	}
}

func resolveReportFilename(name, fallback string, existing map[string][]byte) (string, bool) {
	valid := func(f string) bool {
		return reportFilenameRule.MatchString(f) && !strings.Contains(f, "..") && !reservedNotesFiles[f]
	}
	if valid(name) {
		if _, taken := existing[name]; !taken {
			return name, true
		}
	}
	if fallback != "" && valid(fallback) {
		if _, taken := existing[fallback]; !taken {
			return fallback, true
		}
	}
	return "", false
}

func ensureTrailingNewline(b []byte) []byte {
	if len(b) == 0 || b[len(b)-1] == '\n' {
		return b
	}
	return append(slices.Clone(b), '\n')
}

func truncatedReportJSON(reason string, originalBytes int) []byte {
	b, _ := marshalCanonicalJSON(map[string]any{
		"truncated":     true,
		"reason":        reason,
		"originalBytes": originalBytes,
	})
	return b
}

func truncateChangelog(md string, limit int) string {
	lines := strings.Split(strings.TrimRight(md, "\n"), "\n")
	if len(lines) == 0 {
		return "associated tickets:\n"
	}
	footer := lines[len(lines)-1]
	const notice = "\n\n_Release notes truncated to fit size limit._\n\n"
	tail := notice + footer + "\n"
	if len(tail) >= limit {
		return footer + "\n"
	}
	budget := limit - len(tail)
	prefix := md
	if len(prefix) > budget {
		prefix = prefix[:budget]
		if idx := strings.LastIndexByte(prefix, '\n'); idx > 0 {
			prefix = prefix[:idx]
		}
	}
	return strings.TrimRight(prefix, "\n") + tail
}

type releaseNotesMeta struct {
	SchemaVersion  int                     `json:"schemaVersion"`
	Repository     string                  `json:"repository"`
	ProjectSlug    string                  `json:"projectSlug,omitempty"`
	Version        string                  `json:"version"`
	Tag            string                  `json:"tag"`
	PreviousTag    string                  `json:"previousTag,omitempty"`
	FoldSha        string                  `json:"foldSha"`
	ReleaseRequest releaseNotesMetaRequest `json:"releaseRequest"`
	SourceBranches []string                `json:"sourceBranches"`
	Tickets        []string                `json:"tickets"`
	Reports        []string                `json:"reports"`
}

type releaseNotesMetaRequest struct {
	ID          string `json:"id"`
	QualifiedID string `json:"qualifiedId"`
	URL         string `json:"url,omitempty"`
}

func marshalCanonicalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func canonicalizeRawJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return marshalCanonicalJSON(v)
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// --- Built-in Report Exporters ---

type testsReportExporter struct{}

func (testsReportExporter) Name() string { return "tests" }

type exportedTestsReport struct {
	Tests                int32                       `json:"tests"`
	Failed               int32                       `json:"failed"`
	Skipped              int32                       `json:"skipped"`
	DurationMs           int64                       `json:"durationMs"`
	Warnings             int64                       `json:"warnings"`
	Lines                *int64                      `json:"lines,omitempty"`
	Covered              *int64                      `json:"covered,omitempty"`
	CoveragePercent      *float64                    `json:"coveragePercent,omitempty"`
	MeasuredFiles        int                         `json:"measuredFiles"`
	Unmeasured           []string                    `json:"unmeasured,omitempty"`
	Baseline             *exportedTestsBaseline      `json:"baseline,omitempty"`
	GoldenMasterCoverage *apigen.StepReportUncovered `json:"goldenMasterCoverage,omitempty"`
	Contracts            *apigen.StepReportContracts `json:"contracts,omitempty"`
	NonPassingTests      []exportedNonPassingTest    `json:"nonPassingTests,omitempty"`
	NonPassingTotal      int                         `json:"nonPassingTotal,omitempty"`
	NonPassingTruncated  bool                        `json:"nonPassingTruncated,omitempty"`
}

type exportedTestsBaseline struct {
	Version              string   `json:"version"`
	Sha                  string   `json:"sha"`
	Tests                int32    `json:"tests"`
	Failed               int32    `json:"failed"`
	Skipped              int32    `json:"skipped"`
	DurationMs           int64    `json:"durationMs"`
	Lines                *int64   `json:"lines,omitempty"`
	Covered              *int64   `json:"covered,omitempty"`
	CoveragePercent      *float64 `json:"coveragePercent,omitempty"`
	TestsDelta           int32    `json:"testsDelta"`
	FailedDelta          int32    `json:"failedDelta"`
	SkippedDelta         int32    `json:"skippedDelta"`
	DurationMsDelta      int64    `json:"durationMsDelta"`
	LinesDelta           *int64   `json:"linesDelta,omitempty"`
	CoveredDelta         *int64   `json:"coveredDelta,omitempty"`
	CoveragePercentDelta *float64 `json:"coveragePercentDelta,omitempty"`
}

type exportedNonPassingTest struct {
	Suite      string `json:"suite"`
	Name       string `json:"name"`
	File       string `json:"file,omitempty"`
	Status     string `json:"status"`
	DurationMs int64  `json:"durationMs"`
	Message    string `json:"message,omitempty"`
}

func coveragePercent(lines, covered *int64) *float64 {
	if lines == nil || *lines <= 0 || covered == nil {
		return nil
	}
	pct := math.Round(float64(*covered)*10000.0/float64(*lines)) / 100.0
	return &pct
}

func (testsReportExporter) Export(_ context.Context, in ReleaseNotesInput) ([]ReportFile, error) {
	if in.StepReport == nil {
		return nil, nil
	}
	row := in.StepReport.Row
	doc := exportedTestsReport{
		Tests:           row.Tests,
		Failed:          row.Failed,
		Skipped:         row.Skipped,
		DurationMs:      row.DurationMs,
		Warnings:        row.Warnings,
		Lines:           row.Lines,
		Covered:         row.Covered,
		CoveragePercent: coveragePercent(row.Lines, row.Covered),
	}
	if p := in.StepReport.Payload; p != nil {
		if p.Coverage != nil {
			doc.MeasuredFiles = len(p.Coverage.Files)
			if len(p.Coverage.Unmeasured) > 0 {
				unm := slices.Clone(p.Coverage.Unmeasured)
				slices.Sort(unm)
				doc.Unmeasured = unm
			}
		}
		if p.GoldenMasterCoverage != nil {
			gm := *p.GoldenMasterCoverage
			gm.First = slices.Clone(nonNil(gm.First))
			slices.Sort(gm.First)
			doc.GoldenMasterCoverage = &gm
		}
		if p.Contracts != nil {
			c := *p.Contracts
			c.Pacts = slices.Clone(nonNil(c.Pacts))
			c.Verifications = slices.Clone(nonNil(c.Verifications))
			for i := range c.Verifications {
				c.Verifications[i].Consumers = slices.Clone(nonNil(c.Verifications[i].Consumers))
				slices.Sort(c.Verifications[i].Consumers)
			}
			slices.SortFunc(c.Pacts, func(a, b apigen.StepReportPact) int { return cmp.Compare(a.File, b.File) })
			slices.SortFunc(c.Verifications, func(a, b apigen.StepReportVerification) int { return cmp.Compare(a.File, b.File) })
			doc.Contracts = &c
		}
	}
	if b := in.StepReport.Baseline; b != nil {
		basePct := coveragePercent(b.Lines, b.Covered)
		eb := &exportedTestsBaseline{
			Version:         b.Version,
			Sha:             b.Sha,
			Tests:           b.Tests,
			Failed:          b.Failed,
			Skipped:         b.Skipped,
			DurationMs:      b.DurationMs,
			Lines:           b.Lines,
			Covered:         b.Covered,
			CoveragePercent: basePct,
			TestsDelta:      row.Tests - b.Tests,
			FailedDelta:     row.Failed - b.Failed,
			SkippedDelta:    row.Skipped - b.Skipped,
			DurationMsDelta: row.DurationMs - b.DurationMs,
		}
		if row.Lines != nil && b.Lines != nil {
			d := *row.Lines - *b.Lines
			eb.LinesDelta = &d
		}
		if row.Covered != nil && b.Covered != nil {
			d := *row.Covered - *b.Covered
			eb.CoveredDelta = &d
		}
		if doc.CoveragePercent != nil && basePct != nil {
			d := math.Round((*doc.CoveragePercent-*basePct)*100.0) / 100.0
			eb.CoveragePercentDelta = &d
		}
		doc.Baseline = eb
	}
	if len(in.StepReport.NonPassingTests) > 0 {
		total := len(in.StepReport.NonPassingTests)
		limit := min(total, maxExportedNonPassingTests)
		doc.NonPassingTests = make([]exportedNonPassingTest, 0, limit)
		for _, t := range in.StepReport.NonPassingTests[:limit] {
			doc.NonPassingTests = append(doc.NonPassingTests, exportedNonPassingTest{
				Suite:      t.Suite,
				Name:       t.Name,
				File:       t.File,
				Status:     t.Status,
				DurationMs: t.DurationMs,
				Message:    clipTo(t.Message, 200),
			})
		}
		if total > limit {
			doc.NonPassingTotal = total
			doc.NonPassingTruncated = true
		}
	}
	raw, err := marshalCanonicalJSON(doc)
	if err != nil {
		return nil, err
	}
	return []ReportFile{{Filename: "tests.json", Content: raw}}, nil
}

type changedCoverageReportExporter struct{}

func (changedCoverageReportExporter) Name() string { return "changed-coverage" }

type exportedChangedCoverage struct {
	State          string                             `json:"state"`
	Base           *string                            `json:"base,omitempty"`
	BaseTag        *string                            `json:"baseTag,omitempty"`
	ChangedFiles   int32                              `json:"changedFiles"`
	MeasuredFiles  int32                              `json:"measuredFiles"`
	UncoveredLines int64                              `json:"uncoveredLines"`
	Files          []apigen.ChangedCoverageFileDto    `json:"files"`
	LeftOut        []apigen.ChangedCoverageLeftOutDto `json:"leftOut,omitempty"`
}

func (changedCoverageReportExporter) Export(_ context.Context, in ReleaseNotesInput) ([]ReportFile, error) {
	cc := in.ChangedCoverage
	if cc == nil {
		return nil, nil
	}
	switch cc.State {
	case apigen.ChangedCoverageStateUncovered, apigen.ChangedCoverageStateNothingUncovered, apigen.ChangedCoverageStateIncomplete:
	default:
		return nil, nil
	}
	files := slices.Clone(nonNil(cc.Files))
	slices.SortFunc(files, func(a, b apigen.ChangedCoverageFileDto) int { return cmp.Compare(a.Path, b.Path) })
	leftOut := slices.Clone(cc.LeftOut)
	slices.SortFunc(leftOut, func(a, b apigen.ChangedCoverageLeftOutDto) int {
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return cmp.Compare(a.Reason.String(), b.Reason.String())
	})
	doc := exportedChangedCoverage{
		State:          cc.State.String(),
		Base:           cc.Base,
		BaseTag:        cc.BaseTag,
		ChangedFiles:   cc.ChangedFiles,
		MeasuredFiles:  cc.MeasuredFiles,
		UncoveredLines: cc.UncoveredLines,
		Files:          files,
		LeftOut:        leftOut,
	}
	raw, err := marshalCanonicalJSON(doc)
	if err != nil {
		return nil, err
	}
	return []ReportFile{{Filename: "changed-coverage.json", Content: raw}}, nil
}

type sizesReportExporter struct{}

func (sizesReportExporter) Name() string { return "sizes" }

type exportedSizesReport struct {
	Producer   string                             `json:"producer"`
	Totals     apigen.BuildSizeTotalsDto          `json:"totals"`
	Categories []apigen.BuildSizeCategoryDto      `json:"categories"`
	Entries    []apigen.BuildSizeBaselineEntryDto `json:"entries"`
	Baseline   *exportedSizesBaseline             `json:"baseline,omitempty"`
	Delta      *exportedSizesDelta                `json:"delta,omitempty"`
}

type exportedSizesBaseline struct {
	Version    string                             `json:"version"`
	Sha        string                             `json:"sha"`
	Producer   string                             `json:"producer"`
	Totals     apigen.BuildSizeTotalsDto          `json:"totals"`
	Categories []apigen.BuildSizeCategoryDto      `json:"categories"`
	Entries    []apigen.BuildSizeBaselineEntryDto `json:"entries"`
}

type exportedSizesDelta struct {
	RawBytes        int64  `json:"rawBytes"`
	CompressedBytes *int64 `json:"compressedBytes,omitempty"`
}

func (sizesReportExporter) Export(_ context.Context, in ReleaseNotesInput) ([]ReportFile, error) {
	if in.SizeData == nil {
		return nil, nil
	}
	cur := in.SizeData.Current
	doc := exportedSizesReport{
		Producer:   cur.Producer,
		Totals:     cur.Totals,
		Categories: nonNil(cur.Categories),
		Entries:    nonNil(cur.Entries),
	}
	if b := in.SizeData.Baseline; b != nil {
		doc.Baseline = &exportedSizesBaseline{
			Version:    b.Version,
			Sha:        b.Sha,
			Producer:   b.Summary.Producer,
			Totals:     b.Summary.Totals,
			Categories: nonNil(b.Summary.Categories),
			Entries:    nonNil(b.Summary.Entries),
		}
		delta := &exportedSizesDelta{
			RawBytes: cur.Totals.RawBytes - b.Summary.Totals.RawBytes,
		}
		if cur.Totals.CompressedBytes != nil && b.Summary.Totals.CompressedBytes != nil {
			d := *cur.Totals.CompressedBytes - *b.Summary.Totals.CompressedBytes
			delta.CompressedBytes = &d
		}
		doc.Delta = delta
	}
	raw, err := marshalCanonicalJSON(doc)
	if err != nil {
		return nil, err
	}
	return []ReportFile{{Filename: "sizes.json", Content: raw}}, nil
}

type contractsReportExporter struct{}

func (contractsReportExporter) Name() string { return "contracts" }

type exportedContractChanges struct {
	State          string                      `json:"state"`
	Base           *string                     `json:"base,omitempty"`
	BaseTag        *string                     `json:"baseTag,omitempty"`
	Pacts          []apigen.PactChangeDto      `json:"pacts"`
	ProviderStates apigen.StateNameChangesDto  `json:"providerStates"`
	LeftOut        []apigen.ContractLeftOutDto `json:"leftOut,omitempty"`
	LeftOutTotal   int32                       `json:"leftOutTotal,omitempty"`
}

func (contractsReportExporter) Export(_ context.Context, in ReleaseNotesInput) ([]ReportFile, error) {
	cc := in.ContractChanges
	if cc == nil {
		return nil, nil
	}
	switch cc.State {
	case apigen.ContractChangesStateChanged, apigen.ContractChangesStateIncomplete, apigen.ContractChangesStateNothingChanged:
	default:
		return nil, nil
	}
	pacts := slices.Clone(nonNil(cc.Pacts))
	slices.SortFunc(pacts, func(a, b apigen.PactChangeDto) int {
		if c := cmp.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Consumer, b.Consumer); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Provider, b.Provider); c != 0 {
			return c
		}
		return cmp.Compare(a.Change.String(), b.Change.String())
	})
	doc := exportedContractChanges{
		State:          cc.State.String(),
		Base:           cc.Base,
		BaseTag:        cc.BaseTag,
		Pacts:          pacts,
		ProviderStates: cc.ProviderStates,
		LeftOut:        cc.LeftOut,
		LeftOutTotal:   cc.LeftOutTotal,
	}
	raw, err := marshalCanonicalJSON(doc)
	if err != nil {
		return nil, err
	}
	return []ReportFile{{Filename: "contracts.json", Content: raw}}, nil
}

type requestReportsExporter struct{}

func (requestReportsExporter) Name() string { return "request-reports" }

func (requestReportsExporter) Export(_ context.Context, in ReleaseNotesInput) ([]ReportFile, error) {
	if len(in.RequestReports) == 0 {
		return nil, nil
	}
	var out []ReportFile
	for _, row := range in.RequestReports {
		if row.Kind == parity.ReportKind {
			var report parity.Report
			if err := json.Unmarshal(row.Payload, &report); err != nil {
				continue
			}
			view := apigen.ParityReportDto{
				Repository:    report.Repository,
				Counterpart:   report.Counterpart,
				CounterpartAt: report.CounterpartAt,
				Entries:       make([]apigen.ParityEntryDto, 0, len(report.Entries)),
				Failures:      nonNil(report.Failures),
				Added:         []apigen.ParityEntryDto{},
				Closed:        []apigen.ParityClosedEntryDto{},
				Unmatched:     0,
				Ignored:       0,
				Main:          nil,
			}
			for _, e := range report.Entries {
				view.Entries = append(view.Entries, parityEntryDto(e))
			}
			view.Unmatched, view.Ignored = parityCounts(report)
			if in.ParityBaseline != nil {
				n, _ := parityCounts(in.ParityBaseline.Report)
				view.Main = &apigen.ParityBaselineDto{Version: in.ParityBaseline.Version, Sha: in.ParityBaseline.Sha, Unmatched: n}
				view.Added, view.Closed = delta(in.ParityBaseline.Report, report)
			}
			raw, err := marshalCanonicalJSON(view)
			if err != nil {
				continue
			}
			out = append(out, ReportFile{Filename: "parity.json", FallbackFilename: "report-parity.json", Content: raw})
			continue
		}
		if !reportKindRule.MatchString(row.Kind) {
			continue
		}
		raw, err := canonicalizeRawJSON(row.Payload)
		if err != nil {
			continue
		}
		out = append(out, ReportFile{
			Filename:         row.Kind + ".json",
			FallbackFilename: "report-" + row.Kind + ".json",
			Content:          raw,
		})
	}
	return out, nil
}
