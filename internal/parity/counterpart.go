package parity

import (
	"context"
	"regexp"
	"strconv"
	"strings"
)

// Source is what the counterpart is read from: the githost, and this
// service's own open release requests. Every error is a read that could
// not be made; the step waits and it is asked again.
type Source interface {
	// File reads a file of a repository at rev; nil when it is not there.
	File(ctx context.Context, repoID, rev, path string) ([]byte, error)
	// Repository finds a repository of project by name; "" when none.
	Repository(ctx context.Context, project, name string) (string, error)
	// Tags are a repository's tag names.
	Tags(ctx context.Context, repoID string) ([]string, error)
	// OpenFolds are the folds of a repository's open release requests.
	OpenFolds(ctx context.Context, repoID string) ([]Fold, error)
}

// Fold is one open release request's fold: what a person calls the
// request, and its fold commit.
type Fold struct {
	Label string
	Sha   string
}

var (
	// versionRule is a release version: dot-separated numbers (CalVer).
	versionRule = regexp.MustCompile(`^[0-9]{1,9}(\.[0-9]{1,9}){0,4}$`)
	shaRule     = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// Counterpart reads gated's mirror.repository in project, as qits-ci's
// CiPactParityInputs does: its release.yml and pacts at its newest release
// (the highest version tag), and the pacts of its open release requests'
// folds. A counterpart with no release, no release.yml there or one that
// does not parse is Unavailable, which the check fails on. It answers nil
// when gated declares no mirror.
func Counterpart(ctx context.Context, src Source, project string, gated *Contracts) (*Side, error) {
	if gated == nil || gated.Mirror == nil {
		return nil, nil
	}
	b := gated.Mirror.Repository
	unavailable := func(why string) (*Side, error) { return &Side{Repository: b, Unavailable: why}, nil }
	repoID, err := src.Repository(ctx, project, b)
	if err != nil {
		return nil, err
	}
	if repoID == "" {
		return unavailable(b + " is no repository of this project, so its pacts cannot be read")
	}
	tags, err := src.Tags(ctx, repoID)
	if err != nil {
		return nil, err
	}
	version := Newest(tags)
	if version == "" {
		return unavailable(b + " has no release, so its pacts cannot be read")
	}
	tag, at := "refs/tags/"+version, "release "+version
	release, err := src.File(ctx, repoID, tag, ReleasePath)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return unavailable(b + " carries no " + ReleasePath + " at " + at + ", so it declares no pacts to compare")
	}
	theirs, err := ReadContracts(release)
	if err != nil {
		return unavailable(b + "'s " + ReleasePath + " at " + at + " does not parse: " + strings.TrimPrefix(err.Error(), ReleasePath+": "))
	}
	paths := PactPaths(b, theirs)
	files, err := read(ctx, src, repoID, tag, paths)
	if err != nil {
		return nil, err
	}
	side := Read(b, at, theirs, files)
	side.Offered = map[string][]string{}
	for p, ops := range side.Made {
		side.Offered[p] = ops
	}
	folds, err := src.OpenFolds(ctx, repoID)
	if err != nil {
		return nil, err
	}
	for _, f := range folds {
		if !shaRule.MatchString(f.Sha) {
			continue
		}
		own, err := src.File(ctx, repoID, f.Sha, ReleasePath)
		if err != nil {
			return nil, err
		}
		// A fold's own release.yml adds the pacts it declares; one that is
		// missing or does not parse adds nothing (an open fold is
		// evidence, never a reason to refuse).
		declared, _ := ReadContracts(own)
		got, err := read(ctx, src, repoID, f.Sha, union(PactPaths(b, declared), paths))
		if err != nil {
			return nil, err
		}
		for path, content := range got {
			if content == nil {
				continue
			}
			if p := ReadPact(path, content); p.Provider != "" {
				side.Offered[p.Provider] = union(side.Offered[p.Provider], p.Operations)
			}
		}
		side.Folds = append(side.Folds, f.Label)
	}
	return &side, nil
}

// read reads each path at rev.
func read(ctx context.Context, src Source, repoID, rev string, paths []string) (map[string][]byte, error) {
	files := map[string][]byte{}
	for _, p := range paths {
		b, err := src.File(ctx, repoID, rev, p)
		if err != nil {
			return nil, err
		}
		files[p] = b
	}
	return files, nil
}

// Newest is the highest release version among tags, "" for none.
func Newest(tags []string) string {
	best := ""
	for _, t := range tags {
		if versionRule.MatchString(t) && (best == "" || less(best, t)) {
			best = t
		}
	}
	return best
}

// less compares two versions number by number.
func less(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(x) && i < len(y); i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m < n
		}
	}
	return len(x) < len(y)
}
