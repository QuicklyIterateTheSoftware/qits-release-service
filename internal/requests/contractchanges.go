package requests

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
)

// The contract changes of a request (qits-5227): the pacts it adds, removes
// and changes, and the provider states it declares or relies on, read from
// git at its fold and at its base at each read, stored nowhere, and no gate
// reads it. The files are the repository's own: what they hold is not trusted.

// The files are read contractReaders at a time, of at most maxPactFiles
// pacts, for at most contractTime. The answer names at most maxStateNames
// states, of maxContractName bytes each, and maxContractsLeft files left out.
const (
	contractReaders  = 4
	maxPactFiles     = 100
	maxStateNames    = 1000
	maxContractName  = 300
	maxContractsLeft = 100
)

var contractTime = 10 * time.Second

// pactPath is where a repository commits the pacts it writes as consumer: the
// rule of the test report (internal/reports) and of the published pact
// packages (internal/publish), which also want the provider declared.
var pactPath = regexp.MustCompile(`^pacts/[^/]+\.json$`)

const goldenMasters = "golden-masters"

// ContractChanges answers what the request's fold changes of the contracts
// its repository commits, against its base.
func (s *Service) ContractChanges(ctx context.Context, repoID, ref string) (apigen.ReleaseRequestContractChangesDto, error) {
	f, err := s.foldOf(ctx, repoID, ref)
	if err != nil {
		return apigen.ReleaseRequestContractChangesDto{}, err
	}
	out := noContractChanges(f, apigen.ContractChangesStateNotFolded)
	if !f.folded() {
		return out, nil
	}
	base, err := s.namedBase(ctx, f.r, f.heads)
	var changes githost.Changes
	if err == nil {
		out.Base, out.BaseTag = &base.SHA, base.Tag
		changes, err = githost.AllChanges(ctx, s.Githost, f.r.RepoID, f.sha(), base.SHA)
	}
	if err == nil {
		err = s.contractsOf(ctx, contractReader{s.Githost, f.r.RepoID, base.SHA, f.sha()}, changes, &out)
	}
	switch {
	case errors.Is(err, githost.ErrNoSuchRev):
		return noContractChanges(f, apigen.ContractChangesStateCommitGone), nil
	case err != nil:
		return out, failed(f.r, err)
	}
	return out, nil
}

// noContractChanges is the answer of a fold nothing was compared of.
func noContractChanges(f fold, state apigen.ContractChangesState) apigen.ReleaseRequestContractChangesDto {
	return apigen.ReleaseRequestContractChangesDto{State: state, MergedSha: f.r.MergedSha, Base: nil, BaseTag: nil, Pacts: []apigen.PactChangeDto{},
		ProviderStates: apigen.StateNameChangesDto{Added: []string{}, Removed: []string{}, AddedTotal: 0, RemovedTotal: 0},
		LeftOut:        []apigen.ContractLeftOutDto{}, LeftOutTotal: 0}
}

// contractPair is one contract file on both sides, "" where it is none.
type contractPair struct{ before, after string }

// name is where a reader finds the file: in the fold, else in the base.
func (p contractPair) name() string {
	if p.after != "" {
		return p.after
	}
	return p.before
}

// compared is the reason of a file that is not left out.
var compared apigen.ContractLeftOutReason

// contractDiff is what one pair came to: rows, whose states are not cut yet,
// or why it was left out.
type contractDiff struct {
	why    apigen.ContractLeftOutReason
	pacts  []apigen.PactChangeDto
	states apigen.StateNameChangesDto
}

