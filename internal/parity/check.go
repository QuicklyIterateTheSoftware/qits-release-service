// Package parity is the pact parity check (qits-2465), ported from
// qits-ci's CiPactParity and CiPactParityInputs: two consumers that declare
// each other in contracts.mirror must record the same operations against
// every provider, or say why not.
//
// Since qits-3721 drift between the two is told, never refused: the step
// prints it and the parity report (report.go), which this service stores
// with the request, is where it shows. Only the gated fold's own defects
// still refuse it: a mirror framework this service cannot read, or a pact
// file of the fold that cannot be read whole.
//
// "X's operations must be made by Y" is checked only when Y declares
// mirror.repository: X. In the gated repository A's build, with B its
// mirror.repository:
//
//   - B's operations must be made by A always: A declares B, and A's
//     exclusions are read at the fold.
//   - A's operations must be made by B only when B's release.yml at its
//     newest release declares mirror.repository: A; otherwise the
//     direction is skipped, and the verdict's note says so.
//
// What B demands is read at B's newest release alone. What B offers is its
// newest release and the folds of its open release requests, so two
// mirrors can gain an operation together.
//
// The check is split by what reads what. The gated side's files are the
// fold's: the step reads them in the volume, with no token (Main). The
// counterpart's files are another repository's, at a tag and at other
// folds: this service reads them through the githost (Counterpart) and
// hands the step what it read, as JSON in QITS_PACT_COUNTERPART.
package parity

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// frameworks are the pact frameworks the check reads. Each writes pact v4
// and carries the operation in the same place, so all read alike.
var frameworks = []string{"pact-go", "pact-js", "pact-jvm"}

// Side is one consumer as the check reads it: its declaration and what its
// pact files say.
type Side struct {
	// Repository is the consumer's repository name, which names its pacts.
	Repository string `json:"repository"`
	// At is where it was read, for a person: "the fold <sha>", "release <v>".
	At string `json:"at"`
	// Mirror is its contracts.mirror, nil when it declares none.
	Mirror *Mirror `json:"mirror,omitempty"`
	// Made are the operations its pact files record, by provider, sorted.
	Made map[string][]string `json:"made,omitempty"`
	// Failures say why a file could not be read whole, each naming it.
	Failures []string `json:"failures,omitempty"`
	// Unavailable says why this side cannot be compared at all.
	Unavailable string `json:"unavailable,omitempty"`
	// Offered, for the counterpart: what it makes at its release and at the
	// folds of its open release requests, by provider.
	Offered map[string][]string `json:"offered,omitempty"`
	// Folds, for the counterpart: its open release requests that were read.
	Folds []string `json:"folds,omitempty"`
}

// Verdict is the check's answer. Refusal is a heading line and one line
// per problem with the gated fold itself, "" when it has none: a mirror
// framework this service cannot read, or a pact file of the fold that
// cannot be read whole. Drift is a heading line and one line per operation
// one side makes and the other neither makes nor excludes, and per
// counterpart that could not be compared, "" when parity holds. Drift never
// refuses (qits-3721): the parity report is where it shows. Note says what
// was not checked.
type Verdict struct {
	Refusal string
	Drift   string
	Note    string
}

// Read makes a side from its declaration and its pact files: files maps
// each declared path to its content, nil for a file at is without.
func Read(repository, at string, c *Contracts, files map[string][]byte) Side {
	s := Side{Repository: repository, At: at, Made: map[string][]string{}}
	if c != nil {
		s.Mirror = c.Mirror
	}
	for _, path := range PactPaths(repository, c) {
		content := files[path]
		if content == nil {
			s.Failures = append(s.Failures, repository+" declares "+path+" under contracts.pacts, but "+at+" carries no such file")
			continue
		}
		f := ReadPact(path, content)
		for _, why := range f.Failures {
			s.Failures = append(s.Failures, repository+"'s "+why)
		}
		if f.Provider != "" {
			s.Made[f.Provider] = union(s.Made[f.Provider], f.Operations)
		}
	}
	return s
}

// PactFile is what one pact file says.
type PactFile struct {
	Provider   string
	Operations []string
	Failures   []string
}

// ReadPact reads one pact v4 file: provider.name, and each interaction's
// comments.references.qits-call.operationId. An interaction without one is
// a failure naming its description: an operation the check cannot see is
// one it cannot compare.
func ReadPact(path string, content []byte) PactFile {
	var doc struct {
		Provider struct {
			Name any `json:"name"`
		} `json:"provider"`
		Interactions any `json:"interactions"`
	}
	if err := json.Unmarshal(content, &doc); err != nil {
		return PactFile{Failures: []string{path + " is not JSON: " + err.Error()}}
	}
	var f PactFile
	if f.Provider = text(doc.Provider.Name); f.Provider == "" {
		f.Failures = append(f.Failures, path+" names no provider.name")
	}
	interactions, ok := doc.Interactions.([]any)
	if !ok {
		f.Failures = append(f.Failures, path+" has no interactions array")
		return f
	}
	for _, i := range interactions {
		op := text(dig(i, "comments", "references", "qits-call", "operationId"))
		if op == "" {
			desc := text(dig(i, "description"))
			if desc == "" {
				desc = "null"
			}
			f.Failures = append(f.Failures, path+": interaction '"+desc+"' carries no comments.references.qits-call.operationId")
			continue
		}
		f.Operations = union(f.Operations, []string{op})
	}
	return f
}

