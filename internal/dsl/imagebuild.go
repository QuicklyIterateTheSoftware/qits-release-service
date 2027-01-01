package dsl

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// The build of a docker artifact (qits-3883; docs/release-dsl.md, "Image
// builds"). A docker artifact of release.yml may say how its image is built
// in a build: map; qits-release reads it and builds the image in a
// platform-owned IMAGE_BUILD lease from it. Every key is optional; a key it
// does not know, or a value it cannot use, refuses the file.

// ImageDecl is one docker artifact of release.yml.
type ImageDecl struct {
	// Name is the image, e.g. qits/qits-system-runner.
	Name string
	// Sbom is the artifact's declared sbom: path, "" for none.
	Sbom string
	// Build is its build: map; nil when it declares none.
	Build *ImageBuildDecl
}

// ImageBuildDecl is a docker artifact's build: map.
type ImageBuildDecl struct {
	// Dockerfile is the Dockerfile's repo-relative path; "" for the default.
	Dockerfile string
	// Target is the stage pushed; "" for the last.
	Target string
	// Check are targets built without a push before the image's push
	// build; any that fails fails the image.
	Check []string
	// Args are the Dockerfile build args, with ${QITS_DOMAIN}, ${VERSION}
	// and ${IMAGE:<name>} unsubstituted (SubstituteArgs).
	Args map[string]string
	// Latest also pushes :latest, as a tag of the same build.
	Latest bool
	// SbomTarget is the stage exported after the push into the directory of
	// the artifact's sbom: path; the file there is the image's SBOM.
	SbomTarget string
	// Central is "direct" when the build resolves Maven Central itself, not
	// through the node's mirror.
	Central string
	// MemoryMB and TimeoutSeconds size the build lease; 0 for the default.
	MemoryMB, TimeoutSeconds int
	// KeepTimestamps is rewrite-timestamp: false (qits-5243): the image is
	// exported with the times its layers' files have.
	KeepTimestamps bool
	// RuntimePackages are RPM package names installed into the shared
	// go-service runtime image (qits-3026: QITS_RUNTIME_PACKAGES).
	RuntimePackages []string
	// RuntimeDirs are "<abs-path>:<octal-mode>" directories created in the
	// shared go-service runtime image, owned by 1001:root (qits-3026:
	// QITS_RUNTIME_DIRS).
	RuntimeDirs []string
	// VersionVar is the Go -ldflags -X symbol stamped with the release version
	// by the shared go-service Dockerfile (qits-3026: QITS_VERSION_VAR).
	VersionVar string
}

// HasGoServiceOptions says whether the build declares any option for the
// shared go-service Dockerfile (qits-3026).
func (b *ImageBuildDecl) HasGoServiceOptions() bool {
	return b != nil && (len(b.RuntimePackages) > 0 || len(b.RuntimeDirs) > 0 || b.VersionVar != "")
}

// RewriteTimestampKey is the build: key KeepTimestamps is read from.
const RewriteTimestampKey = "rewrite-timestamp"

// CentralDirect is the one value of central:.
const CentralDirect = "direct"

// CentralArg is the build arg central: direct sets empty: an explicit build
// arg keeps the runner from injecting the node mirror's Central.
const CentralArg = "QITS_MAVEN_CENTRAL_URL"

// SbomDir is where the build's sbom-target export writes: the directory of
// the artifact's sbom: path, relative to the release's worktree.
func (d ImageDecl) SbomDir() string { return path.Dir(d.Sbom) }