// contractsOf fills out with what changes changed of the contracts.
func (s *Service) contractsOf(ctx context.Context, r contractReader, changes githost.Changes, out *apigen.ReleaseRequestContractChangesDto) error {
	after, err := r.declared(ctx, r.fold)
	if err != nil {
		return err
	}
	before, index := after, contractPair{}
	var pacts []contractPair
	for _, c := range changes.Files {
		p := sidesOf(c)
		if p.before == dsl.ReleasePath || p.after == dsl.ReleasePath {
			if before, err = r.declared(ctx, r.base); err != nil {
				return err
			}
		}
		if !pactPath.MatchString(p.before) {
			p.before = ""
		}
		if !pactPath.MatchString(p.after) {
			p.after = ""
		}
		if p != (contractPair{}) {
			pacts = append(pacts, p)
		}
	}
	if before.index != after.index || slices.ContainsFunc(changes.Files, func(c githost.FileChange) bool {
		p := sidesOf(c)
		return p.before == before.index || p.after == after.index
	}) {
		index = contractPair{before.index, after.index}
	}
	leave := func(path *string, why apigen.ContractLeftOutReason) {
		if out.LeftOutTotal++; len(out.LeftOut) < maxContractsLeft {
			out.LeftOut = append(out.LeftOut, apigen.ContractLeftOutDto{Path: path, Reason: why})
		}
	}
	if changes.Truncated {
		leave(nil, apigen.ContractLeftOutReasonChangesCut)
	}
	slices.SortFunc(pacts, func(a, b contractPair) int { return strings.Compare(a.name(), b.name()) })
	// The index first: it is one file, and the time may run out.
	pairs := append([]contractPair{index}, pacts[:min(len(pacts), maxPactFiles)]...)
	diffs := make([]*contractDiff, len(pairs))
	err = within(ctx, contractTime, contractReaders, len(pairs), func(ctx context.Context, i int) error {
		compare := r.pact
		if i == 0 {
			compare = r.index
		}
		d, err := compare(ctx, pairs[i])
		if err == nil {
			diffs[i] = &d
		}
		return err
	})
	if err != nil {
		return err
	}
	names := maxStateNames
	for i, d := range diffs {
		at := ptr(pairs[i].name())
		switch {
		case d == nil:
			leave(at, apigen.ContractLeftOutReasonTime)
			continue
		case d.why != compared:
			leave(at, d.why)
			continue
		}
		cut := false
		if i == 0 {
			cut = cutStates(&d.states, &names)
			out.ProviderStates = d.states
		}
		for _, p := range d.pacts {
			cut = cutStates(&p.ProviderStates, &names) || cut
			out.Pacts = append(out.Pacts, p)
		}
		if cut {
			leave(at, apigen.ContractLeftOutReasonTooManyStates)
		}
	}
	for _, p := range pacts[len(pairs)-1:] {
		leave(ptr(p.name()), apigen.ContractLeftOutReasonTooManyFiles)
	}
	switch {
	case out.LeftOutTotal > 0:
		out.State = apigen.ContractChangesStateIncomplete
	case len(out.Pacts) > 0 || out.ProviderStates.AddedTotal+out.ProviderStates.RemovedTotal > 0:
		out.State = apigen.ContractChangesStateChanged
	case before.any || after.any:
		out.State = apigen.ContractChangesStateNothingChanged
	default:
		out.State = apigen.ContractChangesStateNoContracts
	}
	return nil
}

// sidesOf is where the file of a change is before and after it, "" where it
// is not, or is a submodule. The source of a copy is still there, so a copy
// is a new file.
func sidesOf(c githost.FileChange) contractPair {
	p := contractPair{c.Path, c.Path}
	switch c.ChangeType {
	case "ADDED", "COPIED":
		p.before = ""
	case "DELETED":
		p.after = ""
	default:
		if c.OldPath != nil {
			p.before = *c.OldPath
		}
	}
	if text(c.OldMode) == "160000" {
		p.before = ""
	}
	if text(c.NewMode) == "160000" {
		p.after = ""
	}
	return p
}

// contractReader reads the contract files of one repository at a request's
// base and fold.
type contractReader struct {
	githost    Githost
	repoID     string
	base, fold string
}

// declaration is what a release.yml says of the contracts: where the golden
// masters' index is, and whether it declares golden masters or pacts.
type declaration struct {
	index string
	any   bool
}

// declared reads contracts: at rev, as the release publishes it: the golden
// masters are in golden-masters.from. A release.yml that does not say, or
// cannot be read, leaves them where every repository has them; the build
// itself refuses a broken one.
func (r contractReader) declared(ctx context.Context, rev string) (declaration, error) {
	out := declaration{index: goldenMasters + "/index.json", any: false}
	if rev == githost.EmptyTree {
		return out, nil
	}
	content, err := r.githost.File(ctx, r.repoID, rev, dsl.ReleasePath)
	switch {
	case errors.Is(err, githost.ErrNotFound):
		return out, nil
	case errors.Is(err, githost.ErrTooLarge), errors.Is(err, githost.ErrBinary):
		out.any = true
		return out, nil
	case err != nil:
		return out, err
	}
	var file struct {
		Contracts struct {
			GoldenMasters *struct {
				From string `yaml:"from"`
			} `yaml:"golden-masters"`
			Pacts map[string]any `yaml:"pacts"`
		} `yaml:"contracts"`
	}
	if yaml.Unmarshal([]byte(content), &file) != nil {
		out.any = true
		return out, nil
	}
	gm := file.Contracts.GoldenMasters
	out.any = gm != nil || len(file.Contracts.Pacts) > 0
	if gm != nil {
		if from := strings.TrimSuffix(gm.From, "/"); from != "" && fs.ValidPath(from) {
			out.index = path.Join(from, "index.json")
		}
	}
	return out, nil
}

