// Package publish is the publish phase of a release (feature qits-3379):
// what the release ships, the files that ship it, and the check and the
// upload of those files.
//
// It is split by what it trusts. The service decides the manifest from the
// tag's release.yml and tree, read from the githost (Declare): never from
// the volume. Steps on the volume that run the repository's code build the
// packages and get no token; the platform's stage step (StageMain, no
// token) writes the release's files into /workspace/state/release/<version>.
// The platform's publish step (PublishMain) then runs the check (CheckMain)
// as a child with a cleared environment, which reads those files as data,
// holds each to the manifest, and copies them into the container's own
// /tmp. Only then does the step use its token, and only on those copies.
package publish

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"qits.wohlben.eu/qits-release-service/internal/strict"
)

// The artifact types this phase publishes.
const (
	TypeMaven = "maven"
	TypeNpm   = "npm"
	TypeGo    = "go"
)

// Manifest is what a release publishes, as the service decided it from the
// tag. A step reads it from EnvManifest; nothing in it comes from the
// volume.
type Manifest struct {
	Version   string     `json:"version"`
	GoVersion string     `json:"goVersion"`
	Artifacts []Artifact `json:"artifacts"`
}

// Artifact is one package of the release.
type Artifact struct {
	// ID names the artifact's files in the release directory (a1, a2, …).
	ID   string `json:"id"`
	Type string `json:"type"`
	// Name is release.yml's name: Maven's groupId:artifactId, the npm
	// package, or the Go module below qits.<domain>/.
	Name string `json:"name"`
	// Module is a Go artifact's module path.
	Module string `json:"module,omitempty"`
	// Path is the package's directory in the worktree.
	Path string `json:"path"`
	// Sbom is the SBOM file in the worktree, "" for none.
	Sbom      string `json:"sbom,omitempty"`
	IfChanged bool   `json:"ifChanged"`
	// Files are a Go module's files at the tag, relative to Path: what the
	// module zip holds, exactly.
	Files []string `json:"files,omitempty"`
	// Tag are the SHA-256 digests of the files the tag holds, relative to
	// Path, read by the service from the githost: every file of a Go
	// module, and a Maven module's pom.xml. The check holds the staged
	// files to them, so their content is the tag's.
	Tag map[string]string `json:"tag,omitempty"`
}

// Blocked is a declared artifact this phase does not publish, and why.
type Blocked struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// The step environment the manifest travels in.
const (
	EnvManifest = "QITS_PUBLISH_MANIFEST"
	// MaxManifest bounds it: a bigger one is refused before the step.
	MaxManifest = 96 << 10
)

// FilesOf are the release directory's files of a, in order.
func FilesOf(a Artifact) []string {
	var out []string
	switch a.Type {
	case TypeMaven:
		out = []string{a.ID + ".jar", a.ID + ".pom"}
	case TypeNpm:
		out = []string{a.ID + ".tgz"}
	case TypeGo:
		out = []string{a.ID + ".zip", a.ID + ".mod", a.ID + ".info"}
	}
	if a.Sbom != "" {
		out = append(out, a.ID+".sbom.json")
	}
	return out
}

// ReleaseDir is the release's directory on the volume.
func ReleaseDir(version string) string { return "/workspace/state/release/" + version }