// ImageRefs are the images the build's args name with ${IMAGE:<name>}, in
// order, each once.
func (b *ImageBuildDecl) ImageRefs() []string {
	if b == nil {
		return nil
	}
	keys := make([]string, 0, len(b.Args))
	for k := range b.Args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		for _, s := range substitutions(b.Args[k]) {
			if name, ok := strings.CutPrefix(s, "IMAGE:"); ok && !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}

// BuildArgs are the build's args with their substitutions made for a
// release at version on domain, plus what central: and go-service build
// options add.
func (b *ImageBuildDecl) BuildArgs(domain, version string) map[string]string {
	if b == nil {
		return nil
	}
	out := map[string]string{}
	for k, v := range b.Args {
		out[k] = SubstituteArgs(v, domain, version)
	}
	if b.Central == CentralDirect {
		out[CentralArg] = ""
	}
	if len(b.RuntimePackages) > 0 {
		out[GoServiceRuntimePackagesArg] = strings.Join(b.RuntimePackages, " ")
	}
	if len(b.RuntimeDirs) > 0 {
		out[GoServiceRuntimeDirsArg] = strings.Join(b.RuntimeDirs, " ")
	}
	if b.VersionVar != "" {
		out[GoServiceVersionVarArg] = b.VersionVar
		if version != "" {
			if _, explicit := b.Args[GoServiceVersionArg]; !explicit {
				out[GoServiceVersionArg] = version
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SubstituteArgs makes the substitutions of one build arg value:
// ${QITS_DOMAIN} is domain, ${VERSION} is version and ${IMAGE:<name>} is
// registry.qits.<domain>/<name>:<version>, the image this release pushes.
// The value was checked by ReadImages; anything else is left as it is.
func SubstituteArgs(v, domain, version string) string {
	var out strings.Builder
	for {
		i := strings.Index(v, "${")
		if i < 0 {
			out.WriteString(v)
			return out.String()
		}
		end := strings.IndexByte(v[i:], '}')
		if end < 0 {
			out.WriteString(v)
			return out.String()
		}
		out.WriteString(v[:i])
		body := v[i+2 : i+end]
		switch {
		case body == "QITS_DOMAIN":
			out.WriteString(domain)
		case body == "VERSION":
			out.WriteString(version)
		case strings.HasPrefix(body, "IMAGE:"):
			out.WriteString("registry.qits." + domain + "/" + strings.TrimPrefix(body, "IMAGE:") + ":" + version)
		default:
			out.WriteString(v[i : i+end+1])
		}
		v = v[i+end+1:]
	}
}

// substitutions are the ${…} bodies of v; "" for an unterminated one.
func substitutions(v string) []string {
	var out []string
	for {
		i := strings.Index(v, "${")
		if i < 0 {
			return out
		}
		end := strings.IndexByte(v[i:], '}')
		if end < 0 {
			return append(out, "")
		}
		out = append(out, v[i+2:i+end])
		v = v[i+end+1:]
	}
}

var (
	imageDeclNameRule  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*)*$`)
	imageTargetRule    = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	imageArgKeyRule    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	imagePathRule      = regexp.MustCompile(`^[A-Za-z0-9._/@+-]+$`)
	runtimePackageRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]*$`)
	runtimeDirPathRule = regexp.MustCompile(`^/[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$`)
	runtimeDirModeRule = regexp.MustCompile(`^0[0-7]{3}$`)
	versionVarRule     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*\.[A-Za-z_][A-Za-z0-9_]*$`)
)

// imageBuildKeys are the keys of a build: map.
var imageBuildKeys = []string{"dockerfile", "target", "check", "args", "latest", "sbom-target", "central", "memory-mb", "timeout-seconds", RewriteTimestampKey, "runtime-packages", "runtime-dirs", "version-var"}

// The bounds of a build's lease.
const (
	maxImageBuildMB      = 64000
	maxImageBuildTimeout = 6 * 3600
)

// ReadImages reads the docker artifacts of a release.yml, each with its
// build: map when it declares one, in the order declared. A build: map that
// is wrong refuses the file, saying why.
func ReadImages(content []byte) ([]ImageDecl, error) {
	var doc struct {
		Archetype string      `yaml:"archetype"`
		Artifacts []yaml.Node `yaml:"artifacts"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, &Error{Source: ReleasePath, Msg: "not YAML: " + err.Error()}
	}
	archetype := strings.TrimSpace(doc.Archetype)
	var out []ImageDecl
	for _, node := range doc.Artifacts {
		var head struct {
			Type  string    `yaml:"type"`
			Name  string    `yaml:"name"`
			Sbom  string    `yaml:"sbom"`
			Build yaml.Node `yaml:"build"`
		}
		if node.Kind != yaml.MappingNode || node.Decode(&head) != nil {
			// Not an artifact this reader judges; the others refuse it.
			continue
		}
		typ, name := strings.TrimSpace(head.Type), strings.TrimSpace(head.Name)
		hasBuild := head.Build.Kind != 0
		// Nothing reads the key beside type: and name:, so it is refused
		// there, not ignored (qits-5243).
		if k, _ := mapEntry(&node, RewriteTimestampKey); k != nil {
			return nil, imageErr(k, "the %s artifact %s declares %s: itself; only the build: map of a docker artifact takes it", typ, name, RewriteTimestampKey)
		}
		if typ != "docker" {
			if hasBuild {
				return nil, imageErr(&head.Build, "the %s artifact %s declares build:, which only a docker artifact takes", typ, name)
			}
			continue
		}
		d := ImageDecl{Name: name, Sbom: strings.TrimSpace(head.Sbom)}
		if hasBuild {
			b, err := readImageBuild(d, &head.Build)
			if err != nil {
				return nil, err
			}
			if b.HasGoServiceOptions() && archetype != GoServiceArchetype {
				return nil, imageErr(&head.Build, "the docker artifact %s: build: runtime-packages:, runtime-dirs:, and version-var: are only for archetype: %s (got %q)", d.Name, GoServiceArchetype, archetype)
			}
			d.Build = b
		}
		out = append(out, d)
	}
	if err := checkImageRefs(out); err != nil {
		return nil, err
	}
	return out, nil
}

// mapEntry is the key and the value nodes of key in the map n; nil when n has
// no such key.
func mapEntry(n *yaml.Node, key string) (k, v *yaml.Node) {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i], n.Content[i+1]
		}
	}
	return nil, nil
}

