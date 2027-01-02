// Package release decides what a release makes of a fold (feature
// qits-3379): its version and tag, the manifest edits of the release
// commit, and the artifacts it would publish. Everything here reads the
// fold through the githost and decides in Go; nothing here writes.
package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/githost"
	"qits.wohlben.eu/qits-release-service/internal/parity"

	"qits.wohlben.eu/qits-release-service/internal/strict"
)

// Githost is what a plan reads. *githost.Client is one.
type Githost interface {
	Tree(ctx context.Context, repoID, rev string) ([]string, error)
	File(ctx context.Context, repoID, rev, path string) (string, error)
	Tags(ctx context.Context, repoID string) ([]string, error)
	Changes(ctx context.Context, repoID, commit, base string) (githost.Changes, error)
}

// Plan is what releasing a fold would do. The API shows it on the request,
// so the shadow run's comparison reads it.
type Plan struct {
	Version   string `json:"version"`
	Tag       string `json:"tag"`
	GoVersion string `json:"goVersion"`
	// Message is the release commit's and the tag's message.
	Message string `json:"message"`
	// Edits are the files the release commit changes. Their content is
	// computed again from the fold when the commit is written.
	Edits []Edit `json:"edits"`
	// Artifacts are the artifacts release.yml declares, and whether the
	// release would publish each.
	Artifacts []Artifact `json:"artifacts"`
	// Contracts says whether release.yml declares contracts:, whose packages
	// the publish phase finds in the release's tree. A repository may declare
	// nothing else (qits-4840).
	Contracts bool `json:"contracts,omitempty"`
	// LastRelease is the repository's newest release tag, "" for none.
	LastRelease string `json:"lastRelease"`

	content map[string][]byte
}

// Edit is one file of the release commit.
type Edit struct {
	Path   string `json:"path"`
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// Artifact is one artifact of release.yml.
type Artifact struct {
	Type string `json:"type"`
	Name string `json:"name"`
	Path string `json:"path"`
	// Publish is release.yml's publish: (always, or if-changed).
	Publish string `json:"publish"`
	// WouldPublish says whether the release would publish it: an image
	// always, an if-changed package only when a file under its path changed
	// since the last release. The publish step decides again by content
	// hash, as qits-ci's CLI does; this is what the fold's paths say.
	WouldPublish bool   `json:"wouldPublish"`
	Why          string `json:"why"`
}

// ReleaseNotesDir is the repository directory holding versioned release notes
// and dynamic reports committed with each release (qits-6230).
const ReleaseNotesDir = "docs/release-notes"

// CommitFilesPath is the nonce-authenticated endpoint serving generated
// release-commit files to the release commit step (qits-6230).
const CommitFilesPath = "/release/api/release-commit-files"

// ReleaseNotesPrefix is the directory prefix for version's generated release
// notes and reports: "docs/release-notes/<version>/".
func ReleaseNotesPrefix(version string) string {
	return ReleaseNotesDir + "/" + version + "/"
}

// IsReleaseNotesPath reports whether p lies under docs/release-notes/.
func IsReleaseNotesPath(p string) bool {
	return strings.HasPrefix(p, ReleaseNotesDir+"/")
}

// IsReleaseNotesFile reports whether p is a clean relative file strictly under
// docs/release-notes/<version>/ with no traversal.
func IsReleaseNotesFile(version, p string) bool {
	if version == "" {
		return false
	}
	prefix := ReleaseNotesPrefix(version)
	if !strings.HasPrefix(p, prefix) || len(p) <= len(prefix) {
		return false
	}
	if path.Clean(p) != p || strings.Contains(p, "..") {
		return false
	}
	rel := strings.TrimPrefix(p, prefix)
	return !strings.HasPrefix(rel, "/") && !strings.HasSuffix(rel, "/") && rel != "." && rel != ".."
}

// Content is the release commit's files and their new content.
func (p Plan) Content() map[string]string {
	out := map[string]string{}
	for k, v := range p.content {
		out[k] = string(v)
	}
	return out
}

// WithFiles returns a copy of p with extra files merged into its content and
// Edits recomputed in sorted path order.
func (p Plan) WithFiles(extra map[string][]byte) Plan {
	merged := make(map[string][]byte, len(p.content)+len(extra))
	for k, v := range p.content {
		merged[k] = v
	}
	for k, v := range extra {
		merged[k] = v
	}
	p.content = merged
	p.Edits = Edits(merged)
	return p
}

// Input is what a plan is made for.
type Input struct {
	RepoID string
	// RepoName names the repository in a refusal; "" for its id.
	RepoName    string
	QualifiedID string
	FoldSha     string
	// At stamps the version.
	At time.Time
}

// ErrRead wraps a githost read that failed: the plan is made again later.
var ErrRead = errors.New("the githost could not be read")

// Make plans the release of in.FoldSha. ErrManifest: the fold's manifests
// cannot be stamped, which trying again does not change. ErrRead: the
// githost did not answer.
func Make(ctx context.Context, gh Githost, in Input) (Plan, error) {
	p := Plan{Version: Stamp(in.At)}
	p.Tag = p.Version
	p.GoVersion, _ = GoVersion(p.Version)
	p.Message = Message(p.Version, in.QualifiedID)
	paths, err := gh.Tree(ctx, in.RepoID, in.FoldSha)
	if err != nil {
		return p, fmt.Errorf("%w: the fold's tree: %v", ErrRead, err)
	}
	read := func(file string) ([]byte, error) {
		s, err := gh.File(ctx, in.RepoID, in.FoldSha, file)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrRead, file, err)
		}
		return []byte(s), nil
	}
	if p.content, err = Bump(paths, read, p.Version); err != nil {
		return p, err
	}
	p.Edits = Edits(p.content)
	tags, err := gh.Tags(ctx, in.RepoID)
	if err != nil {
		return p, fmt.Errorf("%w: the tags: %v", ErrRead, err)
	}
	p.LastRelease = parity.Newest(tags)
	p.Artifacts, p.Contracts, err = artifacts(ctx, gh, in, p.LastRelease, slices.Contains(paths, ".config/qits/release.yml"), read)
	return p, err
}

