package requests_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/requests"
)

// contracted is a githost with the changes of one commit, and the files on
// both sides of it: before holds those of its base, after its own.
type contracted struct {
	patched
	before, after map[string]string
}

func (c *contracted) File(ctx context.Context, _, rev, path string) (string, error) {
	files, side := c.after, "after:"
	if rev == c.base {
		files, side = c.before, "before:"
	}
	c.mu.Lock()
	c.asked = append(c.asked, side+path)
	c.running++
	c.top = max(c.top, c.running)
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.running--; c.mu.Unlock() }()
	if c.stuck[path] {
		<-ctx.Done()
		return "", ctx.Err()
	}
	time.Sleep(c.delay)
	if err := c.errs[path]; err != nil {
		return "", err
	}
	content, ok := files[path]
	if !ok {
		return "", githost.ErrNotFound
	}
	return content, nil
}

// says is one interaction of a pact: its description, its answer and its states.
func says(description, answer string, states ...string) string {
	for i, s := range states {
		states[i] = fmt.Sprintf(`{"name": %q, "params": {"id": 1}}`, s)
	}
	return fmt.Sprintf(`{"description": %q, "providerStates": [%s], "response": {"body": %q}}`, description, strings.Join(states, ","), answer)
}

func pactOf(provider string, interactions ...string) string {
	return fmt.Sprintf(`{"consumer": {"name": "app"}, "provider": {"name": %q}, "interactions": [%s]}`, provider, strings.Join(interactions, ","))
}

func indexOf(states ...string) string {
	for i, s := range states {
		states[i] = fmt.Sprintf(`{"name": %q, "operations": []}`, s)
	}
	return `{"formatVersion": 1, "states": [` + strings.Join(states, ",") + `]}`
}

func changed(kind string, paths ...string) (out []githost.FileChange) {
	for _, p := range paths {
		out = append(out, githost.FileChange{Path: p, ChangeType: kind})
	}
	return out
}

func toldStates(c apigen.StateNameChangesDto) (out string) {
	if c.AddedTotal > 0 {
		out += fmt.Sprintf(" +%d%v", c.AddedTotal, c.Added)
	}
	if c.RemovedTotal > 0 {
		out += fmt.Sprintf(" -%d%v", c.RemovedTotal, c.Removed)
	}
	return out
}

// toldContracts is an answer in lines.
func toldContracts(c apigen.ReleaseRequestContractChangesDto) string {
	out := []string{c.State.String() + toldStates(c.ProviderStates)}
	for _, p := range c.Pacts {
		out = append(out, fmt.Sprintf("%s %s>%s %s %d>%d +%d-%d~%d%s", p.Change, p.Consumer, p.Provider, p.Path, p.InteractionsBefore, p.InteractionsAfter,
			p.InteractionsAdded, p.InteractionsRemoved, p.InteractionsChanged, toldStates(p.ProviderStates)))
	}
	for _, l := range c.LeftOut {
		out = append(out, text(l.Path)+":"+l.Reason.String())
	}
	return strings.Join(out, "\n")
}

const (
	releaseYML = ".config/qits/release.yml"
	index      = "golden-masters/index.json"
	declares   = "contracts:\n  pacts:\n    ci: { packages: [maven] }\n"
)