var (
	versionRule = regexp.MustCompile(`^[0-9]{4}\.[0-9]{1,4}\.[0-9]{1,6}$`)
	goVerRule   = regexp.MustCompile(`^v0\.[0-9]{8}\.[0-9]{1,6}$`)
	idRule      = regexp.MustCompile(`^a[0-9]{1,4}$`)
	pathRule    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]*$`)
	mavenRule   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*:[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	npmRule     = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)
	goNameRule  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*)*$`)
	domainRule  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*[a-z0-9]$`)
)

// cleanPath says whether p is a clean path inside the worktree ("." is
// the worktree itself).
func cleanPath(p string) bool {
	return p == "." || pathRule.MatchString(p) && path.Clean(p) == p && !slices.Contains(strings.Split(p, "/"), "..")
}

// Declare decides the manifest of a release from the tag's release.yml and
// tree (every file path at the tag). The images and docs sites release.yml
// declares, and the entries this phase cannot publish, are blocked with
// the reason; an entry that is wrong refuses the release (error).
func Declare(releaseYML []byte, tree []string, version, goVersion, domain string) (Manifest, []Blocked, error) {
	m := Manifest{Version: version, GoVersion: goVersion, Artifacts: []Artifact{}}
	if !versionRule.MatchString(version) || !goVerRule.MatchString(goVersion) || !domainRule.MatchString(domain) {
		return m, nil, fmt.Errorf("the release %q (%q) of %q cannot name its packages", version, goVersion, domain)
	}
	var file struct {
		Artifacts []map[string]any `yaml:"artifacts"`
		Contracts map[string]any   `yaml:"contracts"`
	}
	if err := strict.YAML(releaseYML); err != nil {
		return m, nil, fmt.Errorf(".config/qits/release.yml at the tag is refused: %v", err)
	}
	if err := yaml.Unmarshal(releaseYML, &file); err != nil {
		return m, nil, fmt.Errorf(".config/qits/release.yml at the tag is not YAML: %v", err)
	}
	var blocked []Blocked
	// Contracts (golden masters, pacts) are published by qits-artifacts'
	// contract APIs, which this service does not call yet: a release that
	// declares them waits rather than releases without them.
	for _, kind := range slices.Sorted(maps.Keys(file.Contracts)) {
		blocked = append(blocked, Blocked{"contracts", kind, ContractsBlocked})
	}
	for i, e := range file.Artifacts {
		a := Artifact{ID: fmt.Sprintf("a%d", i+1), Type: text(e["type"]), Name: text(e["name"]), Path: text(e["path"]), Sbom: text(e["sbom"])}
		if a.Path == "" {
			a.Path = "."
		}
		switch a.Type {
		case "docker", "daemon":
			blocked = append(blocked, Blocked{a.Type, a.Name, ImageBlocked})
			continue
		case TypeMaven, TypeNpm, TypeGo:
		default:
			blocked = append(blocked, Blocked{a.Type, a.Name, "qits-release does not publish a " + strconvQuote(a.Type) + " artifact yet"})
			continue
		}
		if e["link"] != nil || e["include"] != nil {
			blocked = append(blocked, Blocked{a.Type, a.Name, "link: and include: (bundled reactor siblings) are not published by qits-release yet"})
			continue
		}
		switch publish := text(e["publish"]); publish {
		case "", "if-changed":
			a.IfChanged = true
		case "always":
		default:
			return m, nil, fmt.Errorf("release.yml's %s artifact %s says publish: %q; write if-changed or always", a.Type, a.Name, publish)
		}
		if !cleanPath(a.Path) || a.Sbom != "" && (a.Sbom == "." || !cleanPath(a.Sbom)) {
			return m, nil, fmt.Errorf("release.yml's %s artifact %s names a path outside its tree: %q, %q", a.Type, a.Name, a.Path, a.Sbom)
		}
		if a.Sbom != "" && !strings.HasSuffix(a.Sbom, ".json") {
			return m, nil, fmt.Errorf("release.yml's %s artifact %s names an SBOM that is no JSON file: %q", a.Type, a.Name, a.Sbom)
		}
		var ok bool
		switch a.Type {
		case TypeMaven:
			ok = mavenRule.MatchString(a.Name)
		case TypeNpm:
			ok = npmRule.MatchString(a.Name)
		case TypeGo:
			ok = goNameRule.MatchString(a.Name)
			a.Module = "qits." + domain + "/" + a.Name
		}
		if !ok {
			return m, nil, fmt.Errorf("release.yml's %s artifact name %q is not a coordinate", a.Type, a.Name)
		}
		if a.Type == TypeGo {
			a.Files = moduleFiles(tree, a.Path)
			if !slices.Contains(a.Files, "go.mod") {
				return m, nil, fmt.Errorf("release.yml's go artifact %s names %s, which holds no go.mod at the tag", a.Name, a.Path)
			}
		}
		m.Artifacts = append(m.Artifacts, a)
	}
	raw, _ := json.Marshal(m)
	if len(raw) > MaxManifest {
		return m, nil, fmt.Errorf("the release's manifest is %d bytes, more than a step is told (%d)", len(raw), MaxManifest)
	}
	return m, blocked, nil
}

var digestRule = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Bind records the tag's digests in m: read gives a file of the release
// commit, by its path in the repository. A file the tag does not hold is
// an error.
func Bind(m *Manifest, read func(path string) ([]byte, error)) error {
	for i := range m.Artifacts {
		a := &m.Artifacts[i]
		var paths []string
		switch a.Type {
		case TypeGo:
			paths = a.Files
		case TypeMaven:
			paths = []string{"pom.xml"}
		}
		if len(paths) == 0 {
			continue
		}
		a.Tag = map[string]string{}
		for _, f := range paths {
			b, err := read(path.Join(a.Path, f))
			if err != nil {
				return err
			}
			if b == nil {
				return fmt.Errorf("the tag holds no %s", path.Join(a.Path, f))
			}
			sum := sha256.Sum256(b)
			a.Tag[f] = hex.EncodeToString(sum[:])
		}
	}
	return nil
}

// ContractsBlocked is why a release that declares contracts waits.
const ContractsBlocked = "qits-release does not publish contracts (golden masters, pacts) yet; the Java flow still does"

// ImageBlocked is why an image is not published (docs/release-dsl.md,
// "Image builds").
const ImageBlocked = "an image is built by the platform's build lease, which qits-system and the runner do not offer yet (docs/release-dsl.md, \"Image builds\")"

func strconvQuote(s string) string { b, _ := json.Marshal(s); return string(b) }

func text(v any) string {
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// moduleFiles are the files of the Go module at dir, relative to it: the
// tracked files below it (the CLI's git ls-files), less a vendored
// package's, a VCS directory's and a nested module's (the CLI's omitted).
func moduleFiles(tree []string, dir string) []string {
	prefix := ""
	if dir != "." {
		prefix = dir + "/"
	}
	var rel []string
	for _, p := range tree {
		if strings.HasPrefix(p, prefix) {
			rel = append(rel, p[len(prefix):])
		}
	}
	nested := map[string]bool{}
	for _, p := range rel {
		if d, ok := strings.CutSuffix(p, "/go.mod"); ok {
			nested[d] = true
		}
	}
	out := []string{}
	for _, p := range rel {
		if vendored(p) || omitted(p, nested) {
			continue
		}
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}

func vendored(name string) bool {
	var rest string
	switch {
	case strings.HasPrefix(name, "vendor/"):
		rest = name[len("vendor/"):]
	case strings.Contains(name, "/vendor/"):
		rest = name[strings.Index(name, "/vendor/")+len("/vendor/"):]
	default:
		return false
	}
	return strings.Contains(rest, "/")
}

func omitted(p string, nested map[string]bool) bool {
	parts := strings.Split(p, "/")
	for i := range len(parts) - 1 {
		if slices.Contains([]string{".git", ".hg", ".svn", ".bzr"}, parts[i]) || nested[strings.Join(parts[:i+1], "/")] {
			return true
		}
	}
	return false
}

// ParseManifest reads a manifest from a step's environment and checks it
// again: a step trusts no value it was not checked for.
func ParseManifest(raw string) (Manifest, error) {
	var m Manifest
	if len(raw) > MaxManifest {
		return m, errors.New("the manifest is larger than a step is told")
	}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return m, fmt.Errorf("the manifest is not JSON: %v", err)
	}
	if !versionRule.MatchString(m.Version) || !goVerRule.MatchString(m.GoVersion) {
		return m, errors.New("the manifest names no release version")
	}
	ids := map[string]bool{}
	for _, a := range m.Artifacts {
		ok := idRule.MatchString(a.ID) && !ids[a.ID] && cleanPath(a.Path) && (a.Sbom == "" || cleanPath(a.Sbom))
		ids[a.ID] = true
		switch a.Type {
		case TypeMaven:
			ok = ok && mavenRule.MatchString(a.Name) && digestRule.MatchString(a.Tag["pom.xml"]) && len(a.Tag) == 1
		case TypeNpm:
			ok = ok && npmRule.MatchString(a.Name) && len(a.Tag) == 0
		case TypeGo:
			ok = ok && goNameRule.MatchString(a.Name) && strings.HasSuffix(a.Module, "/"+a.Name) && len(a.Files) > 0
			for _, f := range a.Files {
				ok = ok && f != "." && cleanPath(f) && digestRule.MatchString(a.Tag[f])
			}
			ok = ok && len(a.Tag) == len(a.Files)
		default:
			ok = false
		}
		if !ok {
			return m, fmt.Errorf("the manifest's artifact %q is not one a step takes", a.ID)
		}
	}
	return m, nil
}
