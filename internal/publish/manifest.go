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
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/strict"
)

// The artifact types this phase publishes.
const (
	TypeMaven  = "maven"
	TypeNpm    = "npm"
	TypeGo     = "go"
	TypeDaemon = "daemon"
	TypeDocs   = "docs"
	// TypeApk is a signed Android APK (epic qits-2397): release.yml's
	// {type: apk, name, path}, path the APK file in the release worktree.
	TypeApk = "apk"
)

// Docs kinds staged by the platform.
const (
	DocsKindOpenAPI = "openapi"
	DocsKindDir     = "dir"
)

// Manifest is what a release publishes, as the service decided it from the
// tag. A step reads it from EnvManifest; nothing in it comes from the
// volume.
type Manifest struct {
	Version    string `json:"version"`
	GoVersion  string `json:"goVersion"`
	CommitSha  string `json:"commitSha,omitempty"`
	Repository string `json:"repository,omitempty"`
	// ProjectSlug is the slug of the repository's project (qits-5116): a
	// repository name is unique within its project only, so a docs site
	// names both. "" when the request holds none; never the project's id. A
	// publish step from before qits-5116 ignores it.
	ProjectSlug  string            `json:"projectSlug,omitempty"`
	Artifacts    []Artifact        `json:"artifacts"`
	ContractDocs *ContractDocsSpec `json:"contractDocs,omitempty"`
	// Images are the release's docker images with the SBOM the publish step
	// submits for each (qits-3934): the service built them from the tag's
	// Dockerfiles. The images themselves are pushed by the build lease.
	Images []ImageSbom `json:"images,omitempty"`
	// EarlierImages are the SBOMs of those images at the repository's
	// earlier released versions (qits-3949), told the publish step only:
	// it submits each one the store holds none for. A publish step from
	// before qits-3949 ignores them.
	EarlierImages []EarlierImageSbom `json:"earlierImages,omitempty"`
	// Tags are the repository's release tags as the githost lists them, told
	// the publish step only: an if-changed package is unchanged only since a
	// version whose tag is among them (qits-4831). They hold this release's
	// own tag, cut before anything is published, so none means the step was
	// not told. A publish step from before qits-4831 ignores them.
	Tags []string `json:"tags,omitempty"`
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
	// DocsKind is "openapi" or "dir" for TypeDocs artifacts.
	DocsKind string `json:"docsKind,omitempty"`
	// ContractKind ("golden-masters" or "pacts"), ContractApp, ContractProvider,
	// and NoMainTag describe contract packages derived from release.yml's
	// contracts: section (qits-3379).
	ContractKind     string `json:"contractKind,omitempty"`
	ContractApp      string `json:"contractApp,omitempty"`
	ContractProvider string `json:"contractProvider,omitempty"`
	NoMainTag        bool   `json:"noMainTag,omitempty"`
	// Maven link: and include: fields (qits-3379).
	Link      []string `json:"link,omitempty"`
	Include   []string `json:"include,omitempty"`
	LinkGroup string   `json:"linkGroup,omitempty"`
	// Files are a Go module's files at the tag, relative to Path: what the
	// module zip holds, exactly.
	Files []string `json:"files,omitempty"`
	// Tag are the SHA-256 digests of the files the tag holds, relative to
	// Path, read by the service from the githost: every file of a Go
	// module, and a Maven module's pom.xml. The check holds the staged
	// files to them, so their content is the tag's.
	Tag map[string]string `json:"tag,omitempty"`
	// Pom is a Maven module's published pom, as Bind made it from the tag
	// and the BOMs it imports (qits-3888): the stage step writes these
	// bytes, since it reads no Maven repository itself. Tag["pom.xml"] is
	// their digest.
	Pom []byte `json:"pom,omitempty"`
	// Packaging is a Maven artifact's packaging when it is no jar:
	// PackagingAar for an android-library's gomobile .aar (qits-4185) or a
	// kotlin-android-library's Gradle .aar (qits-6157). Its file is
	// <path>/target/<artifactId>-<version>.aar.
	Packaging string `json:"packaging,omitempty"`
	// GradlePom is true for a kotlin-android-library Maven .aar whose pom is
	// generated by Gradle at publish time (<path>/target/<artifactId>-<version>.pom)
	// rather than AarPom or a tag pom.xml (qits-6157).
	GradlePom bool `json:"gradlePom,omitempty"`
}

