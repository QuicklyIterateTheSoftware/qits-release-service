package parity

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// Command is the binary's command that runs the check in a step container.
const Command = "check-pact-parity"

// EnvCounterpart names the environment value that carries the counterpart
// this service read (Encode).
const EnvCounterpart = "QITS_PACT_COUNTERPART"

// The bounds of the files the step reads: release.yml, each pact, and all
// the pacts together, which are held in memory (qits-4252). A pact past
// one is a failure of the fold, as one that cannot be read whole is: the
// check cannot see its operations. On 2026-12-22
// qits-landing-app's are the largest: 16 of 3.4 MB, one of 0.9 MB (1.5 MB at
// qits-2465).
const (
	maxRelease = 1 << 20
	maxPact    = 8 << 20
	maxPacts   = 32 << 20
)

var (
	repositoryRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)
	commitRule     = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Main runs the check on the fold in the worktree QITS_WORKTREE names, for
// the repository QITS_CI_REPO_NAME at QITS_CI_SHA, against the counterpart
// in QITS_PACT_COUNTERPART. It answers 0 when parity holds, when nothing is
// to be checked, and when the two mirrors drift (told and reported, never
// refused: qits-3721); 1 when a file of the fold cannot be read or is
// larger than it reads, or its mirror declaration is one this service
// cannot check; 2 when the
// environment is wrong.
func Main(getenv func(string) string, stdout, stderr io.Writer) int {
	repository, sha := getenv("QITS_CI_REPO_NAME"), getenv("QITS_CI_SHA")
	if !repositoryRule.MatchString(repository) || !commitRule.MatchString(sha) {
		fmt.Fprintln(stderr, "qits-release: QITS_CI_REPO_NAME or QITS_CI_SHA is not what a step is told")
		return 2
	}
	root, code := tool.Worktree(getenv, stderr)
	if code != 0 {
		return code
	}
	defer root.Close()
	cannot := func(err error) int {
		fmt.Fprintln(stderr, "qits-release: the pact parity check cannot read the fold:", err)
		return 1
	}
	release, err := tool.ReadFile(root, ReleasePath, maxRelease)
	if err == nil && release == nil {
		err = errors.New(ReleasePath + " is not in the worktree")
	}
	if err != nil {
		return cannot(err)
	}
	c, err := ReadContracts(release)
	if err != nil {
		return cannot(err)
	}
	if c == nil || c.Mirror == nil {
		fmt.Fprintln(stdout, "qits-release: "+repository+" declares no contracts.mirror, so pact parity is not checked")
		return 0
	}
	counterpart, err := Decode(getenv(EnvCounterpart))
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the counterpart's pacts were not handed to this step:", err)
		return 2
	}
	if counterpart.Repository != c.Mirror.Repository {
		fmt.Fprintf(stderr, "qits-release: the counterpart handed to this step is %s, and the fold mirrors %s\n", counterpart.Repository, c.Mirror.Repository)
		return 2
	}
	// A pact past a limit is a failure of the fold, told in the report and
	// refused; the others are still read and checked.
	files, total := map[string][]byte{}, 0
	within, tooLarge := Contracts{Mirror: c.Mirror}, []string(nil)
	for _, provider := range c.Pacts {
		p := PactPath(repository, provider)
		if _, read := files[p]; read {
			continue
		}
		content, err := tool.ReadFile(root, p, maxPact)
		switch {
		case errors.Is(err, tool.ErrTooLarge):
			tooLarge = append(tooLarge, repository+"'s "+err.Error())
			continue
		case err != nil:
			return cannot(err)
		case total+len(content) > maxPacts:
			tooLarge = append(tooLarge, fmt.Sprintf("%s's %s (%d bytes) is not read: the pacts are larger together than this check reads (at most %d bytes)",
				repository, p, len(content), maxPacts))
			continue
		}
		files[p], total = content, total+len(content)
		within.Pacts = append(within.Pacts, provider)
	}
	gated := Read(repository, "the fold "+sha, &within, files)
	gated.Failures = append(tooLarge, gated.Failures...)
	// The report (qits-3721) is printed whatever the verdict: this
	// service stores it with the request.
	if r, ok := BuildReport(gated, counterpart); ok {
		for _, line := range r.Lines(tool.Bound(getenv)) {
			fmt.Fprintln(stdout, line)
		}
	}
	v := Check(gated, counterpart)
	if v.Refusal != "" {
		for i, line := range strings.Split(v.Refusal, "\n") {
			if i == 0 {
				line = "qits-release: this fold is refused: " + line
			}
			fmt.Fprintln(stderr, line)
		}
		return 1
	}
	if v.Drift != "" {
		// Drift is told, never refused (qits-3721): the parity report
		// above is what the release request shows.
		for i, line := range strings.Split(v.Drift, "\n") {
			if i == 0 {
				line = "qits-release: " + line
			}
			fmt.Fprintln(stdout, line)
		}
	} else {
		fmt.Fprintln(stdout, "qits-release: pact parity holds between "+repository+" and "+c.Mirror.Repository)
	}
	if v.Note != "" {
		fmt.Fprintln(stdout, "qits-release: "+v.Note)
	}
	return 0
}