// read reads one contract file into out, or says why it is left out. there is
// false when the file is not there: a path of "" never is.
func (r contractReader) read(ctx context.Context, rev, path string, out any) (there bool, why apigen.ContractLeftOutReason, _ error) {
	if path == "" || rev == githost.EmptyTree {
		return false, compared, nil
	}
	content, err := r.githost.File(ctx, r.repoID, rev, path)
	switch {
	case errors.Is(err, githost.ErrNotFound):
		return false, compared, nil
	case errors.Is(err, githost.ErrTooLarge):
		return false, apigen.ContractLeftOutReasonTooLarge, nil
	case errors.Is(err, githost.ErrBinary):
		return false, apigen.ContractLeftOutReasonNotJSON, nil
	case errors.Is(err, githost.ErrRefused):
		return false, apigen.ContractLeftOutReasonNotAContract, nil
	case err != nil:
		return false, compared, err
	}
	switch raw := []byte(content); {
	case !json.Valid(raw):
		return false, apigen.ContractLeftOutReasonNotJSON, nil
	case json.Unmarshal(raw, out) != nil:
		return false, apigen.ContractLeftOutReasonNotAContract, nil
	}
	return true, compared, nil
}

// named is a thing with a name: a provider state, a pact's participant.
type named struct {
	Name string `json:"name"`
}

func nameless(n named) bool { return n.Name == "" }

func namesOf(list []named) []string {
	out := make([]string, 0, len(list))
	for _, n := range list {
		out = append(out, n.Name)
	}
	return out
}

// index compares the provider states the golden masters' index declares.
func (r contractReader) index(ctx context.Context, p contractPair) (out contractDiff, _ error) {
	var states [2][]string
	for i, at := range []struct{ rev, path string }{{r.base, p.before}, {r.fold, p.after}} {
		var file struct {
			States []named `json:"states"`
		}
		there, why, err := r.read(ctx, at.rev, at.path, &file)
		if there && (file.States == nil || slices.ContainsFunc(file.States, nameless)) {
			why = apigen.ContractLeftOutReasonNotAContract
		}
		if err != nil || why != compared {
			return contractDiff{why: why}, err
		}
		states[i] = namesOf(file.States)
	}
	out.states = diffStates(states[0], states[1])
	return out, nil
}

// interaction is one interaction of a pact: its description with the names of
// its provider states, which tell it from the others, and what it says.
type interaction struct{ id, content string }

// pact is one side of a pact file.
type pact struct {
	consumer, provider string
	interactions       []interaction
	states             []string
}

// pact compares a pact file. A file that names another consumer or provider
// than before is another pact: the old one is removed, the new one added. A
// file whose interactions are the same as before, in whatever order, is no
// change.
func (r contractReader) pact(ctx context.Context, p contractPair) (contractDiff, error) {
	var sides [2]*pact
	for i, at := range []struct{ rev, path string }{{r.base, p.before}, {r.fold, p.after}} {
		side, why, err := r.readPact(ctx, at.rev, at.path)
		if err != nil || why != compared {
			return contractDiff{why: why}, err
		}
		sides[i] = side
	}
	before, after := sides[0], sides[1]
	var out contractDiff
	switch {
	case before != nil && after != nil && before.consumer == after.consumer && before.provider == after.provider:
		if row := diffPact(apigen.PactChangeKindChanged, p.after, before, after); row.InteractionsAdded+row.InteractionsRemoved+row.InteractionsChanged > 0 {
			out.pacts = append(out.pacts, row)
		}
	default:
		if before != nil {
			out.pacts = append(out.pacts, diffPact(apigen.PactChangeKindRemoved, p.before, before, &pact{}))
		}
		if after != nil {
			out.pacts = append(out.pacts, diffPact(apigen.PactChangeKindAdded, p.after, &pact{}, after))
		}
	}
	return out, nil
}