// What a request changes of its repository's contracts, file by file.
func TestTheContractChanges(t *testing.T) {
	env, _, gh := setup(t)
	s, _ := withFaults(env)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	type files = map[string]string
	one, two := says("a", "1", "s1"), says("b", "1", "s2")
	for name, c := range map[string]struct {
		changes       []githost.FileChange
		before, after files
		want          string
	}{
		"no contracts":                      {changed("MODIFIED", "a.go", "web/pacts/x.json", "pacts/deep/x.json", "pacts/README.md"), nil, nil, "NO_CONTRACTS"},
		"contracts none of which changed":   {changed("MODIFIED", "a.go"), nil, files{releaseYML: declares}, "NOTHING_CHANGED"},
		"a release.yml that does not parse": {changed("MODIFIED", index), files{index: indexOf()}, files{releaseYML: "contracts: [", index: indexOf("x")}, "CHANGED +1[x]"},
		"a new, a removed and a changed pact": {append(append(changed("ADDED", "pacts/new.json"), changed("DELETED", "pacts/gone.json")...), changed("MODIFIED", "pacts/app_ci.json")...),
			files{"pacts/gone.json": pactOf("old", one), "pacts/app_ci.json": pactOf("ci", one, two, says("c", "1"))},
			files{"pacts/new.json": pactOf("idp", one, says("a", "1", "s2")), "pacts/app_ci.json": pactOf("ci", two, says("a", "2", "s1"), says("d", "1", "s3", "s2"))},
			"CHANGED\nCHANGED app>ci pacts/app_ci.json 3>3 +1-1~1 +1[s3]\nREMOVED app>old pacts/gone.json 1>0 +0-1~0 -1[s1]\nADDED app>idp pacts/new.json 0>2 +2-0~0 +2[s1 s2]"},
		"the same interactions in another order, with other comments": {changed("MODIFIED", "pacts/a.json"), files{"pacts/a.json": pactOf("ci", one, two)},
			files{releaseYML: declares, "pacts/a.json": strings.Replace(pactOf("ci", two, `{"response": {"body": "1"}, "key": "9", "comments": {"x": 1}, "providerStates": [{"params": {"id": 1}, "name": "s1"}], "description": "a"}`),
				"{", `{"metadata": {"v": 2},`, 1)}, "NOTHING_CHANGED"},
		"interactions of one description": {changed("MODIFIED", "pacts/a.json"), files{"pacts/a.json": pactOf("ci", one, says("a", "2", "s1"))},
			files{"pacts/a.json": pactOf("ci", says("a", "3", "s1"), says("a", "2", "s1"), says("a", "4", "s1"))}, "CHANGED\nCHANGED app>ci pacts/a.json 2>3 +1-0~1"},
		"a renamed file": {[]githost.FileChange{{Path: "pacts/b.json", OldPath: ptr("pacts/a.json"), ChangeType: "RENAMED"}, {Path: "pacts/d.json", OldPath: ptr("pacts/c.json"), ChangeType: "RENAMED"},
			{Path: "pacts/f.json", OldPath: ptr("old/e.json"), ChangeType: "RENAMED"}, {Path: "pacts/h.json", OldPath: ptr("pacts/g.json"), ChangeType: "COPIED"}},
			files{"pacts/a.json": pactOf("ci", one), "pacts/c.json": pactOf("old", one)},
			files{"pacts/b.json": pactOf("ci", one), "pacts/d.json": pactOf("new", one), "pacts/f.json": pactOf("ci", one), "pacts/h.json": pactOf("ci", one)},
			"CHANGED\nREMOVED app>old pacts/c.json 1>0 +0-1~0 -1[s1]\nADDED app>new pacts/d.json 0>1 +1-0~0 +1[s1]\nADDED app>ci pacts/f.json 0>1 +1-0~0 +1[s1]\nADDED app>ci pacts/h.json 0>1 +1-0~0 +1[s1]"},
		"the declared states": {changed("MODIFIED", index), files{index: indexOf("a", "b")}, files{index: indexOf("c", "b", "d")}, "CHANGED +2[c d] -1[a]"},
		"golden masters that moved": {changed("MODIFIED", releaseYML), files{releaseYML: declares, index: indexOf("a")},
			files{releaseYML: "contracts:\n  golden-masters: { from: gm/, packages: [npm] }\n", "gm/index.json": indexOf("a", "b")}, "CHANGED +1[b]"},
		"files that are no contracts": {changed("MODIFIED", index, "pacts/a.json", "pacts/b.json", "pacts/c.json", "pacts/d.json", "pacts/e.json", "pacts/f.json", "pacts/g.json"),
			files{index: indexOf("a"), "pacts/a.json": pactOf("ci", one), "pacts/b.json": "[]", "pacts/c.json": pactOf("ci"), "pacts/d.json": pactOf("ci"), "pacts/e.json": pactOf("ci"), "pacts/f.json": pactOf("ci"), "pacts/g.json": pactOf("ci")},
			files{index: `{"states": "many"}`, "pacts/a.json": "<<<<<<<", "pacts/b.json": pactOf("ci"), "pacts/c.json": "{}", "pacts/d.json": pactOf("ci", `{"description": 5}`),
				"pacts/e.json": pactOf("ci", says("a", "1", "")), "pacts/f.json": pactOf("", one), "pacts/g.json": pactOf("ci", one)},
			"INCOMPLETE\nCHANGED app>ci pacts/g.json 0>1 +1-0~0 +1[s1]\n" + index + ":NOT_A_CONTRACT\npacts/a.json:NOT_JSON\npacts/b.json:NOT_A_CONTRACT\npacts/c.json:NOT_A_CONTRACT\npacts/d.json:NOT_A_CONTRACT\npacts/e.json:NOT_A_CONTRACT\npacts/f.json:NOT_A_CONTRACT"},
		"a pact that becomes a submodule": {[]githost.FileChange{{Path: "pacts/a.json", ChangeType: "TYPE_CHANGED", OldMode: ptr("100644"), NewMode: ptr("160000")}},
			files{"pacts/a.json": pactOf("ci", one)}, nil, "CHANGED\nREMOVED app>ci pacts/a.json 1>0 +0-1~0 -1[s1]"},
	} {
		t.Run(name, func(t *testing.T) {
			gh := &contracted{patched: patched{Githost: env.Deps.Requests.Githost, changes: githost.Changes{Files: c.changes, Total: len(c.changes)}}, before: c.before, after: c.after}
			s.Githost = gh
			got, err := s.ContractChanges(ctx, repo, v.QualifiedID)
			if err != nil || toldContracts(got) != c.want || *got.MergedSha != *v.MergedSha || *got.Base != gh.base || int(got.LeftOutTotal) != len(got.LeftOut) {
				t.Fatalf("%v\n%s\nwant\n%s", err, toldContracts(got), c.want)
			}
		})
	}
}