func imageErr(n *yaml.Node, format string, args ...any) error {
	return &Error{Source: ReleasePath, Line: n.Line, Msg: fmt.Sprintf(format, args...)}
}

func readImageBuild(d ImageDecl, n *yaml.Node) (*ImageBuildDecl, error) {
	if n.Kind != yaml.MappingNode {
		return nil, imageErr(n, "the docker artifact %s: build: is not a map; write its keys (%s) under it", d.Name, strings.Join(imageBuildKeys, ", "))
	}
	if !imageDeclNameRule.MatchString(d.Name) {
		return nil, imageErr(n, "the docker artifact %q declares build:, but its name is not an image name (lower-case segments separated by /)", d.Name)
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i].Value; !slices.Contains(imageBuildKeys, k) {
			return nil, imageErr(n.Content[i], "the docker artifact %s: build: has no key %q; it takes %s", d.Name, k, strings.Join(imageBuildKeys, ", "))
		}
	}
	var raw struct {
		Dockerfile      string            `yaml:"dockerfile"`
		Target          string            `yaml:"target"`
		Check           []string          `yaml:"check"`
		Args            map[string]string `yaml:"args"`
		Latest          bool              `yaml:"latest"`
		SbomTarget      string            `yaml:"sbom-target"`
		Central         string            `yaml:"central"`
		MemoryMB        int               `yaml:"memory-mb"`
		TimeoutSeconds  int               `yaml:"timeout-seconds"`
		RuntimePackages []string          `yaml:"runtime-packages"`
		RuntimeDirs     []string          `yaml:"runtime-dirs"`
		VersionVar      string            `yaml:"version-var"`
	}
	if err := n.Decode(&raw); err != nil {
		return nil, imageErr(n, "the docker artifact %s: build: cannot be read: %v (check:, runtime-packages:, runtime-dirs: are lists of strings, args: a map of strings, latest: true or false, memory-mb and timeout-seconds numbers)", d.Name, err)
	}
	b := &ImageBuildDecl{
		Dockerfile: raw.Dockerfile, Target: raw.Target, Check: raw.Check, Args: raw.Args, Latest: raw.Latest,
		SbomTarget: raw.SbomTarget, Central: raw.Central, MemoryMB: raw.MemoryMB, TimeoutSeconds: raw.TimeoutSeconds,
		RuntimePackages: raw.RuntimePackages, RuntimeDirs: raw.RuntimeDirs, VersionVar: raw.VersionVar,
	}
	if _, v := mapEntry(n, RewriteTimestampKey); v != nil {
		// The value itself is judged: Decode takes null and yes too.
		var rewrite bool
		if v.Kind != yaml.ScalarNode || v.Tag != "!!bool" || v.Decode(&rewrite) != nil {
			return nil, imageErr(v, "the docker artifact %s: build: %s: is true or false", d.Name, RewriteTimestampKey)
		}
		b.KeepTimestamps = !rewrite
	}
	if b.Dockerfile != "" {
		if why := repoPathProblem(b.Dockerfile); why != "" {
			return nil, imageErr(n, "the docker artifact %s: build: dockerfile: %q is %s", d.Name, b.Dockerfile, why)
		}
	}
	if b.Target != "" && !imageTargetRule.MatchString(b.Target) {
		return nil, imageErr(n, "the docker artifact %s: build: target: %q is no Dockerfile stage name ([A-Za-z0-9._-])", d.Name, b.Target)
	}
	for i, c := range b.Check {
		if !imageTargetRule.MatchString(c) {
			return nil, imageErr(n, "the docker artifact %s: build: check: %q is no Dockerfile stage name ([A-Za-z0-9._-])", d.Name, c)
		}
		if slices.Contains(b.Check[:i], c) {
			return nil, imageErr(n, "the docker artifact %s: build: check: names %s twice", d.Name, c)
		}
	}
	keys := make([]string, 0, len(b.Args))
	for k := range b.Args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := b.Args[k]
		if !imageArgKeyRule.MatchString(k) {
			return nil, imageErr(n, "the docker artifact %s: build: args: %q is no build arg name ([A-Za-z_][A-Za-z0-9_]*)", d.Name, k)
		}
		if strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return nil, imageErr(n, "the docker artifact %s: build: args: %s holds a control character", d.Name, k)
		}
		for _, s := range substitutions(v) {
			switch {
			case s == "QITS_DOMAIN", s == "VERSION":
			case strings.HasPrefix(s, "IMAGE:") && imageDeclNameRule.MatchString(strings.TrimPrefix(s, "IMAGE:")):
			default:
				return nil, imageErr(n, "the docker artifact %s: build: args: %s says ${%s}; the substitutions are ${QITS_DOMAIN}, ${VERSION} and ${IMAGE:<a docker artifact of this release.yml>}", d.Name, k, s)
			}
		}
	}
	if b.SbomTarget != "" {
		if !imageTargetRule.MatchString(b.SbomTarget) {
			return nil, imageErr(n, "the docker artifact %s: build: sbom-target: %q is no Dockerfile stage name ([A-Za-z0-9._-])", d.Name, b.SbomTarget)
		}
		if d.Sbom == "" {
			return nil, imageErr(n, "the docker artifact %s: build: sbom-target: needs the artifact's sbom:, the file the export writes", d.Name)
		}
		if why := repoPathProblem(d.Sbom); why != "" {
			return nil, imageErr(n, "the docker artifact %s: sbom: %q is %s", d.Name, d.Sbom, why)
		}
		if !strings.HasSuffix(d.Sbom, ".json") {
			return nil, imageErr(n, "the docker artifact %s: sbom: %q is no JSON file", d.Name, d.Sbom)
		}
		if path.Dir(d.Sbom) == "." {
			return nil, imageErr(n, "the docker artifact %s: sbom: %q is at the worktree's root; sbom-target: exports into a directory of its own, so name one (out/sbom.json)", d.Name, d.Sbom)
		}
	}
	switch b.Central {
	case "":
	case CentralDirect:
		if _, ok := b.Args[CentralArg]; ok {
			return nil, imageErr(n, "the docker artifact %s: build: says central: direct and args: %s; central: direct sets it empty, so write one or the other", d.Name, CentralArg)
		}
	default:
		return nil, imageErr(n, "the docker artifact %s: build: central: %q; the one value is direct", d.Name, b.Central)
	}
	if b.MemoryMB < 0 || b.MemoryMB > maxImageBuildMB {
		return nil, imageErr(n, "the docker artifact %s: build: memory-mb: %d is not between 1 and %d", d.Name, b.MemoryMB, maxImageBuildMB)
	}
	if b.TimeoutSeconds < 0 || b.TimeoutSeconds > maxImageBuildTimeout {
		return nil, imageErr(n, "the docker artifact %s: build: timeout-seconds: %d is not between 1 and %d", d.Name, b.TimeoutSeconds, maxImageBuildTimeout)
	}
	if b.Dockerfile != "" && b.HasGoServiceOptions() {
		return nil, imageErr(n, "the docker artifact %s: build: cannot combine dockerfile: with runtime-packages:, runtime-dirs:, or version-var:; those options belong to the shared go-service Dockerfile", d.Name)
	}
	for i, pkg := range b.RuntimePackages {
		if !runtimePackageRule.MatchString(pkg) {
			return nil, imageErr(n, "the docker artifact %s: build: runtime-packages: %q is no RPM package name ([A-Za-z0-9][A-Za-z0-9._+-]*)", d.Name, pkg)
		}
		if slices.Contains(b.RuntimePackages[:i], pkg) {
			return nil, imageErr(n, "the docker artifact %s: build: runtime-packages: names %s twice", d.Name, pkg)
		}
	}
	if len(b.RuntimePackages) > 0 {
		if _, ok := b.Args[GoServiceRuntimePackagesArg]; ok {
			return nil, imageErr(n, "the docker artifact %s: build: says runtime-packages: and args: %s; runtime-packages: sets it, so write one or the other", d.Name, GoServiceRuntimePackagesArg)
		}
	}
	seenDirs := make([]string, 0, len(b.RuntimeDirs))
	for _, spec := range b.RuntimeDirs {
		dir, mode, ok := strings.Cut(spec, ":")
		if !ok || strings.Contains(mode, ":") || dir == "/" || path.Clean(dir) != dir || !runtimeDirPathRule.MatchString(dir) || !runtimeDirModeRule.MatchString(mode) {
			return nil, imageErr(n, "the docker artifact %s: build: runtime-dirs: %q must be <abs-path>:<4-digit-octal-mode> (for example /data:0770)", d.Name, spec)
		}
		if slices.Contains(seenDirs, dir) {
			return nil, imageErr(n, "the docker artifact %s: build: runtime-dirs: names %s twice", d.Name, dir)
		}
		seenDirs = append(seenDirs, dir)
	}
	if len(b.RuntimeDirs) > 0 {
		if _, ok := b.Args[GoServiceRuntimeDirsArg]; ok {
			return nil, imageErr(n, "the docker artifact %s: build: says runtime-dirs: and args: %s; runtime-dirs: sets it, so write one or the other", d.Name, GoServiceRuntimeDirsArg)
		}
	}
	if b.VersionVar != "" {
		if !versionVarRule.MatchString(b.VersionVar) || strings.Contains(b.VersionVar, "..") || strings.Contains(b.VersionVar, "//") {
			return nil, imageErr(n, "the docker artifact %s: build: version-var: %q is no Go -ldflags -X symbol path (for example main.Version or pkg/path.Version)", d.Name, b.VersionVar)
		}
		if _, ok := b.Args[GoServiceVersionVarArg]; ok {
			return nil, imageErr(n, "the docker artifact %s: build: says version-var: and args: %s; version-var: sets it, so write one or the other", d.Name, GoServiceVersionVarArg)
		}
	}
	return b, nil
}