// readPact reads a pact; nil when it is not there, or is left out.
func (r contractReader) readPact(ctx context.Context, rev, path string) (*pact, apigen.ContractLeftOutReason, error) {
	var file struct {
		Consumer     named             `json:"consumer"`
		Provider     named             `json:"provider"`
		Interactions []json.RawMessage `json:"interactions"`
	}
	there, why, err := r.read(ctx, rev, path, &file)
	if err != nil || why != compared {
		return nil, why, err
	}
	if !there {
		if path != "" && rev != githost.EmptyTree {
			// The githost listed the file at this commit.
			return nil, compared, githost.ErrNoSuchRev
		}
		return nil, compared, nil
	}
	out := &pact{consumer: file.Consumer.Name, provider: file.Provider.Name}
	if nameless(file.Consumer) || nameless(file.Provider) || file.Interactions == nil {
		return nil, apigen.ContractLeftOutReasonNotAContract, nil
	}
	for _, raw := range file.Interactions {
		var i struct {
			Description string  `json:"description"`
			States      []named `json:"providerStates"`
		}
		if json.Unmarshal(raw, &i) != nil || i.Description == "" || slices.ContainsFunc(i.States, nameless) {
			return nil, apigen.ContractLeftOutReasonNotAContract, nil
		}
		names := namesOf(i.States)
		out.states = append(out.states, names...)
		out.interactions = append(out.interactions, interaction{strings.Join(append([]string{i.Description}, names...), "\x00"), promised(raw)})
	}
	return out, compared, nil
}

// promised is what an interaction promises, spelled one way: the order of its
// fields does not count, nor its comments, which only say who calls, nor the
// key the pact library numbers it by.
func promised(raw json.RawMessage) string {
	var fields map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	_ = d.Decode(&fields) // it is a JSON object: readPact decoded it
	delete(fields, "comments")
	delete(fields, "key")
	out, _ := json.Marshal(fields)
	return string(out)
}

// diffPact compares the interactions of two sides of a pact. Interactions are
// matched by description and provider states; of several with the same ones,
// those that promise the same are matched first.
func diffPact(kind apigen.PactChangeKind, path string, before, after *pact) apigen.PactChangeDto {
	of := after
	if kind == apigen.PactChangeKindRemoved {
		of = before
	}
	out := apigen.PactChangeDto{Change: kind, Consumer: clipTo(of.consumer, maxContractName), Provider: clipTo(of.provider, maxContractName), Path: path,
		InteractionsBefore: int32(len(before.interactions)), InteractionsAfter: int32(len(after.interactions)),
		InteractionsAdded: 0, InteractionsRemoved: 0, InteractionsChanged: 0, ProviderStates: diffStates(before.states, after.states)}
	same := map[interaction]int{}
	was, is := map[string]int32{}, map[string]int32{}
	for _, i := range before.interactions {
		same[i]++
		was[i.id]++
	}
	for _, i := range after.interactions {
		if same[i] > 0 {
			same[i]--
			was[i.id]--
			continue
		}
		is[i.id]++
	}
	for id, n := range is {
		changed := min(n, was[id])
		out.InteractionsChanged += changed
		out.InteractionsAdded += n - changed
	}
	out.InteractionsRemoved = out.InteractionsBefore + out.InteractionsAdded - out.InteractionsAfter
	return out
}

// diffStates are the names on one side only, in order, each once.
func diffStates(before, after []string) apigen.StateNameChangesDto {
	only := func(of, without []string) []string {
		have := make(map[string]bool, len(without))
		for _, n := range without {
			have[n] = true
		}
		out := []string{}
		for _, n := range of {
			if !have[n] {
				have[n] = true
				out = append(out, n)
			}
		}
		slices.Sort(out)
		return out
	}
	added, removed := only(after, before), only(before, after)
	return apigen.StateNameChangesDto{Added: added, Removed: removed, AddedTotal: int32(len(added)), RemovedTotal: int32(len(removed))}
}

// cutStates keeps the first of the names, as many as left still allows, each
// clipped, and says whether it cut any off.
func cutStates(c *apigen.StateNameChangesDto, left *int) bool {
	for _, list := range []*[]string{&c.Added, &c.Removed} {
		*list = (*list)[:min(len(*list), *left)]
		*left -= len(*list)
		for i, n := range *list {
			(*list)[i] = clipTo(n, maxContractName)
		}
	}
	return len(c.Added) < int(c.AddedTotal) || len(c.Removed) < int(c.RemovedTotal)
}