// What one read compares and names is bounded, and what is left out is named.
func TestTheContractChangesAreBounded(t *testing.T) {
	env, _, gh := setup(t)
	s, _ := withFaults(env)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	read := func(host *contracted) apigen.ReleaseRequestContractChangesDto {
		t.Helper()
		host.Githost, s.Githost = env.Deps.Requests.Githost, host
		got, err := s.ContractChanges(ctx, repo, v.ID)
		if err != nil || got.State != apigen.ContractChangesStateIncomplete {
			t.Fatalf("%v %s", err, toldContracts(got))
		}
		return got
	}
	// Of 250 pacts 100 are read, of the 150 others and the cut list 100 named.
	host := &contracted{after: map[string]string{}, patched: patched{delay: time.Millisecond}}
	for i := range 250 {
		p := fmt.Sprintf("pacts/%03d.json", i)
		host.changes.Files = append(host.changes.Files, changed("ADDED", p)...)
		host.after[p] = pactOf("ci", says("a", "1", "s"))
	}
	host.changes.Truncated, host.changes.Total = true, 9000
	// A page that brings no new path: the list stays cut.
	got := read(host)
	if len(got.Pacts) != 100 || len(got.LeftOut) != 100 || got.LeftOutTotal != 151 || got.LeftOut[0] != (apigen.ContractLeftOutDto{Path: nil, Reason: apigen.ContractLeftOutReasonChangesCut}) ||
		text(got.LeftOut[1].Path) != "pacts/100.json" || got.LeftOut[1].Reason != apigen.ContractLeftOutReasonTooManyFiles || host.top > 4 {
		t.Fatalf("%d pacts, %d of %d left out, %d at a time", len(got.Pacts), len(got.LeftOut), got.LeftOutTotal, host.top)
	}

	// Thousands of states, and names of any length.
	many := make([]string, 3000)
	for i := range many {
		many[i] = fmt.Sprintf("%04d ", i) + strings.Repeat("é", 400)
	}
	long := strings.Repeat("p", 5000)
	got = read(&contracted{after: map[string]string{index: indexOf(many...), "pacts/a.json": pactOf(long, says("a", "1", "s"))},
		patched: patched{changes: githost.Changes{Files: changed("ADDED", index, "pacts/a.json")}}})
	if own := got.ProviderStates; len(own.Added) != 1000 || own.AddedTotal != 3000 || len(own.Added[0]) > 310 || !strings.HasSuffix(own.Added[0], "é…") ||
		len(got.Pacts[0].Provider) > 310 || got.Pacts[0].ProviderStates.AddedTotal != 1 || len(got.Pacts[0].ProviderStates.Added) != 0 ||
		text(got.LeftOut[0].Path)+text(got.LeftOut[1].Path) != index+"pacts/a.json" || got.LeftOut[1].Reason != apigen.ContractLeftOutReasonTooManyStates {
		t.Fatalf("%d of %d states, left out %v", len(own.Added), own.AddedTotal, got.LeftOutTotal)
	}

	// What the githost does not answer as text, and what takes too long.
	t.Cleanup(func(old time.Duration) func() { return func() { requests.SetContractTime(old) } }(requests.SetContractTime(time.Second)))
	got = read(&contracted{after: map[string]string{"pacts/d.json": pactOf("ci")}, patched: patched{stuck: map[string]bool{"pacts/e.json": true},
		changes: githost.Changes{Files: changed("ADDED", "pacts/a.json", "pacts/b.json", "pacts/c.json", "pacts/d.json", "pacts/e.json")},
		errs:    map[string]error{"pacts/a.json": githost.ErrTooLarge, "pacts/b.json": githost.ErrBinary, "pacts/c.json": githost.ErrRefused}}})
	if want := "INCOMPLETE\nADDED app>ci pacts/d.json 0>0 +0-0~0\npacts/a.json:TOO_LARGE\npacts/b.json:NOT_JSON\npacts/c.json:NOT_A_CONTRACT\npacts/e.json:TIME"; toldContracts(got) != want {
		t.Fatalf("%s\nwant\n%s", toldContracts(got), want)
	}
}

