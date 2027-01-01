package dsl

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ReleasePath is the release file qits-release reads.
const ReleasePath = ".config/qits/release.yml"

// refusedSlots are the top-level keys of release.yml that belonged to the
// Java flow (qits-ci, retired by qits-3382). Nothing runs them any more, so
// a release.yml that still declares one is refused rather than left to
// look as if it did something.
var refusedSlots = []string{"release-request", "release", "build"}

// ReleaseFacts is what qits-release reads from a repository's release.yml:
// the archetype, whether contracts: declares golden masters or routes, and
// whether artifacts: declares sourcemaps or a daemon binary. The Java-flow
// slots (release-request:, release:, build:) are refused by ReadRelease,
// because nothing runs them; Slots lists the ones found, in document order.
type ReleaseFacts struct {
	Archetype string
	Provider  string
	// FormerProviders are contracts.former-providers: names the consumers'
	// pacts may still give this provider (a Go service that replaced a Java
	// one). The fold fetches and verifies their deployed pacts too.
	FormerProviders   []string
	GoldenMasters     bool
	GoldenMastersFrom string
	RoutesFrom        string
	HasSourcemaps     bool
	HasDaemon         bool
	HasDaemonSbom     bool
	// DaemonSbomDir is where the daemon SBOM export writes sbom.json: the
	// directory of the daemon artifact's declared sbom: path.
	DaemonSbomDir string
	// HasOciMaven is true when an oci repository also declares a Maven
	// artifact (e.g. qits-workspace-editor-oci's version coordinate jar).
	HasOciMaven bool
	// MemoryProbe is memory: {probe: true|false} (qits-4007): whether the
	// repository's steps probe downward for their memory; nil when the file
	// says nothing, and the archetype decides.
	MemoryProbe *bool
	// Requires is requires: (qits-4173): the capabilities a target must
	// report to run this repository's requests, each one of
	// Capabilities (e.g. kvm). It is per request, not per step: one
	// volume pins every step of a request to one target.
	Requires []string
	// AndroidLibrary is android-library: (qits-4185), what the
	// android-library archetype binds with gomobile; nil when the file
	// says nothing.
	AndroidLibrary *AndroidLibrary
	// KotlinAndroidLibrary is the maven artifact of a
	// kotlin-android-library repository (qits-6157); nil when the file
	// declares no artifacts.
	KotlinAndroidLibrary *KotlinAndroidLibrary
	// ArtifactTypes are the types of artifacts:, each once.
	ArtifactTypes []string
	// Slots are the refused top-level keys the file declares, in document
	// order. ReadRelease returns them together with its refusal.
	Slots []string
}

