package dsl

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strings"
)

// The dependency key. A dependency step runs again only when what it
// fetches may have changed: what the step does (StepDigest), or a file its
// key: globs match. qits-release cannot read the volume, so it asks the
// githost which files changed between the commit of the step's last good run
// in that worktree and the commit of this one (qits-3376), and the step runs
// again only when one of them matches a glob (KeyTouched). A second push
// with the same lockfiles fetches nothing.

// StepDigest changes when what the step does changes: its image, its user
// or its script.
func StepDigest(s PlanStep) string {
	sum := sha256.Sum256([]byte(s.Image + "\x00" + s.User + "\x00" + s.Script))
	return hex.EncodeToString(sum[:])
}

// KeyTouched says whether any of the changed paths (slash paths in the
// worktree) matches one of the key globs. A path under .git, node_modules
// or target never counts: those are never searched for lockfiles.
func KeyTouched(globs, changed []string) bool {
	for _, p := range changed {
		if skipped(p) {
			continue
		}
		for _, g := range globs {
			if MatchGlob(g, p) {
				return true
			}
		}
	}
	return false
}

// skippedDirs are never searched for lockfiles: git's own, installed
// packages, and build output.
var skippedDirs = map[string]bool{".git": true, "node_modules": true, "target": true}

func skipped(p string) bool {
	segments := strings.Split(p, "/")
	for _, s := range segments[:len(segments)-1] {
		if skippedDirs[s] {
			return true
		}
	}
	return false
}

// MatchGlob says whether a slash path matches a key glob: path.Match per
// segment, and ** for any number of segments, none included.
func MatchGlob(glob, p string) bool {
	return matchSegments(strings.Split(glob, "/"), strings.Split(p, "/"))
}

func matchSegments(g, p []string) bool {
	for len(g) > 0 {
		if g[0] == "**" {
			for i := 0; i <= len(p); i++ {
				if matchSegments(g[1:], p[i:]) {
					return true
				}
			}
			return false
		}
		if len(p) == 0 {
			return false
		}
		if ok, _ := path.Match(g[0], p[0]); !ok {
			return false
		}
		g, p = g[1:], p[1:]
	}
	return len(p) == 0
}
