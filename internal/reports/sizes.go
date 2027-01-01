package reports

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

// Bounds for generic build-size reports (qits-6145). Keeping sizes well within
// maxOther (2 MiB) and MaxReport (16 MiB) ensures uploads never fail because
// of verbose module graphs.
const (
	maxSizeEntries        = 500
	maxSizeInputsPerEntry = 200
	maxSizeTotalInputs    = 3000
	maxSizeReportBytes    = 1 << 20
	remainderLabel        = "(other)"
)

// SizesSummary is the log-line summary of the build sizes found.
type SizesSummary struct {
	Producer        string `json:"producer"`
	Entries         int    `json:"entries"`
	RawBytes        int64  `json:"rawBytes"`
	CompressedBytes *int64 `json:"compressedBytes,omitempty"`
}

// CompactSizeSummary is the durable summary stored in release_report.size_summary
// and release_report_totals.size_summary so released baseline comparisons
// survive 14-day payload pruning.
type CompactSizeSummary struct {
	Producer   string                             `json:"producer"`
	Totals     apigen.BuildSizeTotalsDto          `json:"totals"`
	Categories []apigen.BuildSizeCategoryDto      `json:"categories"`
	Entries    []apigen.BuildSizeBaselineEntryDto `json:"entries"`
}

// SizeParser extracts a generic build-size report from matched files in a
// worktree. Parsers register in sizeParsers so new ecosystems plug in without
// changing collect().
type SizeParser interface {
	// Producer is the stable identifier emitted in StepReportSizes.Producer.
	Producer() string
	// Match reports whether the worktree-relative path p is an input file this
	// parser reads during find().
	Match(p string) bool
	// Parse reads the matched input files from src and returns a build size
	// report, or nil if no valid report was found. Invalid files are reported
	// via skip and never fail the build.
	Parse(src *source, worktree string, files []string, skip func(p string, err error)) *apigen.StepReportSizes
}

// sizeParsers are the registered build-size parsers, checked in order.
var sizeParsers = []SizeParser{
	angularEsbuildSizeParser{},
}

