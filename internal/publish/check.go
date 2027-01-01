package publish

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/strict"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// The check of the release's files (CheckMain): with no token, it reads
// the release directory as data, holds every file to the manifest, and
// copies what passes into the container's own directory for the token
// stage. It refuses, naming the file:
//   - a file the manifest does not name, or a missing one;
//   - a link, a directory or anything but a regular file;
//   - a file over its cap;
//   - a package whose coordinates or version, inside it, are not the
//     manifest's (the pom, pom.properties in the jar, package.json in the
//     tarball, the module path and version of the Go zip and go.mod);
//   - an archive entry that leaves its root, a link inside a tarball, a Go
//     zip entry outside module@version/ or a file the tag does not hold.

// noFollow opens a file only when it is no link, and never waits for the
// other end of a named pipe (tool.NoBlock).
const noFollow = syscall.O_NOFOLLOW | tool.NoBlock

// capOf is the most a release file may hold, by its suffix.
func capOf(name string) int64 {
	if strings.HasSuffix(name, ".sbom.json") {
		return 64 << 20
	}
	switch path.Ext(name) {
	case ".jar", ".aar", ".tgz", ".zip", ".bin":
		return 512 << 20
	case ".apk":
		// The apk store's default QITS_ARTIFACTS_APK_MAX_SIZE.
		return 256 << 20
	case ".pom":
		return 4 << 20
	case ".mod":
		return 1 << 20
	case ".info":
		return 4 << 10
	}
	return 0
}

// Checked is one artifact that passed: its files' SHA-256 and its content
// hash.
type Checked struct {
	ID          string            `json:"id"`
	Files       map[string]string `json:"files"`
	ContentHash string            `json:"contentHash"`
}

// Check holds the files in dir (the release directory) to m and copies
// them into out. It answers each artifact's digests. A docs site in refs
// (refsOf) has no staged file: its list is written into out.
func Check(dir *os.Root, m Manifest, refs map[string][]docsFile, out string) ([]Checked, error) {
	want := map[string]bool{}
	for _, a := range m.Artifacts {
		if len(refs[a.ID]) > 0 {
			continue
		}
		for _, f := range FilesOf(a) {
			want[f] = true
		}
	}
	if m.ContractDocs != nil {
		want[contractDocsStagedFile] = true
	}
	d, err := dir.Open(".")
	if err != nil {
		return nil, fmt.Errorf("the release directory cannot be read: %v", err)
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return nil, fmt.Errorf("the release directory cannot be listed: %v", err)
	}
	slices.Sort(names)
	for _, n := range names {
		if !want[n] {
			return nil, fmt.Errorf("the release directory holds %s, which the release does not declare", n)
		}
	}
	read := map[string][]byte{}
	for f := range want {
		b, err := readRegular(dir, f, capOf(f))
		if err != nil {
			return nil, err
		}
		read[f] = b
	}
	var checked []Checked
	for _, a := range m.Artifacts {
		if files := refs[a.ID]; len(files) > 0 {
			c, err := checkRefs(a, files, out)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %v", a.Type, a.Name, err)
			}
			checked = append(checked, c)
			continue
		}
		hash, err := checkArtifact(a, m, read)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %v", a.Type, a.Name, err)
		}
		c := Checked{ID: a.ID, Files: map[string]string{}, ContentHash: hash}
		for _, f := range FilesOf(a) {
			sum := sha256.Sum256(read[f])
			c.Files[f] = hex.EncodeToString(sum[:])
			if err := os.WriteFile(path.Join(out, f), read[f], 0o600); err != nil {
				return nil, fmt.Errorf("%s cannot be copied: %v", f, err)
			}
		}
		checked = append(checked, c)
	}
	if m.ContractDocs != nil {
		b := read[contractDocsStagedFile]
		if err := checkContractDocs(m.ContractDocs, b); err != nil {
			return nil, fmt.Errorf("contract-docs %s: %v", m.ContractDocs.Application, err)
		}
		sum := sha256.Sum256(b)
		digest := hex.EncodeToString(sum[:])
		if err := os.WriteFile(path.Join(out, contractDocsStagedFile), b, 0o600); err != nil {
			return nil, fmt.Errorf("%s cannot be copied: %v", contractDocsStagedFile, err)
		}
		checked = append(checked, Checked{
			ID:          ContractDocsID,
			Files:       map[string]string{contractDocsStagedFile: digest},
			ContentHash: "sha256:" + digest,
		})
	}
	return checked, nil
}