// PackagingAar is the packaging of an android-library's maven artifact.
const PackagingAar = "aar"

// MavenFile is the release directory's package file of a Maven artifact:
// its jar, or its .aar.
func MavenFile(a Artifact) string {
	if a.Packaging == PackagingAar {
		return a.ID + ".aar"
	}
	return a.ID + ".jar"
}

// AarPom is the pom of an android-library's .aar (qits-4185): its
// coordinates and packaging aar, and no dependencies, since gomobile links
// the Go side and its bindings into the .aar itself.
func AarPom(name, version string) []byte {
	group, artifact, _ := strings.Cut(name, ":")
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:schemaLocation="http://maven.apache.org/POM/4.0.0 https://maven.apache.org/xsd/maven-4.0.0.xsd">
  <modelVersion>4.0.0</modelVersion>
  <groupId>` + group + `</groupId>
  <artifactId>` + artifact + `</artifactId>
  <version>` + version + `</version>
  <packaging>aar</packaging>
</project>
`)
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
	// EnvManifestChunks is set when the encoded manifest exceeds MaxManifest
	// and is split across QITS_PUBLISH_MANIFEST, QITS_PUBLISH_MANIFEST_1, …
	// so every single environment variable stays below Linux's 128 KiB
	// MAX_ARG_STRLEN.
	EnvManifestChunks = "QITS_PUBLISH_MANIFEST_CHUNKS"
	// MaxManifest bounds a single environment variable's value (below
	// Linux's 128 KiB MAX_ARG_STRLEN): a bigger manifest is split into chunks.
	MaxManifest = 96 << 10
	// MaxManifestJSON bounds the uncompressed manifest JSON (qits-3766): large
	// golden-master sets bound with per-file SHA-256 digests exceed 96 KiB as
	// plain JSON and travel gzip+base64 encoded with manifestGzipPrefix.
	MaxManifestJSON   = 1 << 20
	maxManifestChunks = 16

	manifestGzipPrefix = "gz:"
)

// hasGeneratedSbom reports whether the platform generates the SBOM for a
// during staging (pact and golden-master contract packages, qits-3927).
func (a Artifact) hasGeneratedSbom() bool {
	return a.ContractKind == ContractKindGoldenMasters || a.ContractKind == ContractKindPacts
}

// SubmitsSbom reports whether the publish step submits an SBOM for a: a docs
// site and an APK have none in the store.
func (a Artifact) SubmitsSbom() bool {
	return (a.Sbom != "" || a.hasGeneratedSbom()) && a.Type != TypeDocs && a.Type != TypeApk
}

// FilesOf are the release directory's files of a, in order.
func FilesOf(a Artifact) []string {
	var out []string
	switch a.Type {
	case TypeMaven:
		out = []string{MavenFile(a), a.ID + ".pom"}
	case TypeNpm:
		out = []string{a.ID + ".tgz"}
	case TypeGo:
		out = []string{a.ID + ".zip", a.ID + ".mod", a.ID + ".info"}
	case TypeDaemon:
		out = []string{a.ID + ".bin"}
	case TypeDocs:
		out = []string{a.ID + ".tgz"}
	case TypeApk:
		out = []string{a.ID + ".apk"}
	}
	if a.Sbom != "" || a.hasGeneratedSbom() {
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
	pathRule    = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9._/-]*$`)
	mavenRule   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*:[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	npmRule     = regexp.MustCompile(`^(@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)
	goNameRule  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*)*$`)
	daemonRule  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	docsRule    = regexp.MustCompile(`^@[a-z0-9][a-z0-9._-]*/[a-z0-9][a-z0-9._-]*$`)
	domainRule  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*[a-z0-9]$`)
	// apkRule is the apk store's name grammar (qits-artifacts' apk
	// nameGrammar): the daemon's, at most 64 characters.
	apkRule = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// cleanPath says whether p is a clean path inside the worktree ("." is
// the worktree itself).
func cleanPath(p string) bool {
	if p == "." {
		return true
	}
	if !pathRule.MatchString(p) || path.Clean(p) != p {
		return false
	}
	parts := strings.Split(p, "/")
	return !slices.Contains(parts, "..") && !slices.Contains(parts, ".")
}

// Declare decides the manifest of a release from the tag's release.yml and
// tree (every file path at the tag). The images and docs sites release.yml
// declares, and the entries this phase cannot publish, are blocked with
// the reason; an entry that is wrong refuses the release (error).
// goModulePrefix is what the platform's Go modules start with.
func Declare(releaseYML []byte, tree []string, version, goVersion, goModulePrefix string) (Manifest, []Blocked, error) {
	return DeclareWithRepo(releaseYML, tree, "", version, goVersion, goModulePrefix)
}

// DeclareWithRepo is Declare with the repository's name (used to derive
// consumer pact coordinates <repo>-pacts-<provider>).
func DeclareWithRepo(releaseYML []byte, tree []string, repoName, version, goVersion, goModulePrefix string) (Manifest, []Blocked, error) {
	m := Manifest{Version: version, GoVersion: goVersion, Repository: repoName, Artifacts: []Artifact{}}
	if !versionRule.MatchString(version) || !goVerRule.MatchString(goVersion) || !domainRule.MatchString(goModulePrefix) {
		return m, nil, fmt.Errorf("the release %q (%q) of %q cannot name its packages", version, goVersion, goModulePrefix)
	}
	var file struct {
		Archetype string           `yaml:"archetype"`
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
	nextID := 1
	for _, e := range file.Artifacts {
		id := fmt.Sprintf("a%d", nextID)
		nextID++
		a := Artifact{ID: id, Type: text(e["type"]), Name: text(e["name"]), Path: text(e["path"]), Sbom: text(e["sbom"])}
		if a.Path == "" {
			a.Path = "."
		}
		switch a.Type {
		case "docker":
			blocked = append(blocked, Blocked{a.Type, a.Name, ImageBlocked})
			continue
		case TypeMaven, TypeNpm, TypeGo, TypeDaemon:
		case TypeApk:
			// The signed APK file the archetype's sign step leaves: a
			// file, named, never the worktree; no SBOM and no publish:
			// (every release publishes it, as a daemon).
			switch {
			case text(e["path"]) == "" || a.Path == "." || !strings.HasSuffix(a.Path, ".apk"):
				return m, nil, fmt.Errorf("release.yml's apk artifact %s names no APK file: write path: <the signed .apk in the worktree>", a.Name)
			case e["publish"] != nil:
				return m, nil, fmt.Errorf("release.yml's apk artifact %s cannot declare publish: (every release publishes it)", a.Name)
			case e["sbom"] != nil:
				return m, nil, fmt.Errorf("release.yml's apk artifact %s cannot declare sbom:", a.Name)
			case e["link"] != nil || e["include"] != nil:
				return m, nil, fmt.Errorf("release.yml's apk artifact %s cannot declare link: or include:", a.Name)
			}
		case TypeDocs:
			if !docsRule.MatchString(a.Name) {
				blocked = append(blocked, Blocked{a.Type, a.Name, "qits-release does not publish a " + strconvQuote(a.Type) + " artifact yet"})
				continue
			}
			switch {
			case a.Path != "." && (strings.HasSuffix(a.Path, ".yml") || strings.HasSuffix(a.Path, ".yaml") || strings.HasSuffix(a.Path, ".json")):
				a.DocsKind = DocsKindOpenAPI
			case a.Path != ".":
				a.DocsKind = DocsKindDir
			case strings.HasPrefix(a.Name, "@sourcemaps/"):
				a.DocsKind = DocsKindDir
				a.Path = ".qits-sourcemaps"
			case strings.HasPrefix(a.Name, "@guides/") && hasTreePrefix(tree, "docs/guides/"):
				a.DocsKind = DocsKindDir
				a.Path = "docs/guides"
			case strings.HasPrefix(a.Name, "@apidocs/") && slices.Contains(tree, "docs/openapi.yml"):
				a.DocsKind = DocsKindOpenAPI
				a.Path = "docs/openapi.yml"
			case strings.TrimSpace(file.Archetype) == "npm-library":
				a.DocsKind = DocsKindDir
				a.Path = "storybook-static"
			default:
				blocked = append(blocked, Blocked{a.Type, a.Name, "qits-release does not publish a " + strconvQuote(a.Type) + " artifact yet"})
				continue
			}
		default:
			blocked = append(blocked, Blocked{a.Type, a.Name, "qits-release does not publish a " + strconvQuote(a.Type) + " artifact yet"})
			continue
		}
		switch {
		case a.Type == TypeMaven && strings.TrimSpace(file.Archetype) == "android-library":
			// The archetype binds the .aar (qits-4185); the platform
			// makes its pom.
			a.Packaging = PackagingAar
			if e["link"] != nil || e["include"] != nil {
				return m, nil, fmt.Errorf("release.yml's maven artifact %s is an android-library .aar and cannot declare link: or include:", a.Name)
			}
		case a.Type == TypeMaven && strings.TrimSpace(file.Archetype) == "kotlin-android-library":
			// The archetype builds the .aar and generates its .pom with Gradle
			// (qits-6157).
			a.Packaging = PackagingAar
			a.GradlePom = true
			if e["link"] != nil || e["include"] != nil {
				return m, nil, fmt.Errorf("release.yml's maven artifact %s is a kotlin-android-library .aar and cannot declare link: or include:", a.Name)
			}
		}
		if rawLink := e["link"]; rawLink != nil {
			a.Link = stringSlice(rawLink)
			if len(a.Link) == 0 {
				return m, nil, fmt.Errorf("release.yml's %s artifact %s declares an empty link:", a.Type, a.Name)
			}
		}
		if rawInclude := e["include"]; rawInclude != nil {
			a.Include = stringSlice(rawInclude)
			if len(a.Include) == 0 {
				return m, nil, fmt.Errorf("release.yml's %s artifact %s declares an empty include:", a.Type, a.Name)
			}
			for _, g := range a.Include {
				if !includeGlobRule.MatchString(g) {
					return m, nil, fmt.Errorf("release.yml's %s artifact %s has invalid include glob %q", a.Type, a.Name, g)
				}
			}
		}
		switch publish := text(e["publish"]); publish {
		case "", "if-changed":
			if a.Type != TypeDaemon && a.Type != TypeApk && !(a.Type == TypeDocs && a.DocsKind == DocsKindDir) {
				a.IfChanged = true
			}
		case "always":
		default:
			return m, nil, fmt.Errorf("release.yml's %s artifact %s says publish: %q; write if-changed or always", a.Type, a.Name, publish)
		}
		if len(a.Include) > 0 && (!a.IfChanged || (a.Type != TypeMaven && a.Type != TypeNpm)) {
			return m, nil, fmt.Errorf("release.yml's %s artifact %s: include: is only allowed on if-changed maven or npm artifacts", a.Type, a.Name)
		}
		if !cleanPath(a.Path) || a.Sbom != "" && (a.Sbom == "." || !cleanPath(a.Sbom)) {
			return m, nil, fmt.Errorf("release.yml's %s artifact %s names a path outside its tree: %q, %q", a.Type, a.Name, a.Path, a.Sbom)
		}
		if a.Sbom != "" && !strings.HasSuffix(a.Sbom, ".json") {
			return m, nil, fmt.Errorf("release.yml's %s artifact %s names an SBOM that is no JSON file: %q", a.Type, a.Name, a.Sbom)
		}
		if a.Type == TypeDocs && a.Sbom != "" {
			return m, nil, fmt.Errorf("release.yml's docs artifact %s cannot declare sbom:", a.Name)
		}
		var ok bool
		switch a.Type {
		case TypeMaven:
			ok = mavenRule.MatchString(a.Name)
		case TypeNpm:
			ok = npmRule.MatchString(a.Name)
		case TypeGo:
			ok = goNameRule.MatchString(a.Name)
			a.Module = goModulePrefix + "/" + a.Name
		case TypeDaemon:
			ok = daemonRule.MatchString(a.Name)
		case TypeApk:
			ok = apkRule.MatchString(a.Name)
		case TypeDocs:
			ok = docsRule.MatchString(a.Name)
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
	if len(file.Contracts) > 0 {
		var mirror *parity.Mirror
		if v, ok := file.Contracts["mirror"]; ok && v != nil {
			mr, err := parity.ReadMirror(releaseYML)
			if err != nil {
				return m, nil, err
			}
			mirror = mr
		}
		if err := declareContracts(&m, file.Contracts, tree, repoName, goModulePrefix, mirror, &nextID, &blocked); err != nil {
			return m, nil, err
		}
	}
	if sorted, err := resolveMavenLinks(m.Artifacts); err != nil {
		return m, nil, err
	} else {
		m.Artifacts = sorted
	}
	raw, _ := json.Marshal(m)
	if len(raw) > MaxManifestJSON {
		return m, nil, fmt.Errorf("the release's manifest is %d bytes, more than a step is told (%d)", len(raw), MaxManifestJSON)
	}
	return m, blocked, nil
}

var digestRule = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Bind records the tag's digests in m: read gives a file of the release
// commit, by its path in the repository. A file the tag does not hold is
// an error. poms reads the BOMs a Maven module imports; a module whose
// published pom would leave a dependency with no version is an error.
func Bind(m *Manifest, read func(path string) ([]byte, error), poms PomSource) error {
	for i := range m.Artifacts {
		a := &m.Artifacts[i]
		var paths []string
		switch {
		case a.ContractKind != "":
			paths = a.Files
		case a.Type == TypeGo:
			paths = a.Files
		case a.Type == TypeMaven && a.Packaging == PackagingAar && a.GradlePom:
			// Gradle generates the pom during publish; there is no pom.xml at the tag.
			continue
		case a.Type == TypeMaven && a.Packaging == PackagingAar:
			b := AarPom(a.Name, m.Version)
			sum := sha256.Sum256(b)
			a.Tag = map[string]string{"pom.xml": hex.EncodeToString(sum[:])}
			a.Pom = b
			continue
		case a.Type == TypeMaven:
			b, err := flattenMavenPom(read, a.Path, poms)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			a.Tag = map[string]string{"pom.xml": hex.EncodeToString(sum[:])}
			a.Pom = b
			continue
		case a.Type == TypeDocs && a.DocsKind == DocsKindOpenAPI:
			paths = []string{""}
		}
		if len(paths) == 0 {
			continue
		}
		a.Tag = map[string]string{}
		for _, f := range paths {
			key := f
			full := path.Join(a.Path, f)
			if a.Type == TypeDocs && f == "" {
				key, full = a.Path, a.Path
			}
			b, err := read(full)
			if err != nil {
				return err
			}
			if b == nil {
				return fmt.Errorf("the tag holds no %s", full)
			}
			sum := sha256.Sum256(b)
			a.Tag[key] = hex.EncodeToString(sum[:])
		}
	}
	if m.ContractDocs != nil {
		m.ContractDocs.Tag = map[string]string{}
		for _, f := range m.ContractDocs.Files {
			full := path.Join(m.ContractDocs.From, f)
			b, err := read(full)
			if err != nil {
				return err
			}
			if b == nil {
				return fmt.Errorf("the tag holds no %s", full)
			}
			sum := sha256.Sum256(b)
			m.ContractDocs.Tag["golden-masters/"+f] = hex.EncodeToString(sum[:])
		}
		if m.ContractDocs.Entities != "" {
			b, err := read(m.ContractDocs.Entities)
			if err != nil {
				return err
			}
			if b == nil {
				return fmt.Errorf("the tag holds no %s", m.ContractDocs.Entities)
			}
			sum := sha256.Sum256(b)
			m.ContractDocs.Tag["entities.json"] = hex.EncodeToString(sum[:])
		}
		if m.ContractDocs.Excluded != "" {
			b, err := read(m.ContractDocs.Excluded)
			if err != nil {
				return err
			}
			if b == nil {
				return fmt.Errorf("the tag holds no %s", m.ContractDocs.Excluded)
			}
			sum := sha256.Sum256(b)
			m.ContractDocs.Tag[ExcludedCallsFile] = hex.EncodeToString(sum[:])
		}
		for _, f := range m.ContractDocs.DatabaseFiles {
			full := path.Join(m.ContractDocs.Database, f)
			b, err := read(full)
			if err != nil {
				return err
			}
			if b == nil {
				return fmt.Errorf("the tag holds no %s", full)
			}
			if strings.HasPrefix(string(b), "<!-- Generated by `qits database diagram`") {
				sum := sha256.Sum256(b)
				m.ContractDocs.Tag["database/"+f] = hex.EncodeToString(sum[:])
			}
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

func hasTreePrefix(tree []string, prefix string) bool {
	for _, p := range tree {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// moduleFiles are the files of the Go module at dir, relative to it: the
// tracked files below it (the CLI's git ls-files), less a vendored
// package's, a VCS directory's, a nested module's (the CLI's omitted), and
// versioned docs/release-notes/ (qits-6230).
func moduleFiles(tree []string, dir string) []string {
	prefix := ""
	if dir != "." {
		prefix = dir + "/"
	}
	var rel []string
	for _, p := range tree {
		if p == "docs/release-notes" || strings.HasPrefix(p, "docs/release-notes/") {
			continue
		}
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

// EncodeManifest serializes m for EnvManifest. Small manifests travel as plain
// JSON; manifests larger than MaxManifest (e.g. after Bind populates per-file
// SHA-256 digests across multiple golden-master packages) travel gzip+base64
// encoded with manifestGzipPrefix so EnvManifest stays well below Linux's
// single-argument limit.
func EncodeManifest(m Manifest) (string, error) {
	return encodeManifest(m, MaxManifest)
}

func encodeManifest(m Manifest, maxEncoded int) (string, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("marshal manifest: %w", err)
	}
	if len(raw) > MaxManifestJSON {
		return "", fmt.Errorf("the release's manifest is %d bytes, more than a step is told (%d)", len(raw), MaxManifestJSON)
	}
	if len(raw) <= MaxManifest {
		return string(raw), nil
	}
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	if _, err := gw.Write(raw); err != nil {
		return "", fmt.Errorf("compress manifest: %w", err)
	}
	if err := gw.Close(); err != nil {
		return "", fmt.Errorf("compress manifest: %w", err)
	}
	encoded := manifestGzipPrefix + base64.StdEncoding.EncodeToString(buf.Bytes())
	if len(encoded) > maxEncoded {
		return "", fmt.Errorf("the release's manifest is %d bytes encoded, more than a step is told (%d)", len(encoded), maxEncoded)
	}
	return encoded, nil
}

func manifestChunkKey(i int) string {
	if i == 0 {
		return EnvManifest
	}
	return fmt.Sprintf("%s_%d", EnvManifest, i)
}

// WriteManifestEnv writes m into env. When the encoded manifest fits in a
// single MaxManifest-sized value it sets EnvManifest alone (compatible with
// older release-tools); when larger (for example four copies of a large
// golden-master tree whose SHA-256 hex digests do not compress below 96 KiB)
// it splits the encoded value across EnvManifest, EnvManifest_1, … and records
// the chunk count in EnvManifestChunks.
func WriteManifestEnv(env map[string]string, m Manifest) error {
	encoded, err := encodeManifest(m, MaxManifest*maxManifestChunks)
	if err != nil {
		return err
	}
	if len(encoded) <= MaxManifest {
		env[EnvManifest] = encoded
		return nil
	}
	n := (len(encoded) + MaxManifest - 1) / MaxManifest
	env[EnvManifestChunks] = strconv.Itoa(n)
	for i := range n {
		start := i * MaxManifest
		end := min(start+MaxManifest, len(encoded))
		env[manifestChunkKey(i)] = encoded[start:end]
	}
	return nil
}

// ReadManifestEnv reads a manifest from getenv (single-variable or chunked)
// and returns the parsed manifest plus the KEY=VALUE environment entries
// needed to forward it to a child check process.
func ReadManifestEnv(getenv func(string) string) (Manifest, []string, error) {
	cs := getenv(EnvManifestChunks)
	if cs == "" {
		raw := getenv(EnvManifest)
		m, err := ParseManifest(raw)
		if err != nil {
			return Manifest{}, nil, err
		}
		return m, []string{EnvManifest + "=" + raw}, nil
	}
	n, err := strconv.Atoi(cs)
	if err != nil || n < 1 || n > maxManifestChunks {
		return Manifest{}, nil, fmt.Errorf("the manifest chunk count %q is invalid", cs)
	}
	var b strings.Builder
	vars := make([]string, 0, n+1)
	vars = append(vars, EnvManifestChunks+"="+cs)
	for i := range n {
		key := manifestChunkKey(i)
		part := getenv(key)
		if part == "" || len(part) > MaxManifest {
			return Manifest{}, nil, fmt.Errorf("the manifest chunk %s is missing or oversized", key)
		}
		b.WriteString(part)
		vars = append(vars, key+"="+part)
	}
	m, err := parseManifestPayload(b.String(), MaxManifest*maxManifestChunks)
	if err != nil {
		return Manifest{}, nil, err
	}
	return m, vars, nil
}

// ParseManifest reads a manifest from a single step environment variable and
// checks it again: a step trusts no value it was not checked for.
func ParseManifest(raw string) (Manifest, error) {
	return parseManifestPayload(raw, MaxManifest)
}

func parseManifestPayload(raw string, maxEncoded int) (Manifest, error) {
	var m Manifest
	if len(raw) > maxEncoded {
		return m, errors.New("the manifest is larger than a step is told")
	}
	payload := []byte(raw)
	if strings.HasPrefix(raw, manifestGzipPrefix) {
		compressed, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(raw, manifestGzipPrefix))
		if err != nil {
			return m, fmt.Errorf("the manifest is not valid base64: %v", err)
		}
		gr, err := gzip.NewReader(bytes.NewReader(compressed))
		if err != nil {
			return m, fmt.Errorf("the manifest is not valid gzip: %v", err)
		}
		defer gr.Close()
		decompressed, err := io.ReadAll(io.LimitReader(gr, MaxManifestJSON+1))
		if err != nil {
			return m, fmt.Errorf("the manifest could not be decompressed: %v", err)
		}
		if len(decompressed) > MaxManifestJSON {
			return m, errors.New("the manifest is larger than a step is told")
		}
		payload = decompressed
	}
	if err := json.Unmarshal(payload, &m); err != nil {
		return m, fmt.Errorf("the manifest is not JSON: %v", err)
	}
	if !versionRule.MatchString(m.Version) || !goVerRule.MatchString(m.GoVersion) {
		return m, errors.New("the manifest names no release version")
	}
	for _, img := range m.Images {
		if !imageNameRule.MatchString(img.Name) || len(img.Sbom) == 0 || len(img.Sbom) > maxImageSbom ||
			img.Path != "" && (img.Path == "." || !cleanPath(img.Path) || !strings.HasSuffix(img.Path, ".json")) {
			return m, fmt.Errorf("the manifest names an image SBOM a step is not told: %q", img.Name)
		}
	}
	for _, e := range m.EarlierImages {
		if !imageNameRule.MatchString(e.Name) || !calverRule.MatchString(e.Version) || len(e.Sbom) == 0 || len(e.Sbom) > maxImageSbom {
			return m, fmt.Errorf("the manifest names an earlier image SBOM a step is not told: %q %q", e.Name, e.Version)
		}
	}
	ids := map[string]bool{}
	for _, a := range m.Artifacts {
		ok := idRule.MatchString(a.ID) && !ids[a.ID] && cleanPath(a.Path) && (a.Sbom == "" || cleanPath(a.Sbom))
		ids[a.ID] = true
		switch {
		case a.ContractKind != "":
			ok = ok && (a.ContractKind == ContractKindGoldenMasters || a.ContractKind == ContractKindPacts) &&
				contractAppRule.MatchString(a.ContractApp) && a.Sbom == "" && len(a.Files) > 0
			if a.ContractKind == ContractKindPacts {
				ok = ok && contractAppRule.MatchString(a.ContractProvider)
			}
			for _, f := range a.Files {
				ok = ok && f != "." && cleanPath(f) && digestRule.MatchString(a.Tag[f])
			}
			ok = ok && len(a.Tag) == len(a.Files)
			switch a.Type {
			case TypeMaven:
				ok = ok && mavenRule.MatchString(a.Name)
			case TypeNpm:
				ok = ok && npmRule.MatchString(a.Name)
			case TypeGo:
				ok = ok && goNameRule.MatchString(a.Name) && strings.HasSuffix(a.Module, "/"+a.Name)
			default:
				ok = false
			}
		case a.Type == TypeMaven:
			ok = ok && mavenRule.MatchString(a.Name)
			switch {
			case a.Packaging == PackagingAar && a.GradlePom:
				ok = ok && len(a.Link) == 0 && len(a.Include) == 0 && len(a.Tag) == 0 && len(a.Pom) == 0
			case a.GradlePom:
				ok = false
			default:
				ok = ok && digestRule.MatchString(a.Tag["pom.xml"]) && len(a.Tag) == 1
				switch a.Packaging {
				case "":
				case PackagingAar:
					ok = ok && len(a.Link) == 0 && len(a.Include) == 0 && bytes.Equal(a.Pom, AarPom(a.Name, m.Version))
				default:
					ok = false
				}
				if len(a.Pom) > 0 {
					sum := sha256.Sum256(a.Pom)
					ok = ok && hex.EncodeToString(sum[:]) == a.Tag["pom.xml"]
				}
			}
		case a.Type == TypeNpm:
			ok = ok && npmRule.MatchString(a.Name) && len(a.Tag) == 0
		case a.Type == TypeGo:
			ok = ok && goNameRule.MatchString(a.Name) && strings.HasSuffix(a.Module, "/"+a.Name) && len(a.Files) > 0
			for _, f := range a.Files {
				ok = ok && f != "." && cleanPath(f) && digestRule.MatchString(a.Tag[f])
			}
			ok = ok && len(a.Tag) == len(a.Files)
		case a.Type == TypeDaemon:
			ok = ok && daemonRule.MatchString(a.Name) && len(a.Tag) == 0
		case a.Type == TypeApk:
			ok = ok && apkRule.MatchString(a.Name) && len(a.Tag) == 0 && a.Sbom == "" && !a.IfChanged &&
				a.Path != "." && strings.HasSuffix(a.Path, ".apk") && len(a.Link) == 0 && len(a.Include) == 0
		case a.Type == TypeDocs:
			ok = ok && docsRule.MatchString(a.Name) && (a.DocsKind == DocsKindOpenAPI || a.DocsKind == DocsKindDir) && a.Sbom == ""
			if a.DocsKind == DocsKindOpenAPI {
				ok = ok && digestRule.MatchString(a.Tag[a.Path]) && len(a.Tag) == 1
			} else {
				ok = ok && len(a.Tag) == 0
			}
		default:
			ok = false
		}
		if !ok {
			return m, fmt.Errorf("the manifest's artifact %q is not one a step takes", a.ID)
		}
	}
	return m, nil
}
