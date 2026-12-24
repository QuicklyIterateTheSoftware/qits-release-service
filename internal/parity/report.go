package parity

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
)

// The parity report (qits-3721): what the check compares, written down
// rather than only judged. Every operation one of the two mirrors makes
// and the other does not is an entry: unmatched, or ignored when the side
// that lacks it excludes it in its contracts.mirror, with that reason. The
// step prints it on one line (ReportPrefix) whatever its verdict; this
// service reads it from the log, names the commit that added each entry's
// interaction and stores it with the request. It never changes the
// step's verdict.
//
// Unlike the gate, the report reads both sides as they are: the fold, and
// the counterpart at its newest release (Made, not Offered), so the delta
// of the fold against main is the difference of two reports.

// ReportPrefix starts the log line that carries the report's head as
// JSON (header); this service reads the last such line of the step's log.
const ReportPrefix = "qits-release-parity: "

// ReportKind is the kind release_request_report stores the report under.
const ReportKind = "parity"

// Report is one fold's parity, as its step read it.
type Report struct {
	// Repository is the gated side, Counterpart its mirror.
	Repository  string `json:"repository"`
	Counterpart string `json:"counterpart"`
	// CounterpartAt is where the counterpart was read: "release <v>".
	CounterpartAt string `json:"counterpartAt"`
	// Entries are the operations one side makes and the other does not,
	// sorted by provider, operation and the side that makes it.
	Entries []Entry `json:"entries"`
	// Failures are the files that could not be read whole, on either
	// side: a report with failures may miss entries.
	Failures []string `json:"failures,omitempty"`
}

// Entry is one operation made by one side and not by the other.
type Entry struct {
	Provider    string `json:"provider"`
	OperationID string `json:"operationId"`
	// MadeBy is the repository whose pacts record it, LackedBy the one
	// whose pacts do not.
	MadeBy   string `json:"madeBy"`
	LackedBy string `json:"lackedBy"`
	// Status is Unmatched or Ignored.
	Status string `json:"status"`
	// Reason is the exclusion's reason, for an ignored entry; empty, and
	// still written, for an unmatched one, so every entry of a list has
	// the same fields (a consumer's contract kit binds each one).
	Reason string `json:"reason"`
	// Pact is the pact file of MadeBy that records it.
	Pact string `json:"pact"`
	// Introduction is the commit of MadeBy that added the interaction to
	// Pact, which this service asks the githost for when it stores the
	// report; null when it could not be traced. The step never prints it.
	Introduction *Introduction `json:"introduction,omitempty"`
}

// Introduction is the commit that added an entry's interaction to its pact
// file, and the work items its subject names (feat(qits-NNNN): ...).
type Introduction struct {
	Sha      string `json:"sha"`
	ShortSha string `json:"shortSha"`
	Subject  string `json:"subject"`
	Author   string `json:"author"`
	Date     string `json:"date"`
	// Tickets are the qualified ids of the subject, empty for a subject
	// that names none.
	Tickets []string `json:"tickets"`
}

// PactOf is one pact file a report's entries are read from: the file Pact
// of the repository MadeBy.
type PactOf struct {
	MadeBy string
	Pact   string
}