// Check says whether the gated side and its counterpart are in parity.
// Nothing is checked unless gated declares contracts.mirror. Only the
// gated fold's own defects refuse it; drift between the two mirrors is
// told, never refused (qits-3721).
func Check(gated, counterpart Side) Verdict {
	mine := gated.Mirror
	if mine == nil {
		return Verdict{}
	}
	a, b := gated.Repository, mine.Repository
	heading := "pact parity between " + a + " and " + b + " fails (contracts.mirror):"
	if !contains(frameworks, mine.Framework) {
		fw := "missing"
		if mine.Framework != "" {
			fw = "'" + mine.Framework + "'"
		}
		return Verdict{Refusal: heading + "\n" + a + "'s contracts.mirror.framework is " + fw + " — this qits-release reads " +
			strings.Join(frameworks, ", ")}
	}
	var v Verdict
	if len(gated.Failures) > 0 {
		v.Refusal = strings.Join(append([]string{heading}, gated.Failures...), "\n")
	}
	var drift, missing []string
	if counterpart.Unavailable != "" {
		drift = append(drift, counterpart.Unavailable)
	} else {
		drift = append(drift, counterpart.Failures...)
		missing = missingOf(counterpart.Made, b, gated.Made, a, *mine)
		if theirs := counterpart.Mirror; theirs != nil && theirs.Repository == a {
			missing = append(missing, missingOf(gated.Made, a, counterpart.Offered, b, *theirs)...)
		} else {
			v.Note = b + " at " + counterpart.At + " declares no contracts.mirror naming " + a + ", so whether " + b +
				" makes " + a + "'s operations is not checked"
		}
	}
	if len(drift) > 0 || len(missing) > 0 {
		lines := append([]string{"pact parity between " + a + " and " + b + " does not hold (contracts.mirror; reported, not refused):"}, drift...)
		v.Drift = strings.Join(append(lines, union(nil, missing)...), "\n")
	}
	return v
}

// missingOf is every operation x makes that y neither makes nor excludes,
// one line each.
func missingOf(xMakes map[string][]string, x string, yMakes map[string][]string, y string, yDeclares Mirror) []string {
	var out []string
	for provider, ops := range xMakes {
		for _, op := range ops {
			if !contains(yMakes[provider], op) && !yDeclares.excludes(provider, op) {
				out = append(out, provider+" "+op+": made by "+x+", not by "+y+" and not excluded")
			}
		}
	}
	return out
}

// union is a and b, sorted, without repeats.
func union(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range append(append([]string{}, a...), b...) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// text is a non-blank JSON string, else "".
func text(v any) string {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		return s
	}
	return ""
}

// dig walks JSON objects along keys; nil when a step is not an object.
func dig(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

// MaxEncoded is the most bytes of a counterpart the step's environment
// carries: one environment value is at most 128 KiB.
const MaxEncoded = 96 << 10

// Encode is the counterpart as the step's QITS_PACT_COUNTERPART.
func Encode(s Side) (string, error) {
	// Strings, maps and slices of strings: it always encodes.
	b, _ := json.Marshal(s)
	if len(b) > MaxEncoded {
		return "", fmt.Errorf("the counterpart %s records more operations than a step's environment carries (%d bytes, at most %d)",
			s.Repository, len(b), MaxEncoded)
	}
	return string(b), nil
}

// Decode reads QITS_PACT_COUNTERPART strictly: a counterpart of another
// shape, or none, is an error.
func Decode(raw string) (Side, error) {
	if raw == "" {
		return Side{}, fmt.Errorf("QITS_PACT_COUNTERPART is not set")
	}
	if len(raw) > MaxEncoded {
		return Side{}, fmt.Errorf("QITS_PACT_COUNTERPART is longer than %d bytes", MaxEncoded)
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var s Side
	if err := dec.Decode(&s); err != nil {
		return Side{}, fmt.Errorf("QITS_PACT_COUNTERPART is not a counterpart: %v", err)
	}
	if !mirrorRule.MatchString(s.Repository) {
		return Side{}, fmt.Errorf("QITS_PACT_COUNTERPART names no repository")
	}
	return s, nil
}