// ReadRelease reads the facts of a release.yml.
func ReadRelease(content []byte) (ReleaseFacts, error) {
	var doc struct {
		Archetype string            `yaml:"archetype"`
		Artifacts []releaseArtifact `yaml:"artifacts"`
		Contracts struct {
			Provider        string   `yaml:"provider"`
			FormerProviders []string `yaml:"former-providers"`
			GoldenMasters   *struct {
				From string `yaml:"from"`
			} `yaml:"golden-masters"`
			Routes *struct {
				From string `yaml:"from"`
			} `yaml:"routes"`
		} `yaml:"contracts"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return ReleaseFacts{}, &Error{Source: ReleasePath, Msg: "not YAML: " + err.Error()}
	}
	var top yaml.Node
	if err := yaml.Unmarshal(content, &top); err != nil {
		return ReleaseFacts{}, &Error{Source: ReleasePath, Msg: "not YAML: " + err.Error()}
	}
	var slots []string
	var probe *bool
	var requires []string
	var android *AndroidLibrary
	firstLine := 0
	if len(top.Content) == 1 && top.Content[0].Kind == yaml.MappingNode {
		m := top.Content[0].Content
		for i := 0; i+1 < len(m); i += 2 {
			if m[i].Value == "memory" {
				p, err := memoryProbe(m[i+1])
				if err != nil {
					return ReleaseFacts{}, err
				}
				probe = p
			}
			if m[i].Value == "requires" {
				r, err := readRequires(m[i+1])
				if err != nil {
					return ReleaseFacts{}, err
				}
				requires = r
			}
			if m[i].Value == AndroidLibraryKey {
				a, err := readAndroidLibrary(m[i+1])
				if err != nil {
					return ReleaseFacts{}, err
				}
				android = a
			}
			if slices.Contains(refusedSlots, m[i].Value) {
				if firstLine == 0 {
					firstLine = m[i].Line
				}
				slots = append(slots, m[i].Value)
			}
		}
	}
	if len(slots) > 0 {
		return ReleaseFacts{Slots: slots}, &Error{Source: ReleasePath, Line: firstLine, Msg: fmt.Sprintf(
			"declares %s: \u2014 qits-release never runs these qits-ci slots (qits-ci is retired); move each step into %s (docs/release-dsl.md) or delete it",
			strings.Join(slots, ":, ")+"", OverridesPath)}
	}
	// A docker artifact's build: map (qits-3883) is refused here when it is
	// wrong, so the fold's plan says so before any release is cut.
	if _, err := ReadImages(content); err != nil {
		return ReleaseFacts{}, err
	}
	for _, name := range doc.Contracts.FormerProviders {
		if !providerName.MatchString(name) || name == doc.Contracts.Provider {
			return ReleaseFacts{}, &Error{Source: ReleasePath, Msg: fmt.Sprintf(
				"contracts.former-providers names %q, which is no repository name other than contracts.provider", name)}
		}
	}
	f := ReleaseFacts{Archetype: doc.Archetype, Provider: doc.Contracts.Provider, FormerProviders: doc.Contracts.FormerProviders, MemoryProbe: probe, Requires: requires}
	if android != nil {
		if strings.TrimSpace(doc.Archetype) != AndroidLibraryArchetype {
			return ReleaseFacts{}, &Error{Source: ReleasePath, Msg: fmt.Sprintf(
				"declares %s:, which only the %s archetype reads; drop it or write archetype: %s", AndroidLibraryKey, AndroidLibraryArchetype, AndroidLibraryArchetype)}
		}
		artifact, dir, sbom, err := readSingleMavenArtifact(AndroidLibraryArchetype, doc.Artifacts)
		if err != nil {
			return ReleaseFacts{}, err
		}
		android.Artifact, android.Dir, android.Sbom = artifact, dir, sbom
		f.AndroidLibrary = android
	}
	if strings.TrimSpace(doc.Archetype) == KotlinAndroidLibraryArchetype && len(doc.Artifacts) > 0 {
		artifact, dir, sbom, err := readSingleMavenArtifact(KotlinAndroidLibraryArchetype, doc.Artifacts)
		if err != nil {
			return ReleaseFacts{}, err
		}
		f.KotlinAndroidLibrary = &KotlinAndroidLibrary{Artifact: artifact, Dir: dir, Sbom: sbom}
	}
	if gm := doc.Contracts.GoldenMasters; gm != nil {
		f.GoldenMasters, f.GoldenMastersFrom = true, gm.From
	}
	if rt := doc.Contracts.Routes; rt != nil {
		f.RoutesFrom = strings.TrimRight(strings.TrimSpace(rt.From), "/")
	}
	for _, a := range doc.Artifacts {
		if t := strings.TrimSpace(a.Type); !slices.Contains(f.ArtifactTypes, t) {
			f.ArtifactTypes = append(f.ArtifactTypes, t)
		}
		switch strings.TrimSpace(a.Type) {
		case "docs":
			if strings.HasPrefix(strings.TrimSpace(a.Name), "@sourcemaps/") {
				f.HasSourcemaps = true
			}
		case "maven":
			if strings.TrimSpace(doc.Archetype) == "oci" {
				f.HasOciMaven = true
			}
		case "daemon":
			f.HasDaemon = true
			if sbom := strings.TrimSpace(a.Sbom); sbom != "" {
				dir, err := DaemonSbomDir(sbom)
				if err != nil {
					return ReleaseFacts{}, &Error{Source: ReleasePath, Msg: fmt.Sprintf("the daemon artifact %s declares sbom: %q, %v", strings.TrimSpace(a.Name), sbom, err)}
				}
				if f.HasDaemonSbom && dir != f.DaemonSbomDir {
					return ReleaseFacts{}, &Error{Source: ReleasePath, Msg: fmt.Sprintf("the daemon artifacts declare SBOMs in %s and %s; the daemon SBOM export writes one sbom.json", f.DaemonSbomDir, dir)}
				}
				f.HasDaemonSbom, f.DaemonSbomDir = true, dir
			}
		}
	}
	return f, nil
}

// memoryProbe reads release.yml's memory: (qits-4007), a mapping whose one
// key is probe: true or false. Anything else there is refused, so a typo
// never reads as the archetype's default.
func memoryProbe(v *yaml.Node) (*bool, error) {
	if v.Kind != yaml.MappingNode {
		return nil, errAt(ReleasePath, v, "memory: is a mapping, for example memory: { probe: false }")
	}
	var probe *bool
	err := eachKey(ReleasePath, v, []string{"probe"}, func(_ string, _, v *yaml.Node) error {
		p, err := boolean(ReleasePath, v, "memory: probe")
		probe = &p
		return err
	})
	return probe, err
}

// readRequires reads release.yml's requires: (qits-4173), a list of
// capabilities a target must report. A value qits-system does not know, one
// named twice or anything but a list of names is refused, so a typo never
// reads as "runs anywhere".
func readRequires(v *yaml.Node) ([]string, error) {
	if v.Kind != yaml.SequenceNode {
		return nil, errAt(ReleasePath, v, "requires: is a list of capabilities, for example requires: [kvm] (known: %s)", strings.Join(Capabilities, ", "))
	}
	out := make([]string, 0, len(v.Content))
	for _, c := range v.Content {
		if c.Kind != yaml.ScalarNode || c.Tag != "!!str" {
			return nil, errAt(ReleasePath, c, "requires: holds capability names, for example requires: [kvm] (known: %s)", strings.Join(Capabilities, ", "))
		}
		out = append(out, c.Value)
		if err := ValidateRequires(out); err != nil {
			return nil, errAt(ReleasePath, c, "requires: %v", err)
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// DaemonSbomFile is the one file the daemon SBOM export writes: the
// Dockerfile's sbom target holds /sbom.json, exported as it is.
const DaemonSbomFile = "sbom.json"

// sbomDirRule is the system runner's rule for an IMAGE_BUILD output
// directory (qits-system-runner-daemon ImageBuild.normalizePath).
// providerName is a repository name, as a pact names its provider.
var providerName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

var sbomDirRule = regexp.MustCompile(`^[A-Za-z0-9._/@+-]+$`)

// DaemonSbomDir is the directory the "export daemon sbom" step exports
// into for a daemon artifact's declared sbom: path, relative to the
// release's worktree, as staging reads that path (qits-3879). The export
// writes exactly <dir>/sbom.json, so the declaration must name a file
// sbom.json in a directory of the worktree the system runner takes as an
// output directory; anything else is an error saying why.
func DaemonSbomDir(sbom string) (string, error) {
	parts := strings.Split(sbom, "/")
	switch {
	case path.IsAbs(sbom):
		return "", fmt.Errorf("an absolute path; the export writes inside the release's worktree")
	case path.Clean(sbom) != sbom || slices.Contains(parts, "..") || slices.Contains(parts, ".") || strings.Contains(sbom, ".."):
		return "", fmt.Errorf("not a clean path inside the release's worktree")
	case !sbomDirRule.MatchString(sbom):
		return "", fmt.Errorf("a path with characters the export's output directory does not take")
	case parts[0] == ".git":
		return "", fmt.Errorf("a path inside .git")
	case path.Base(sbom) != DaemonSbomFile:
		return "", fmt.Errorf("the export writes %s, so the declared file must be named %s", DaemonSbomFile, DaemonSbomFile)
	}
	return path.Dir(sbom), nil
}

// The android-library archetype (qits-4185) and the release.yml key it
// reads, and the kotlin-android-library archetype (qits-6157).
const (
	AndroidLibraryArchetype       = "android-library"
	AndroidLibraryKey             = "android-library"
	KotlinAndroidLibraryArchetype = "kotlin-android-library"
)

type releaseArtifact struct {
	Type string `yaml:"type"`
	Name string `yaml:"name"`
	Path string `yaml:"path"`
	Sbom string `yaml:"sbom"`
}

func readSingleMavenArtifact(archetype string, artifacts []releaseArtifact) (artifact, dir, sbom string, err error) {
	var mavens []string
	for _, a := range artifacts {
		if strings.TrimSpace(a.Type) != "maven" {
			continue
		}
		name := strings.TrimSpace(a.Name)
		mavens = append(mavens, name)
		group, art, ok := strings.Cut(name, ":")
		d := strings.TrimSpace(a.Path)
		if d == "" {
			d = "."
		}
		s := strings.TrimSpace(a.Sbom)
		switch {
		case !ok || !mavenPart.MatchString(group) || !mavenPart.MatchString(art):
			return "", "", "", &Error{Source: ReleasePath, Msg: fmt.Sprintf("the maven artifact %q is no groupId:artifactId", name)}
		case !cleanRelPath(d):
			return "", "", "", &Error{Source: ReleasePath, Msg: fmt.Sprintf("the maven artifact %s names path: %q, which is no clean path inside the worktree", name, d)}
		case s != "" && (s == "." || !cleanRelPath(s) || !strings.HasSuffix(s, ".json")):
			return "", "", "", &Error{Source: ReleasePath, Msg: fmt.Sprintf("the maven artifact %s names sbom: %q, which is no JSON file inside the worktree", name, s)}
		}
		artifact, dir, sbom = art, d, s
	}
	if len(mavens) != 1 {
		return "", "", "", &Error{Source: ReleasePath, Msg: fmt.Sprintf(
			"the %s archetype publishes its .aar as one maven artifact, and artifacts: declares %d (%s); declare exactly one { type: maven, name: <groupId>:<artifactId>, path: <dir> }",
			archetype, len(mavens), strings.Join(mavens, ", "))}
	}
	return artifact, dir, sbom, nil
}

// KotlinAndroidLibrary holds the one maven artifact a kotlin-android-library
// repository declares (qits-6157). Every value passed the strict patterns of
// ReadRelease, so it reaches a step as a plain variable (Exports).
type KotlinAndroidLibrary struct {
	// Artifact is the maven artifact's artifactId, Dir its path: and Sbom
	// its sbom: ("" for none). The .aar and .pom go to
	// <Dir>/target/<Artifact>-<version>.{aar,pom}, where staging reads them.
	Artifact, Dir, Sbom string
}

// The variables a kotlin-android-library step reads its values from.
const (
	KotlinAndroidArtifactEnv = "QITS_KOTLIN_ANDROID_ARTIFACT"
	KotlinAndroidDirEnv      = "QITS_KOTLIN_ANDROID_DIR"
	KotlinAndroidSbomEnv     = "QITS_KOTLIN_ANDROID_SBOM"
)

// Exports is the shell text that hands k's values to a step: one export per
// variable, each value single-quoted (they hold no quote; the patterns
// refuse one).
func (k KotlinAndroidLibrary) Exports() string {
	var b strings.Builder
	b.WriteString("# qits-release: release.yml's kotlin-android-library maven artifact (qits-6157).\n")
	for _, kv := range [][2]string{
		{KotlinAndroidArtifactEnv, k.Artifact}, {KotlinAndroidDirEnv, k.Dir}, {KotlinAndroidSbomEnv, k.Sbom},
	} {
		b.WriteString("export " + kv[0] + "=" + shellQuote(kv[1]) + "\n")
	}
	return b.String()
}

// AndroidLibrary is release.yml's android-library: {package, javapkg,
// androidapi} (qits-4185), what `gomobile bind` binds, and the one maven
// artifact the .aar is published as. Every value passed the strict patterns
// of readAndroidLibrary and ReadRelease, so it reaches a step as a plain
// variable (Exports).
type AndroidLibrary struct {
	// Package is the Go package gomobile binds, relative to the worktree
	// (./tunnel) or a module import path.
	Package string
	// Javapkg is the Java package of the bindings (-javapkg).
	Javapkg string
	// AndroidAPI is the minimum Android API level (-androidapi).
	AndroidAPI int
	// Artifact is the maven artifact's artifactId, Dir its path: and Sbom
	// its sbom: ("" for none). The .aar goes to
	// <Dir>/target/<Artifact>-<version>.aar, where staging reads it.
	Artifact, Dir, Sbom string
}

// The variables an android-library step reads its values from.
const (
	AndroidPackageEnv  = "QITS_ANDROID_PACKAGE"
	AndroidJavapkgEnv  = "QITS_ANDROID_JAVAPKG"
	AndroidAPIEnv      = "QITS_ANDROID_API"
	AndroidArtifactEnv = "QITS_ANDROID_ARTIFACT"
	AndroidDirEnv      = "QITS_ANDROID_DIR"
	AndroidSbomEnv     = "QITS_ANDROID_SBOM"
)

// Exports is the shell text that hands a's values to a step: one export per
// variable, each value single-quoted (they hold no quote; the patterns
// refuse one).
func (a AndroidLibrary) Exports() string {
	var b strings.Builder
	b.WriteString("# qits-release: release.yml's android-library: and its maven artifact (qits-4185).\n")
	for _, kv := range [][2]string{
		{AndroidPackageEnv, a.Package}, {AndroidJavapkgEnv, a.Javapkg}, {AndroidAPIEnv, strconv.Itoa(a.AndroidAPI)},
		{AndroidArtifactEnv, a.Artifact}, {AndroidDirEnv, a.Dir}, {AndroidSbomEnv, a.Sbom},
	} {
		b.WriteString("export " + kv[0] + "=" + shellQuote(kv[1]) + "\n")
	}
	return b.String()
}

var (
	// goPackageRule is a Go package gomobile takes: ./dir/... relative to
	// the worktree, or an import path. No "..", no flag.
	goPackageRule = regexp.MustCompile(`^(\./)?[A-Za-z0-9_][A-Za-z0-9._-]*(/[A-Za-z0-9_][A-Za-z0-9._-]*)*$`)
	// javaPackageRule is a Java package name, lower-case segments.
	javaPackageRule = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)
	// mavenPart is a groupId or artifactId (publish's mavenRule, halved).
	mavenPart   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)
	relPathRule = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9._/-]*$`)
)

