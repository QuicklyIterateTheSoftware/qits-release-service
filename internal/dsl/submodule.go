package dsl

import (
	"fmt"
	"strings"
)

// SubmoduleStepPrefix starts the name of every submodule step: "submodule
// <path>".
const SubmoduleStepPrefix = "submodule "

// The bounds of a plan's submodules: how deep they nest and how many
// there are in all.
const (
	MaxSubmoduleDepth = 3
	MaxSubmodules     = 20
)

// SubmoduleStep is the platform's checkout step for one submodule
// (qits-3376): it puts the repository repo of the worktree's project at
// the commit sha into the worktree at path. repoID is that repository's
// githost id: the step's token is bound to it, so the step reads that one
// repository and no other. The path, the name and the commit are part of
// the script, so the step's digest covers them. A value the step cannot
// take safely gives a step that fails and says why.
func SubmoduleStep(path, repo, repoID, sha string) PlanStep {
	if why := submoduleRefused(path, repo, sha); why != "" {
		return SubmoduleRefusal(path, why)
	}
	header := "# The submodule this step checks out, as qits-release read it from the githost.\n" +
		"qits_sub_path=" + shellQuote(path) + "\n" +
		"qits_sub_repo=" + shellQuote(repo) + "\n" +
		"qits_sub_sha=" + shellQuote(sha) + "\n"
	s := platformStep(Checkout, SubmoduleStepPrefix+path, header+platformScript("submodule.sh"), checkoutTimeout)
	s.ScriptFile = "platform/submodule.sh"
	s.Repository = repoID
	return s
}

// SubmoduleRefusal is a submodule step that fails with why: a submodule
// the platform cannot check out. It gets no token.
func SubmoduleRefusal(path, why string) PlanStep {
	name := SubmoduleStepPrefix + path
	if submodulePath(path) != "" {
		name = SubmoduleStepPrefix + "(refused)"
	}
	return platformStep(Checkout, name, "echo "+shellQuote("qits-release: "+why)+" >&2\nexit 1\n", checkTimeout)
}

// submoduleRefused says why a submodule's values are not taken; "" when
// they are.
func submoduleRefused(path, repo, sha string) string {
	if why := submodulePath(path); why != "" {
		return why
	}
	if repo == "" || len(repo) > 100 || strings.HasPrefix(repo, ".") || strings.Trim(repo, safeNameChars) != "" {
		return fmt.Sprintf("the submodule at %s names a repository this step does not take: %q", path, repo)
	}
	if len(sha) != 40 || strings.Trim(sha, "0123456789abcdef") != "" {
		return fmt.Sprintf("the submodule at %s is pinned to %q, which is no commit id", path, sha)
	}
	return ""
}

const safeNameChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-"

// submodulePath says why a submodule path is not taken: it must be
// relative, inside the worktree, and plain text.
func submodulePath(path string) string {
	if path == "" || len(path) > 255 || strings.Trim(path, safeNameChars+"/") != "" {
		return fmt.Sprintf("the submodule path %q holds characters this step does not take", path)
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." || strings.EqualFold(part, ".git") {
			return fmt.Sprintf("the submodule path %q does not name a directory inside the worktree", path)
		}
	}
	return ""
}

// IsSubmoduleStep says whether s is a submodule step.
func IsSubmoduleStep(s PlanStep) bool {
	return s.Phase == Checkout && s.Owner == OwnerPlatform && strings.HasPrefix(s.Name, SubmoduleStepPrefix)
}

// WithSubmodules puts steps into the plan's checkout phase, right after
// the platform's checkout: the submodules are there before any other
// checkout step and the origin checks read them.
func WithSubmodules(p Plan, steps []PlanStep) Plan {
	if len(steps) == 0 {
		return p
	}
	out := p
	out.Phases = make([]PlanPhase, len(p.Phases))
	for i, ph := range p.Phases {
		out.Phases[i] = ph
		if ph.Phase != Checkout {
			continue
		}
		at := 0
		for j, s := range ph.Steps {
			if s.Owner == OwnerPlatform && s.Name == CheckoutStepName {
				at = j + 1
				break
			}
		}
		merged := make([]PlanStep, 0, len(ph.Steps)+len(steps))
		merged = append(merged, ph.Steps[:at]...)
		merged = append(merged, steps...)
		merged = append(merged, ph.Steps[at:]...)
		out.Phases[i].Steps = merged
	}
	return out
}