// readRegular reads name of dir: a regular file, not a link, at most max
// bytes. The file it opens must be the one it looked at.
func readRegular(dir *os.Root, name string, max int64) ([]byte, error) {
	info, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("the release directory has no %s", name)
	}
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read: %v", name, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file (%s)", name, info.Mode().Type())
	}
	if info.Size() > max {
		return nil, fmt.Errorf("%s is %d bytes, more than its cap of %d", name, info.Size(), max)
	}
	f, err := dir.OpenFile(name, os.O_RDONLY|noFollow, 0)
	if err != nil {
		return nil, fmt.Errorf("%s cannot be opened: %v", name, err)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return nil, fmt.Errorf("%s changed while it was read", name)
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read: %v", name, err)
	}
	if int64(len(b)) > max {
		return nil, fmt.Errorf("%s is more than its cap of %d bytes", name, max)
	}
	return b, nil
}

// checkArtifact holds one artifact's files to the manifest and answers its
// content hash.
func checkArtifact(a Artifact, m Manifest, read map[string][]byte) (string, error) {
	var sbom []byte
	if a.Sbom != "" || a.hasGeneratedSbom() {
		sbom = read[a.ID+".sbom.json"]
		if err := checkSbom(sbom); err != nil {
			return "", err
		}
		if a.hasGeneratedSbom() {
			want, err := contractSbom(a, m)
			if err != nil {
				return "", err
			}
			if !bytes.Equal(sbom, want) {
				return "", errors.New("contract SBOM does not match generated CycloneDX document")
			}
		}
	}
	if a.ContractKind != "" {
		switch a.Type {
		case TypeMaven:
			return checkContractMaven(a, m.Version, read[a.ID+".pom"], read[a.ID+".jar"])
		case TypeNpm:
			return checkContractNpm(a, m.Version, read[a.ID+".tgz"])
		case TypeGo:
			return checkContractGo(a, m.GoVersion, read[a.ID+".zip"], read[a.ID+".mod"], read[a.ID+".info"])
		}
	}
	switch a.Type {
	case TypeMaven:
		if a.Packaging == PackagingAar {
			return checkAar(a, m.Version, read[a.ID+".pom"], read[a.ID+".aar"], sbom)
		}
		return checkMaven(a, m.Version, read[a.ID+".pom"], read[a.ID+".jar"], sbom)
	case TypeNpm:
		return checkNpm(a, m.Version, read[a.ID+".tgz"], sbom)
	case TypeGo:
		return checkGo(a, m.GoVersion, read[a.ID+".zip"], read[a.ID+".mod"], read[a.ID+".info"], sbom)
	case TypeDaemon:
		return checkDaemon(a, read)
	case TypeDocs:
		return checkDocs(a, read)
	case TypeApk:
		return checkApk(a, read)
	}
	return "", fmt.Errorf("the type %q is not published", a.Type)
}

func checkSbom(data []byte) error {
	v, err := decode(data)
	if err != nil {
		return fmt.Errorf("the SBOM is not JSON: %v", err)
	}
	doc, _ := v.(map[string]any)
	if format, _ := textOf(doc, "bomFormat"); format != "CycloneDX" {
		return errors.New("the SBOM is not a CycloneDX document")
	}
	_, err = sbomLines(data)
	return err
}

// checkMaven: the pom names the coordinates and the version; the jar's
// pom.properties says the same.
func checkMaven(a Artifact, version string, pom, jar, sbom []byte) (string, error) {
	if sum := sha256.Sum256(pom); hex.EncodeToString(sum[:]) != a.Tag["pom.xml"] {
		return "", fmt.Errorf("the pom is not the tag's %s", path.Join(a.Path, "pom.xml"))
	}
	group, artifact, _ := strings.Cut(a.Name, ":")
	g, art, v, err := pomCoordinates(pom)
	if err != nil {
		return "", err
	}
	if g != group || art != artifact || v != version {
		return "", fmt.Errorf("the pom names %s:%s:%s, and the release is %s:%s", g, art, v, a.Name, version)
	}
	if err := consumablePom(pom); err != nil {
		return "", err
	}
	entries, err := readZip(jar)
	if err != nil {
		return "", fmt.Errorf("the jar: %v", err)
	}
	props := "META-INF/maven/" + group + "/" + artifact + "/pom.properties"
	i := slices.IndexFunc(entries, func(e entry) bool { return e.name == props })
	if i < 0 {
		return "", fmt.Errorf("the jar holds no %s, so it says no version", props)
	}
	p := properties(entries[i].data)
	if p["groupId"] != group || p["artifactId"] != artifact || p["version"] != version {
		return "", fmt.Errorf("the jar's pom.properties names %s:%s:%s, and the release is %s:%s", p["groupId"], p["artifactId"], p["version"], a.Name, version)
	}
	return MavenHashWithOptions(entries, sbom, a.Include, nil)
}