// A githost that does not answer is an error, whichever read it fails, and
// never an empty answer; a commit it no longer holds is a state of its own.
func TestTheContractChangesWithoutTheGithost(t *testing.T) {
	env, _, gh := setup(t)
	s, _ := withFaults(env)
	v := open(t, s, branch(gh, "ticket/qits-1")).Request
	for _, at := range []string{"", releaseYML, index, "pacts/a.json"} {
		host := &contracted{patched: patched{Githost: env.Deps.Requests.Githost, errs: map[string]error{at: errDown},
			changes: githost.Changes{Files: changed("MODIFIED", index, "pacts/a.json")}}}
		pacts := map[string]string{index: indexOf(), "pacts/a.json": pactOf("ci")}
		host.before, host.after, s.Githost = pacts, pacts, host
		if _, err := s.ContractChanges(ctx, repo, v.ID); !errors.Is(err, requests.ErrGithost) {
			t.Errorf("%q: %v", at, err)
		}
	}
	host := &contracted{patched: patched{Githost: env.Deps.Requests.Githost, errs: map[string]error{"": githost.ErrNoSuchRev}, changes: githost.Changes{Files: changed("ADDED", "pacts/a.json")}}}
	s.Githost = host
	for range 2 {
		if got, err := s.ContractChanges(ctx, repo, v.ID); err != nil || toldContracts(got) != "COMMIT_GONE" || got.Base != nil || got.MergedSha == nil {
			t.Errorf("%v %s", err, toldContracts(got))
		}
		// The githost names a file it does not hold any more.
		host.errs = nil
	}
	if slices.Contains(host.asked, "before:pacts/a.json") {
		t.Errorf("an added file was read in the base: %v", host.asked)
	}
	if _, err := env.Deps.DB.Exec(ctx, `update release_request set merged_sha = null where id = $1`, v.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ContractChanges(ctx, repo, v.ID); err != nil || toldContracts(got) != "NOT_FOLDED" || got.MergedSha != nil {
		t.Errorf("%v %s", err, toldContracts(got))
	}
}