// Author is the release commit's author and committer, and the tag's.
var Author = githost.Author{Name: "qits-release", Email: "qits-release@qits.internal"}

// Message is the release commit's and the tag's message.
func Message(version, qualifiedID string) string {
	return "release(" + version + "): release request " + qualifiedID
}

// Edits are the release commit's files as a plan keeps them: each path's
// size and SHA-256, by path.
func Edits(content map[string][]byte) []Edit {
	out := []Edit{}
	for p, c := range content {
		sum := sha256.Sum256(c)
		out = append(out, Edit{Path: p, Bytes: len(c), SHA256: hex.EncodeToString(sum[:])})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// artifacts reads release.yml's artifacts: and says which would publish, and
// whether it declares contracts:.
func artifacts(ctx context.Context, gh Githost, in Input, last string, declared bool, read func(string) ([]byte, error)) ([]Artifact, bool, error) {
	out := []Artifact{}
	if !declared {
		return out, false, nil
	}
	raw, err := read(".config/qits/release.yml")
	if err != nil {
		return nil, false, err
	}
	var file struct {
		Artifacts []map[string]any `yaml:"artifacts"`
		Contracts map[string]any   `yaml:"contracts"`
	}
	if err := strict.YAML(raw); err != nil {
		return nil, false, fmt.Errorf("%w: .config/qits/release.yml: %v", ErrManifest, err)
	}
	if err := yaml.Unmarshal(raw, &file); err != nil {
		return nil, false, fmt.Errorf("%w: .config/qits/release.yml: it is not YAML: %v", ErrManifest, err)
	}
	// A docker artifact's build: map that is wrong is refused before a tag
	// is cut (qits-3883).
	if _, err := dsl.ReadImages(raw); err != nil {
		return nil, false, fmt.Errorf("%w: %v", ErrManifest, err)
	}
	var changed []string
	changedKnown := false
	if last != "" {
		c, err := gh.Changes(ctx, in.RepoID, in.FoldSha, "refs/tags/"+last)
		if err != nil {
			return nil, false, fmt.Errorf("%w: the changes since %s: %v", ErrRead, last, err)
		}
		changedKnown = !c.Truncated
		for _, f := range c.Files {
			changed = append(changed, f.Path)
			if f.OldPath != nil {
				changed = append(changed, *f.OldPath)
			}
		}
	}
	for _, entry := range file.Artifacts {
		a := Artifact{Type: str(entry["type"]), Name: str(entry["name"]), Path: str(entry["path"]), Publish: str(entry["publish"])}
		if a.Path == "" {
			a.Path = "."
		}
		if a.Publish == "" {
			a.Publish = "always"
		}
		if sbom := str(entry["sbom"]); a.Type == "daemon" && sbom != "" {
			// The daemon SBOM export writes <dir>/sbom.json where the
			// declaration says; a path it cannot write is refused before
			// a tag is cut, not found missing at staging (qits-3879).
			if _, err := dsl.DaemonSbomDir(sbom); err != nil {
				repo := in.RepoName
				if repo == "" {
					repo = in.RepoID
				}
				return nil, false, fmt.Errorf("%w: .config/qits/release.yml: repository %s: daemon %s declares sbom: %q, which the daemon SBOM export cannot write: %v",
					ErrManifest, repo, a.Name, sbom, err)
			}
		}
		switch {
		case a.Type == "docker" || a.Type == "daemon":
			a.WouldPublish, a.Why = true, "an image is published with every release"
		case a.Publish != "if-changed":
			a.WouldPublish, a.Why = true, "release.yml publishes it with every release"
		case last == "":
			a.WouldPublish, a.Why = true, "the repository has no release yet"
		case !changedKnown:
			a.WouldPublish, a.Why = true, "the changes since "+last+" are too many to list"
		default:
			n := under(changed, a.Path)
			a.WouldPublish = n > 0
			a.Why = fmt.Sprintf("%d changed file(s) under %s since %s", n, a.Path, last)
		}
		out = append(out, a)
	}
	return out, len(file.Contracts) > 0, nil
}

// under counts the paths inside dir.
func under(paths []string, dir string) int {
	dir = path.Clean(dir)
	n := 0
	for _, p := range paths {
		if dir == "." || p == dir || strings.HasPrefix(p, dir+"/") {
			n++
		}
	}
	return n
}

func str(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}