// checkAar: for android-library (qits-4185), the pom is the one the service
// made for the release (AarPom); for kotlin-android-library (qits-6157,
// GradlePom), the pom was generated by Gradle and must name the declared
// coordinates, version, <packaging>aar</packaging>, and be consumable by
// Maven. The .aar is an Android library archive: a zip holding
// AndroidManifest.xml and classes.jar. An .aar holds no pom.properties, so
// the pom alone says the version.
func checkAar(a Artifact, version string, pom, aar, sbom []byte) (string, error) {
	if a.GradlePom {
		group, artifact, _ := strings.Cut(a.Name, ":")
		g, art, v, err := pomCoordinates(pom)
		if err != nil {
			return "", err
		}
		if g != group || art != artifact || v != version {
			return "", fmt.Errorf("the pom names %s:%s:%s, and the release is %s:%s", g, art, v, a.Name, version)
		}
		raw, err := parseRawPom(pom)
		if err != nil {
			return "", fmt.Errorf("the pom is not well-formed XML: %v", err)
		}
		if strings.TrimSpace(raw.Packaging) != PackagingAar {
			return "", fmt.Errorf("the pom declares packaging %q, want %q", strings.TrimSpace(raw.Packaging), PackagingAar)
		}
		if err := consumablePom(pom); err != nil {
			return "", err
		}
	} else {
		if !bytes.Equal(pom, AarPom(a.Name, version)) {
			return "", errors.New("the pom is not the one the platform makes for this .aar")
		}
		if sum := sha256.Sum256(pom); hex.EncodeToString(sum[:]) != a.Tag["pom.xml"] {
			return "", errors.New("the pom is not the manifest's")
		}
	}
	entries, err := readZip(aar)
	if err != nil {
		return "", fmt.Errorf("the .aar: %v", err)
	}
	for _, name := range []string{"AndroidManifest.xml", "classes.jar"} {
		if !slices.ContainsFunc(entries, func(e entry) bool { return e.name == name && !e.dir }) {
			return "", fmt.Errorf("the .aar holds no %s, so it is no Android library", name)
		}
	}
	return MavenHashWithOptions(entries, sbom, nil, nil)
}

// pomCoordinates reads a pom's own coordinates with a strict decoder:
// project/groupId (else the parent's), artifactId and version.
func pomCoordinates(pom []byte) (group, artifact, version string, err error) {
	d := xml.NewDecoder(bytes.NewReader(pom))
	d.Strict = true
	var stack []string
	var text strings.Builder
	var parentGroup, parentVersion string
	seen := map[string]bool{}
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", "", "", fmt.Errorf("the pom is not well-formed XML: %v", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			stack = append(stack, t.Name.Local)
			text.Reset()
		case xml.CharData:
			text.Write(t)
		case xml.Directive:
			return "", "", "", errors.New("the pom holds a DOCTYPE or another directive")
		case xml.EndElement:
			value := strings.TrimSpace(text.String())
			at := strings.Join(stack, "/")
			switch at {
			case "project/groupId", "project/artifactId", "project/version", "project/parent/groupId", "project/parent/version":
				if seen[at] {
					return "", "", "", fmt.Errorf("the pom declares %s twice", at)
				}
				seen[at] = true
			}
			switch at {
			case "project/groupId":
				group = value
			case "project/artifactId":
				artifact = value
			case "project/version":
				version = value
			case "project/parent/groupId":
				parentGroup = value
			case "project/parent/version":
				parentVersion = value
			}
			stack = stack[:len(stack)-1]
			text.Reset()
		}
	}
	if group == "" {
		group = parentGroup
	}
	if version == "" {
		version = parentVersion
	}
	return group, artifact, version, nil
}

// properties reads a .properties file's key=value lines.
func properties(data []byte) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == '!' {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			k = strings.TrimSpace(k)
			if _, twice := out[k]; twice {
				// A key twice is ambiguous: it matches nothing.
				v = "\x00 twice"
			}
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

// checkNpm: every entry is under package/, package.json names the package
// and the version, and it is not private.
func checkNpm(a Artifact, version string, tgz, sbom []byte) (string, error) {
	entries, err := readTarGz(tgz)
	if err != nil {
		return "", fmt.Errorf("the tarball: %v", err)
	}
	var manifest []byte
	for _, e := range entries {
		if e.name != "package" && !strings.HasPrefix(e.name, "package/") {
			return "", fmt.Errorf("the tarball's entry %q is not under package/", e.name)
		}
		if e.name == "package/package.json" {
			manifest = e.data
		}
	}
	if manifest == nil {
		return "", errors.New("the tarball holds no package/package.json")
	}
	var pkg struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Private bool   `json:"private"`
	}
	if err := strict.JSON(manifest); err != nil {
		return "", fmt.Errorf("the tarball's package.json is refused: %v", err)
	}
	if err := json.Unmarshal(manifest, &pkg); err != nil {
		return "", fmt.Errorf("the tarball's package.json is not JSON: %v", err)
	}
	if pkg.Name != a.Name || pkg.Version != version || pkg.Private {
		return "", fmt.Errorf("the tarball's package.json names %s@%s (private %v), and the release is %s@%s", pkg.Name, pkg.Version, pkg.Private, a.Name, version)
	}
	var files []entry
	for _, e := range entries {
		if !e.dir {
			files = append(files, e)
		}
	}
	return NpmHashWithOptions(files, sbom, a.Include)
}