// BuildCompactSizeSummary builds the durable, input-free summary persisted in
// size_summary jsonb. Entries sharing the same logical (name, category) are
// folded together so cross-release lookups by logical name stay unambiguous.
func BuildCompactSizeSummary(s *apigen.StepReportSizes) CompactSizeSummary {
	out := CompactSizeSummary{
		Producer:   s.Producer,
		Totals:     s.Totals,
		Categories: make([]apigen.BuildSizeCategoryDto, len(s.Categories)),
		Entries:    []apigen.BuildSizeBaselineEntryDto{},
	}
	copy(out.Categories, s.Categories)
	type key struct{ name, category string }
	type acc struct {
		name, category string
		raw            int64
		comp           int64
		allComp        bool
	}
	byKey := map[key]*acc{}
	var order []key
	for _, e := range s.Entries {
		k := key{e.Name, e.Category}
		a := byKey[k]
		if a == nil {
			a = &acc{name: e.Name, category: e.Category, allComp: true}
			byKey[k] = a
			order = append(order, k)
		}
		a.raw += e.RawBytes
		if e.CompressedBytes != nil {
			a.comp += *e.CompressedBytes
		} else {
			a.allComp = false
		}
	}
	out.Entries = make([]apigen.BuildSizeBaselineEntryDto, 0, len(order))
	for _, k := range order {
		a := byKey[k]
		var comp *int64
		if a.allComp {
			v := a.comp
			comp = &v
		}
		out.Entries = append(out.Entries, apigen.BuildSizeBaselineEntryDto{
			Name:            a.name,
			Category:        a.category,
			RawBytes:        a.raw,
			CompressedBytes: comp,
		})
	}
	slices.SortFunc(out.Entries, func(a, b apigen.BuildSizeBaselineEntryDto) int {
		if c := cmp.Compare(b.RawBytes, a.RawBytes); c != 0 {
			return c
		}
		if c := compareCategory(a.Category, b.Category); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}

// sizesSummary builds the log-line summary for s.
func sizesSummary(s *apigen.StepReportSizes) *SizesSummary {
	if s == nil {
		return nil
	}
	var comp *int64
	if s.Totals.CompressedBytes != nil {
		v := *s.Totals.CompressedBytes
		comp = &v
	}
	return &SizesSummary{
		Producer:        s.Producer,
		Entries:         len(s.Entries),
		RawBytes:        s.Totals.RawBytes,
		CompressedBytes: comp,
	}
}

// categoryRank orders well-known generic categories deterministically, with
// any custom category sorted alphabetically before "other".
func categoryRank(c string) int {
	switch c {
	case "initial":
		return 0
	case "lazy":
		return 1
	case "asset":
		return 2
	case "server":
		return 3
	case "binary":
		return 4
	case "other":
		return 6
	default:
		return 5
	}
}

func compareCategory(a, b string) int {
	if c := cmp.Compare(categoryRank(a), categoryRank(b)); c != 0 {
		return c
	}
	return cmp.Compare(a, b)
}

// finalizeSizes sanitizes, sorts, rolls up tail entries/inputs to stay within
// the payload caps, and computes consistent categories and totals.
func finalizeSizes(producer string, entries []apigen.BuildSizeEntryDto, byteLimit int) *apigen.StepReportSizes {
	if len(entries) == 0 {
		return nil
	}
	out := &apigen.StepReportSizes{
		Producer:   label(producer),
		Totals:     apigen.BuildSizeTotalsDto{RawBytes: 0, CompressedBytes: nil},
		Categories: []apigen.BuildSizeCategoryDto{},
		Entries:    make([]apigen.BuildSizeEntryDto, len(entries)),
	}
	for i, e := range entries {
		e.Name = label(e.Name)
		e.File = label(e.File)
		e.Category = label(e.Category)
		e.EntryPoint = label(e.EntryPoint)
		if e.Category == "" {
			e.Category = "other"
		}
		if e.RawBytes < 0 {
			e.RawBytes = 0
		}
		if e.CompressedBytes != nil && *e.CompressedBytes < 0 {
			v := int64(0)
			e.CompressedBytes = &v
		}
		if e.Inputs == nil {
			e.Inputs = []apigen.BuildSizeInputDto{}
		}
		for j := range e.Inputs {
			e.Inputs[j].Path = label(e.Inputs[j].Path)
			e.Inputs[j].Group = label(e.Inputs[j].Group)
			if e.Inputs[j].Bytes < 0 {
				e.Inputs[j].Bytes = 0
			}
		}
		sortInputs(e.Inputs)
		capEntryInputs(&e, maxSizeInputsPerEntry)
		out.Entries[i] = e
	}
	sortEntries(out.Entries)
	capEntries(out, maxSizeEntries)
	recomputeSizeAggregates(out)
	capTotalInputs(out, maxSizeTotalInputs)
	shrinkSizesToFit(out, byteLimit)
	return out
}

func sortEntries(entries []apigen.BuildSizeEntryDto) {
	slices.SortFunc(entries, func(a, b apigen.BuildSizeEntryDto) int {
		if c := cmp.Compare(b.RawBytes, a.RawBytes); c != 0 {
			return c
		}
		if c := compareCategory(a.Category, b.Category); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.File, b.File)
	})
}

func sortInputs(inputs []apigen.BuildSizeInputDto) {
	slices.SortFunc(inputs, func(a, b apigen.BuildSizeInputDto) int {
		if c := cmp.Compare(b.Bytes, a.Bytes); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
}

// capEntries folds tail entries past limit into a single "(other)" remainder
// entry so total bytes remain exact.
func capEntries(s *apigen.StepReportSizes, limit int) {
	if limit < 1 || len(s.Entries) <= limit {
		return
	}
	keep := limit - 1
	var raw, comp int64
	allComp := true
	sharedCat := s.Entries[keep].Category
	for _, e := range s.Entries[keep:] {
		raw += e.RawBytes
		if e.CompressedBytes != nil {
			comp += *e.CompressedBytes
		} else {
			allComp = false
		}
		if e.Category != sharedCat {
			sharedCat = "other"
		}
	}
	var compPtr *int64
	if allComp {
		v := comp
		compPtr = &v
	}
	rem := apigen.BuildSizeEntryDto{
		Name:            remainderLabel,
		File:            "",
		Category:        sharedCat,
		RawBytes:        raw,
		CompressedBytes: compPtr,
		EntryPoint:      "",
		Inputs:          []apigen.BuildSizeInputDto{},
		TruncatedInputs: 0,
	}
	s.Entries = append(s.Entries[:keep], rem)
}

// capEntryInputs rolls tail inputs past limit into an explicit "(other)"
// remainder input and updates TruncatedInputs so input byte sums stay intact.
func capEntryInputs(e *apigen.BuildSizeEntryDto, limit int) {
	if len(e.Inputs) <= limit {
		return
	}
	if limit <= 0 {
		// Drop all inputs; count any real (non-remainder) inputs dropped.
		for _, in := range e.Inputs {
			if in.Path != remainderLabel {
				e.TruncatedInputs++
			}
		}
		e.Inputs = []apigen.BuildSizeInputDto{}
		return
	}
	// Separate any pre-existing "(other)" remainder so repeated shrinks merge cleanly.
	var remBytes int64
	hasRem := false
	real := make([]apigen.BuildSizeInputDto, 0, len(e.Inputs))
	for _, in := range e.Inputs {
		if in.Path == remainderLabel {
			remBytes += in.Bytes
			hasRem = true
		} else {
			real = append(real, in)
		}
	}
	keep := limit - 1
	if len(real) <= keep && !hasRem {
		return
	}
	if len(real) > keep {
		for _, in := range real[keep:] {
			remBytes += in.Bytes
			e.TruncatedInputs++
		}
		real = real[:keep]
		hasRem = true
	}
	if hasRem {
		real = append(real, apigen.BuildSizeInputDto{
			Path:  remainderLabel,
			Group: remainderLabel,
			Bytes: remBytes,
		})
	}
	e.Inputs = real
}

// capTotalInputs ensures the total input count across all entries does not
// exceed limit by trimming the entries with the most inputs first.
func capTotalInputs(s *apigen.StepReportSizes, limit int) {
	total := 0
	for _, e := range s.Entries {
		total += len(e.Inputs)
	}
	if total <= limit {
		return
	}
	// Compute a uniform per-entry ceiling via binary search that brings the
	// total inputs within limit while keeping the richest breakdown possible.
	lo, hi := 0, maxSizeInputsPerEntry
	for lo < hi {
		mid := (lo + hi + 1) / 2
		sum := 0
		for _, e := range s.Entries {
			sum += min(len(e.Inputs), mid)
		}
		if sum <= limit {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	for i := range s.Entries {
		capEntryInputs(&s.Entries[i], lo)
	}
}

// shrinkSizesToFit trims inputs (rolling them into "(other)" remainders) and,
// as a last resort, tail entries until serialized JSON fits in byteLimit.
func shrinkSizesToFit(s *apigen.StepReportSizes, byteLimit int) {
	if byteLimit <= 0 || sizeOf(s) <= byteLimit {
		return
	}
	maxIn := 0
	for _, e := range s.Entries {
		maxIn = max(maxIn, len(e.Inputs))
	}
	for capIn := maxIn / 2; sizeOf(s) > byteLimit && maxIn > 0; {
		for i := range s.Entries {
			capEntryInputs(&s.Entries[i], capIn)
		}
		if capIn == 0 {
			break
		}
		maxIn = capIn
		capIn /= 2
	}
	for sizeOf(s) > byteLimit && len(s.Entries) > 1 {
		next := max(1, len(s.Entries)/2)
		capEntries(s, next)
		recomputeSizeAggregates(s)
	}
}

// recomputeSizeAggregates calculates Totals and Categories from Entries.
func recomputeSizeAggregates(s *apigen.StepReportSizes) {
	type catAcc struct {
		raw     int64
		comp    int64
		allComp bool
		count   int32
	}
	byCat := map[string]*catAcc{}
	var totalRaw, totalComp int64
	totalAllComp := len(s.Entries) > 0
	for _, e := range s.Entries {
		totalRaw += e.RawBytes
		if e.CompressedBytes != nil {
			totalComp += *e.CompressedBytes
		} else {
			totalAllComp = false
		}
		a := byCat[e.Category]
		if a == nil {
			a = &catAcc{allComp: true}
			byCat[e.Category] = a
		}
		a.raw += e.RawBytes
		a.count++
		if e.CompressedBytes != nil {
			a.comp += *e.CompressedBytes
		} else {
			a.allComp = false
		}
	}
	var totalCompPtr *int64
	if totalAllComp {
		v := totalComp
		totalCompPtr = &v
	}
	s.Totals = apigen.BuildSizeTotalsDto{RawBytes: totalRaw, CompressedBytes: totalCompPtr}
	s.Categories = make([]apigen.BuildSizeCategoryDto, 0, len(byCat))
	for cat, a := range byCat {
		var compPtr *int64
		if a.allComp {
			v := a.comp
			compPtr = &v
		}
		s.Categories = append(s.Categories, apigen.BuildSizeCategoryDto{
			Category:        cat,
			RawBytes:        a.raw,
			CompressedBytes: compPtr,
			Count:           a.count,
		})
	}
	slices.SortFunc(s.Categories, func(a, b apigen.BuildSizeCategoryDto) int {
		return compareCategory(a.Category, b.Category)
	})
}

// sanitizeSizes validates and redacts/clips an uploaded StepReportSizes payload.
func sanitizeSizes(s *apigen.StepReportSizes) error {
	if s == nil {
		return nil
	}
	s.Producer = label(s.Producer)
	if s.Totals.RawBytes < 0 || (s.Totals.CompressedBytes != nil && *s.Totals.CompressedBytes < 0) {
		return fmt.Errorf("sizes totals hold negative byte counts")
	}
	if s.Categories == nil {
		s.Categories = []apigen.BuildSizeCategoryDto{}
	}
	for i := range s.Categories {
		c := &s.Categories[i]
		c.Category = label(c.Category)
		if c.RawBytes < 0 || c.Count < 0 || (c.CompressedBytes != nil && *c.CompressedBytes < 0) {
			return fmt.Errorf("sizes category %q holds negative values", c.Category)
		}
	}
	if s.Entries == nil {
		s.Entries = []apigen.BuildSizeEntryDto{}
	}
	if len(s.Entries) > maxSizeEntries {
		return fmt.Errorf("sizes holds more than %d entries", maxSizeEntries)
	}
	for i := range s.Entries {
		e := &s.Entries[i]
		e.Name = label(e.Name)
		e.File = label(e.File)
		e.Category = label(e.Category)
		e.EntryPoint = label(e.EntryPoint)
		if e.RawBytes < 0 || e.TruncatedInputs < 0 || (e.CompressedBytes != nil && *e.CompressedBytes < 0) {
			return fmt.Errorf("sizes entry %q holds negative values", e.Name)
		}
		if e.Inputs == nil {
			e.Inputs = []apigen.BuildSizeInputDto{}
		}
		for j := range e.Inputs {
			in := &e.Inputs[j]
			in.Path = label(in.Path)
			in.Group = label(in.Group)
			if in.Bytes < 0 {
				return fmt.Errorf("sizes input %q holds negative bytes", in.Path)
			}
		}
	}
	return nil
}

// MarshalCompactSizeSummary serializes a redacted CompactSizeSummary for jsonb
// storage in release_report.size_summary.
func MarshalCompactSizeSummary(s *apigen.StepReportSizes, redact func(string) string) ([]byte, error) {
	compact := BuildCompactSizeSummary(s)
	b, err := json.Marshal(compact)
	if err != nil {
		return nil, err
	}
	if redact != nil {
		b = []byte(redact(string(b)))
	}
	return b, nil
}