// repoPathProblem says what is wrong with p as a clean path of a file in the
// repository, "" when nothing is.
func repoPathProblem(p string) string {
	parts := strings.Split(p, "/")
	switch {
	case path.IsAbs(p):
		return "an absolute path; write it relative to the repository"
	case path.Clean(p) != p || slices.Contains(parts, "..") || slices.Contains(parts, "."):
		return "not a clean path inside the repository"
	case !imagePathRule.MatchString(p):
		return "a path with characters a build lease does not take ([A-Za-z0-9._/@+-])"
	case parts[0] == ".git":
		return "a path inside .git"
	}
	return ""
}

// checkImageRefs holds every ${IMAGE:<name>} to a docker artifact of the
// same file, other than its own, and refuses a cycle: an image is built
// after each image it names.
func checkImageRefs(images []ImageDecl) error {
	byName := map[string]ImageDecl{}
	for _, d := range images {
		byName[d.Name] = d
	}
	for _, d := range images {
		for _, ref := range d.Build.ImageRefs() {
			if ref == d.Name {
				return &Error{Source: ReleasePath, Msg: fmt.Sprintf("the docker artifact %s names itself in ${IMAGE:%s}; an image cannot be built from itself", d.Name, ref)}
			}
			if _, ok := byName[ref]; !ok {
				return &Error{Source: ReleasePath, Msg: fmt.Sprintf("the docker artifact %s names ${IMAGE:%s}, which is no docker artifact of this release.yml", d.Name, ref)}
			}
		}
	}
	if cycle := ImageCycle(images); cycle != nil {
		return &Error{Source: ReleasePath, Msg: "the docker artifacts name each other in a cycle through ${IMAGE:…}: " + strings.Join(cycle, " → ")}
	}
	return nil
}

// ImageCycle is a cycle of ${IMAGE:} references among images, as the names
// along it with the first repeated at the end; nil when there is none.
func ImageCycle(images []ImageDecl) []string {
	refs := map[string][]string{}
	for _, d := range images {
		refs[d.Name] = d.Build.ImageRefs()
	}
	const (
		unseen = iota
		onPath
		done
	)
	state := map[string]int{}
	var stack []string
	var visit func(string) []string
	visit = func(n string) []string {
		state[n] = onPath
		stack = append(stack, n)
		for _, m := range refs[n] {
			switch state[m] {
			case onPath:
				i := slices.Index(stack, m)
				return append(slices.Clone(stack[i:]), m)
			case unseen:
				if c := visit(m); c != nil {
					return c
				}
			}
		}
		stack = stack[:len(stack)-1]
		state[n] = done
		return nil
	}
	for _, d := range images {
		if state[d.Name] == unseen {
			if c := visit(d.Name); c != nil {
				return c
			}
		}
	}
	return nil
}