// checkGo: every zip entry is a file under module@version/, the files are
// exactly the module's at the tag, go.mod declares the module and is the
// .mod, and the .info names the version.
func checkGo(a Artifact, goVersion string, zip, mod, info, sbom []byte) (string, error) {
	entries, err := readZip(zip)
	if err != nil {
		return "", fmt.Errorf("the module zip: %v", err)
	}
	prefix := a.Module + "@" + goVersion + "/"
	var names []string
	var goMod []byte
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.name, prefix)
		if !ok || e.dir || rest == "" {
			return "", fmt.Errorf("the module zip's entry %q is no file under %s", e.name, prefix)
		}
		names = append(names, rest)
		if sum := sha256.Sum256(e.data); hex.EncodeToString(sum[:]) != a.Tag[rest] {
			return "", fmt.Errorf("the module zip's %s is not the tag's", rest)
		}
		if rest == "go.mod" {
			goMod = e.data
		}
	}
	slices.Sort(names)
	if !slices.Equal(names, a.Files) {
		return "", fmt.Errorf("the module zip holds %d file(s) and the module has %d at the tag; they differ", len(names), len(a.Files))
	}
	if module := ModulePath(goMod); module != a.Module {
		return "", fmt.Errorf("the module zip's go.mod declares %q, and the release is %s", module, a.Module)
	}
	if !bytes.Equal(goMod, mod) {
		return "", errors.New("the .mod is not the module zip's go.mod")
	}
	var i struct {
		Version string
		Time    string
	}
	if err := json.Unmarshal(info, &i); err != nil || i.Version != goVersion {
		return "", fmt.Errorf("the .info does not name %s", goVersion)
	}
	if _, err := time.Parse(time.RFC3339, i.Time); err != nil {
		return "", errors.New("the .info's Time is not a time")
	}
	return GoHash(entries, sbom)
}

// ModulePath is the module directive of a go.mod, unquoted; "" for none.
func ModulePath(goMod []byte) string {
	for _, line := range strings.Split(string(goMod), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "module"); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\t') {
			rest, _, _ = strings.Cut(strings.TrimSpace(rest), "//")
			return strings.Trim(strings.TrimSpace(rest), "\"`")
		}
	}
	return ""
}

// consumablePom refuses a pom Maven would reject as a dependency's
// (qits-3888): every dependency it lists names a version, or the pom has a
// <parent> or a dependencyManagement that can supply one (an entry for it,
// or an imported BOM), and a version's placeholder is one the pom or its
// parent can define. Maven drops every transitive dependency of an artifact
// whose pom it rejects, so each consumer that bumps onto it breaks.
func consumablePom(pom []byte) error {
	p, err := parseRawPom(pom)
	if err != nil {
		return fmt.Errorf("the pom is not well-formed XML: %v", err)
	}
	props := map[string]bool{}
	for _, e := range p.Properties.Entries {
		props[e.Key] = true
	}
	managed, imports := map[string]bool{}, false
	if p.DepMgmt != nil {
		for _, d := range p.DepMgmt.Dependencies {
			if strings.TrimSpace(d.Scope) == "import" {
				imports = true
			}
			managed[strings.TrimSpace(d.GroupID)+":"+strings.TrimSpace(d.ArtifactID)] = true
		}
	}
	var bad []string
	for _, d := range p.Dependencies {
		ga := strings.TrimSpace(d.GroupID) + ":" + strings.TrimSpace(d.ArtifactID)
		v := strings.TrimSpace(d.Version)
		switch {
		case p.Parent != nil:
		case v == "" && !managed[ga] && !imports:
			bad = append(bad, ga+" (no version)")
		case strings.Contains(v, "${"):
			for _, key := range placeholders(v) {
				if !props[key] && !strings.HasPrefix(key, "project.") && !strings.HasPrefix(key, "pom.") {
					bad = append(bad, ga+" ("+v+")")
					break
				}
			}
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("the pom lists %s, and nothing in it supplies a version: Maven rejects it, so it is not published", strings.Join(bad, ", "))
	}
	return nil
}

// placeholders are the ${...} keys s names.
func placeholders(s string) []string {
	var out []string
	for {
		i := strings.Index(s, "${")
		if i < 0 {
			return out
		}
		j := strings.IndexByte(s[i+2:], '}')
		if j < 0 {
			return append(out, s[i+2:])
		}
		out = append(out, s[i+2:i+2+j])
		s = s[i+2+j+1:]
	}
}
