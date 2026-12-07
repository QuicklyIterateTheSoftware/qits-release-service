package dsl

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// The dependency key. A dependency step runs again only when its key
// changes, so a second push with the same lockfiles fetches nothing.
//
// The key is the SHA-256 of:
//
//	qits-release dependency key v1
//	step <SHA-256 of the step's image, user and script>
//	file <path> <SHA-256 of its content>     (one line per matched file, sorted by path)
//
// The files are those of the step's key: globs, matched against every file
// of the worktree outside .git, node_modules and target. A step whose
// globs match nothing still has a key; it changes when a matching file
// appears.

// skippedDirs are never searched for lockfiles: git's own, installed
// packages, and build output.
var skippedDirs = map[string]bool{".git": true, "node_modules": true, "target": true}

// LockFiles lists the files of fsys (a worktree) that match any of globs,
// sorted.
func LockFiles(fsys fs.FS, globs []string) ([]string, error) {
	var files []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != "." && skippedDirs[d.Name()] {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		for _, g := range globs {
			if MatchGlob(g, p) {
				files = append(files, p)
				break
			}
		}
		return nil
	})
	sort.Strings(files)
	return files, err
}

// DependencyKey is the key of one dependency step in one worktree.
func DependencyKey(fsys fs.FS, step PlanStep) (string, error) {
	files, err := LockFiles(fsys, step.Key)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	h.Write([]byte("qits-release dependency key v1\n"))
	h.Write([]byte("step " + stepDigest(step) + "\n"))
	for _, f := range files {
		b, err := fs.ReadFile(fsys, f)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(b)
		h.Write([]byte("file " + f + " " + hex.EncodeToString(sum[:]) + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// stepDigest changes when what the step does changes.
func stepDigest(s PlanStep) string {
	sum := sha256.Sum256([]byte(s.Image + "\x00" + s.User + "\x00" + s.Script))
	return hex.EncodeToString(sum[:])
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