// Pacts are the distinct pact files the report's entries name, in the
// entries' order.
func (r Report) Pacts() []PactOf {
	var out []PactOf
	for _, e := range r.Entries {
		p := PactOf{MadeBy: e.MadeBy, Pact: e.Pact}
		if e.Pact != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// Attribute sets the introduction of every entry read from pact whose
// operation byOperation names; the others keep theirs.
func (r *Report) Attribute(pact PactOf, byOperation map[string]Introduction) {
	for i, e := range r.Entries {
		if e.MadeBy != pact.MadeBy || e.Pact != pact.Pact {
			continue
		}
		if in, ok := byOperation[e.OperationID]; ok {
			if in.Tickets == nil {
				in.Tickets = []string{}
			}
			r.Entries[i].Introduction = &in
		}
	}
}

// Key names an entry across reports: the same operation made by the same
// side.
func (e Entry) Key() string { return e.Provider + " " + e.OperationID + " " + e.MadeBy }

// Unmatched counts the report's unmatched entries.
func (r Report) Unmatched() int {
	n := 0
	for _, e := range r.Entries {
		if e.Status == apigen.ParityStatusUnmatched.String() {
			n++
		}
	}
	return n
}

// BuildReport writes the report of gated against counterpart. It answers
// ok false when gated declares no contracts.mirror, or the counterpart
// cannot be compared at all.
func BuildReport(gated, counterpart Side) (Report, bool) {
	mine := gated.Mirror
	if mine == nil || counterpart.Unavailable != "" {
		return Report{}, false
	}
	r := Report{Repository: gated.Repository, Counterpart: counterpart.Repository, CounterpartAt: counterpart.At, Entries: []Entry{}}
	r.Failures = append(append(r.Failures, gated.Failures...), counterpart.Failures...)
	var theirs Mirror
	if counterpart.Mirror != nil && counterpart.Mirror.Repository == gated.Repository {
		theirs = *counterpart.Mirror
	}
	r.Entries = append(entriesOf(counterpart.Made, counterpart.Repository, gated.Made, gated.Repository, *mine),
		entriesOf(gated.Made, gated.Repository, counterpart.Made, counterpart.Repository, theirs)...)
	sort.Slice(r.Entries, func(i, j int) bool {
		a, b := r.Entries[i], r.Entries[j]
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		if a.OperationID != b.OperationID {
			return a.OperationID < b.OperationID
		}
		return a.MadeBy < b.MadeBy
	})
	return r, true
}

// entriesOf is every operation x makes that y does not, ignored where y's
// declaration excludes it.
func entriesOf(xMakes map[string][]string, x string, yMakes map[string][]string, y string, yDeclares Mirror) []Entry {
	var out []Entry
	for provider, ops := range xMakes {
		for _, op := range ops {
			if contains(yMakes[provider], op) {
				continue
			}
			e := Entry{Provider: provider, OperationID: op, MadeBy: x, LackedBy: y, Status: apigen.ParityStatusUnmatched.String(), Pact: PactPath(x, provider)}
			if reason, ok := yDeclares.reason(provider, op); ok {
				e.Status, e.Reason = apigen.ParityStatusIgnored.String(), reason
			}
			out = append(out, e)
		}
	}
	return out
}

// reason is why the declaration excuses operation of provider, ok false
// when it does not.
func (m Mirror) reason(provider, operation string) (string, bool) {
	e, ok := m.Excluded[provider]
	if !ok {
		return "", false
	}
	if r, named := e.Operations[operation]; named {
		return r, true
	}
	return e.Reason, e.Reason != ""
}

// EntryPrefix starts each log line that carries one entry of the report,
// printed before the ReportPrefix line. One line per entry keeps every
// line short: a long line would be split by the container's log.
const EntryPrefix = "qits-release-parity-entry: "

// header is the ReportPrefix line: the report without its entries, and
// how many entry lines come before it.
type header struct {
	Repository    string   `json:"repository"`
	Counterpart   string   `json:"counterpart"`
	CounterpartAt string   `json:"counterpartAt"`
	Failures      []string `json:"failures,omitempty"`
	Entries       int      `json:"entries"`
}

// Lines are the report as the step prints it: one EntryPrefix line per
// entry, then the ReportPrefix line. bound starts each (tool.Bound).
func (r Report) Lines(bound string) []string {
	var out []string
	for _, e := range r.Entries {
		b, _ := json.Marshal(e)
		out = append(out, bound+EntryPrefix+string(b))
	}
	b, _ := json.Marshal(header{Repository: r.Repository, Counterpart: r.Counterpart, CounterpartAt: r.CounterpartAt,
		Failures: r.Failures, Entries: len(r.Entries)})
	return append(out, bound+ReportPrefix+string(b))
}

// ParseReport reads the report from a step's log: its last ReportPrefix
// line and the entry lines since the ReportPrefix line before it,
// strictly. ok is false when the log holds none, a line of another shape,
// or not as many entries as the report line counts (a log cut short).
func ParseReport(log string) (Report, bool) {
	lines := strings.Split(log, "\n")
	last := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(strings.TrimSpace(lines[i]), ReportPrefix) {
			last = i
			break
		}
	}
	if last < 0 {
		return Report{}, false
	}
	var h header
	if !strict(strings.TrimPrefix(strings.TrimSpace(lines[last]), ReportPrefix), &h) || h.Repository == "" || h.Entries < 0 {
		return Report{}, false
	}
	r := Report{Repository: h.Repository, Counterpart: h.Counterpart, CounterpartAt: h.CounterpartAt, Failures: h.Failures, Entries: []Entry{}}
	for i := last - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if strings.HasPrefix(l, ReportPrefix) {
			break
		}
		raw, found := strings.CutPrefix(l, EntryPrefix)
		if !found {
			continue
		}
		var e Entry
		if !strict(raw, &e) || e.Provider == "" || e.OperationID == "" || (e.Status != apigen.ParityStatusUnmatched.String() && e.Status != apigen.ParityStatusIgnored.String()) {
			return Report{}, false
		}
		r.Entries = append(r.Entries, e)
	}
	if len(r.Entries) != h.Entries {
		return Report{}, false
	}
	slices.Reverse(r.Entries)
	return r, true
}

// strict decodes one JSON value into v, refusing unknown fields and
// anything after it.
func strict(raw string, v any) bool {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(v) == nil && !dec.More()
}