// The Android API levels android-library: androidapi takes: gomobile's
// own minimum, and a bound well past today's.
const (
	MinAndroidAPI = 21
	MaxAndroidAPI = 99
)

// cleanRelPath says whether p is a clean path inside the worktree ("." is
// the worktree itself), as publish's cleanPath.
func cleanRelPath(p string) bool {
	if p == "." {
		return true
	}
	if !relPathRule.MatchString(p) || path.Clean(p) != p {
		return false
	}
	parts := strings.Split(p, "/")
	return !slices.Contains(parts, "..") && !slices.Contains(parts, ".")
}

// readAndroidLibrary reads release.yml's android-library: (qits-4185), a
// mapping of package, javapkg and androidapi, all three required. Anything
// else, or a value outside its pattern, is refused.
func readAndroidLibrary(v *yaml.Node) (*AndroidLibrary, error) {
	example := "for example android-library: { package: ./tunnel, javapkg: eu.wohlben.qits.tunnel, androidapi: 29 }"
	if v.Kind != yaml.MappingNode {
		return nil, errAt(ReleasePath, v, "android-library: is a mapping, %s", example)
	}
	a := &AndroidLibrary{}
	err := eachKey(ReleasePath, v, []string{"package", "javapkg", "androidapi"}, func(key string, _, v *yaml.Node) error {
		switch key {
		case "package":
			s, err := str(ReleasePath, v, "android-library: package")
			if err != nil {
				return err
			}
			if !goPackageRule.MatchString(s) || strings.Contains(s, "..") {
				return errAt(ReleasePath, v, "android-library: package: %q is no Go package inside the worktree (./dir or an import path)", s)
			}
			a.Package = s
		case "javapkg":
			s, err := str(ReleasePath, v, "android-library: javapkg")
			if err != nil {
				return err
			}
			if !javaPackageRule.MatchString(s) {
				return errAt(ReleasePath, v, "android-library: javapkg: %q is no Java package name (lower-case, dotted)", s)
			}
			a.Javapkg = s
		case "androidapi":
			n, err := integer(ReleasePath, v, "android-library: androidapi")
			if err != nil {
				return err
			}
			if n < MinAndroidAPI || n > MaxAndroidAPI {
				return errAt(ReleasePath, v, "android-library: androidapi: %d is outside %d to %d", n, MinAndroidAPI, MaxAndroidAPI)
			}
			a.AndroidAPI = n
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if a.Package == "" || a.Javapkg == "" || a.AndroidAPI == 0 {
		return nil, errAt(ReleasePath, v, "android-library: names package, javapkg and androidapi, %s", example)
	}
	return a, nil
}
