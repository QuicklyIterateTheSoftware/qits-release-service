package publish

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/parity"
	"qits.wohlben.eu/qits-release-service/internal/strict"
)

// declareContracts parses release.yml's contracts: section into contract
// packages (golden-masters, pacts), contract-docs (@contracts/<app>), and
// routes (@routes/<app>). mirror is contracts.mirror, nil when none is
// declared.
func declareContracts(m *Manifest, raw map[string]any, tree []string, repoName, goModulePrefix string, mirror *parity.Mirror, nextID *int, blocked *[]Blocked) error {
	app := text(raw["application"])
	excluded, err := excludedCallsPath(raw, tree)
	if err != nil {
		return err
	}
	gmRaw, gmDeclared := raw["golden-masters"]
	gmDeclared = gmDeclared && gmRaw != nil
	if gmDeclared {
		gmMap, _ := gmRaw.(map[string]any)
		from := strings.TrimSuffix(text(gmMap["from"]), "/")
		pkgs := stringSlice(gmMap["packages"])
		if app == "" || len(pkgs) == 0 || from == "" {
			*blocked = append(*blocked, Blocked{"contracts", "golden-masters", ContractsBlocked})
		} else {
			if !contractAppRule.MatchString(app) || !cleanPath(from) {
				return fmt.Errorf("release.yml's contracts.golden-masters names an invalid application or path: %q %q", app, from)
			}
			files := treeUnder(tree, from)
			if len(files) == 0 {
				return fmt.Errorf("release.yml's contracts.golden-masters from %q holds no files at the tag", from)
			}
			cdocs, err := contractDocsSpec(raw, tree, app, excluded, mirror)
			if err != nil {
				return err
			}
			cdocs.From, cdocs.Files = from, files
			for _, eco := range pkgs {
				coord := contractCoordinate(ContractKindGoldenMasters, app, "", eco)
				if coord == "" {
					return fmt.Errorf("release.yml's contracts.golden-masters names unknown ecosystem %q", eco)
				}
				id := fmt.Sprintf("a%d", *nextID)
				*nextID++
				a := Artifact{
					ID:           id,
					Type:         eco,
					Name:         coord,
					Path:         from,
					IfChanged:    true,
					ContractKind: ContractKindGoldenMasters,
					ContractApp:  app,
					NoMainTag:    eco == TypeNpm,
					Files:        files,
				}
				docCoord := coord
				if eco == TypeGo {
					a.Module = goModulePrefix + "/" + coord
					docCoord = a.Module
				}
				m.Artifacts = append(m.Artifacts, a)
				cdocs.Packages = append(cdocs.Packages, ContractDocsPackage{
					ArtifactID: id,
					Ecosystem:  eco,
					Coordinate: docCoord,
				})
			}
			m.ContractDocs = cdocs
		}
	} else if excluded != "" {
		// A consumer-only repository (qits-3877): no golden masters, but
		// the calls it does not make are published all the same. Mirror
		// exclusions alone give no bundle: the landing UI and ui-builder
		// still expect golden masters in one; they ride along in
		// contracts.json when a bundle exists for another reason.
		if app == "" || !contractAppRule.MatchString(app) {
			return fmt.Errorf("release.yml's contracts.excluded needs contracts.application to name its @contracts/<application> bundle, and it is %q", app)
		}
		cdocs, err := contractDocsSpec(raw, tree, app, excluded, mirror)
		if err != nil {
			return err
		}
		m.ContractDocs = cdocs
	}
	if pactsRaw, ok := raw["pacts"]; ok && pactsRaw != nil {
		pactsMap, _ := pactsRaw.(map[string]any)
		owner := repoName
		if owner == "" {
			owner = app
		}
		if owner == "" || !contractAppRule.MatchString(owner) {
			*blocked = append(*blocked, Blocked{"contracts", "pacts", ContractsBlocked})
		} else {
			for _, prov := range slices.Sorted(maps.Keys(pactsMap)) {
				if !contractAppRule.MatchString(prov) {
					return fmt.Errorf("release.yml's contracts.pacts names invalid provider %q", prov)
				}
				pm, _ := pactsMap[prov].(map[string]any)
				pkgs := stringSlice(pm["packages"])
				if len(pkgs) == 0 {
					return fmt.Errorf("release.yml's contracts.pacts.%s declares no packages", prov)
				}
				suffix := "_" + prov + ".json"
				var files []string
				for _, f := range treeUnder(tree, "pacts") {
					if !strings.Contains(f, "/") && strings.HasSuffix(f, suffix) && len(f) > len(suffix) {
						files = append(files, f)
					}
				}
				if len(files) == 0 {
					return fmt.Errorf("release.yml's contracts.pacts.%s matches no pacts/*%s file at the tag", prov, suffix)
				}
				for _, eco := range pkgs {
					coord := contractCoordinate(ContractKindPacts, owner, prov, eco)
					if coord == "" {
						return fmt.Errorf("release.yml's contracts.pacts.%s names unknown ecosystem %q", prov, eco)
					}
					id := fmt.Sprintf("a%d", *nextID)
					*nextID++
					a := Artifact{
						ID:               id,
						Type:             eco,
						Name:             coord,
						Path:             "pacts",
						IfChanged:        true,
						ContractKind:     ContractKindPacts,
						ContractApp:      owner,
						ContractProvider: prov,
						NoMainTag:        eco == TypeNpm,
						Files:            files,
					}
					if eco == TypeGo {
						a.Module = goModulePrefix + "/" + coord
					}
					m.Artifacts = append(m.Artifacts, a)
				}
			}
		}
	}
	if routesRaw, ok := raw["routes"]; ok && routesRaw != nil {
		rm, _ := routesRaw.(map[string]any)
		from := strings.TrimSuffix(text(rm["from"]), "/")
		if app == "" || from == "" || !contractAppRule.MatchString(app) || !cleanPath(from) {
			return fmt.Errorf("release.yml's contracts.routes names invalid application or path: %q %q", app, from)
		}
		id := fmt.Sprintf("a%d", *nextID)
		*nextID++
		m.Artifacts = append(m.Artifacts, Artifact{
			ID:        id,
			Type:      TypeDocs,
			Name:      "@routes/" + app,
			Path:      from,
			IfChanged: true,
			DocsKind:  DocsKindDir,
		})
	}
	return nil
}

// ExcludedCallsFile is the excluded outbound calls' file in a contract
// docs bundle (qits-3877), staged from contracts.excluded.
const ExcludedCallsFile = "excluded-calls.json"

// excludedCallsPath is contracts.excluded: a repository-relative path to
// the committed excluded-calls.json the contract guards write, "" when it
// is not declared. A path that is not a file at the tag is refused.
func excludedCallsPath(raw map[string]any, tree []string) (string, error) {
	v, ok := raw["excluded"]
	if !ok || v == nil {
		return "", nil
	}
	p, isString := v.(string)
	p = strings.TrimSpace(p)
	if !isString || p == "" {
		return "", errors.New("release.yml's contracts.excluded must be the repository-relative path of the excluded calls file, e.g. docs/excluded-calls.json")
	}
	if !cleanPath(p) || p == "." {
		return "", fmt.Errorf("release.yml's contracts.excluded names a path outside its tree: %q", p)
	}
	if !slices.Contains(tree, p) {
		return "", fmt.Errorf("release.yml's contracts.excluded names %q, which is no file at the tag", p)
	}
	return p, nil
}

// contractDocsSpec is the @contracts/<app> bundle's spec without its
// golden masters: entities, database diagrams, and excluded calls.
func contractDocsSpec(raw map[string]any, tree []string, app, excluded string, mirror *parity.Mirror) (*ContractDocsSpec, error) {
	cdocs := &ContractDocsSpec{
		Application: app,
		Files:       []string{},
		Entities:    strings.TrimSuffix(text(raw["entities"]), "/"),
		Database:    strings.TrimSuffix(text(raw["database"]), "/"),
		Excluded:    excluded,
		Packages:    []ContractDocsPackage{},
	}
	if mirror != nil {
		cdocs.Mirror = mirror.Rows()
	}
	if cdocs.Entities != "" && !cleanPath(cdocs.Entities) {
		return nil, fmt.Errorf("release.yml's contracts.entities names a path outside its tree: %q", cdocs.Entities)
	}
	if cdocs.Database != "" {
		if !cleanPath(cdocs.Database) {
			return nil, fmt.Errorf("release.yml's contracts.database names a path outside its tree: %q", cdocs.Database)
		}
		for _, f := range treeUnder(tree, cdocs.Database) {
			if !strings.Contains(f, "/") && strings.HasSuffix(f, ".md") {
				cdocs.DatabaseFiles = append(cdocs.DatabaseFiles, f)
			}
		}
	}
	return cdocs, nil
}

func stringSlice(v any) []string {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, x := range list {
		if s := text(x); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func treeUnder(tree []string, dir string) []string {
	prefix := dir + "/"
	if dir == "." {
		prefix = ""
	}
	var out []string
	for _, p := range tree {
		if strings.HasPrefix(p, prefix) {
			rel := strings.TrimPrefix(p, prefix)
			if rel != "" {
				out = append(out, rel)
			}
		}
	}
	slices.Sort(out)
	return out
}

// Contract kinds published from release.yml's contracts: section (qits-3379).
const (
	ContractKindGoldenMasters = "golden-masters"
	ContractKindPacts         = "pacts"
)

// ContractDocsSpec describes the @contracts/<application> docs bundle emitted
// alongside golden-masters packages, or on its own for a consumer-only
// repository that declares contracts.excluded (qits-3877): then From is ""
// and Files and Packages are empty.
type ContractDocsSpec struct {
	Application   string                `json:"application"`
	From          string                `json:"from"`
	Files         []string              `json:"files"`
	Entities      string                `json:"entities,omitempty"`
	Database      string                `json:"database,omitempty"`
	DatabaseFiles []string              `json:"databaseFiles,omitempty"`
	Packages      []ContractDocsPackage `json:"packages"`
	// Excluded is contracts.excluded, the excluded-calls.json the bundle
	// carries as ExcludedCallsFile; "" when none is declared.
	Excluded string `json:"excluded,omitempty"`
	// Mirror are contracts.mirror.excluded's rows at the release commit.
	Mirror []parity.ExclusionRow `json:"mirror,omitempty"`
	// Tag holds tag SHA-256 digests of the contract-docs source files.
	Tag map[string]string `json:"tag,omitempty"`
}

// ContractDocsID is the ID of the contract docs in a Summary, where a
// package has the manifest's.
const ContractDocsID = "cdocs"

// Site is the docs site the bundle is published as.
func (s ContractDocsSpec) Site() string { return "@contracts/" + s.Application }

// Always says whether the bundle is published with every release: it holds
// more than the golden masters, whose own release decides otherwise.
func (s ContractDocsSpec) Always() bool {
	return s.Entities != "" || s.Database != "" || s.Excluded != "" || len(s.Mirror) > 0
}

// ContractDocsPackage maps one golden-masters artifact to its ecosystem and
// coordinate for contracts.json.
type ContractDocsPackage struct {
	ArtifactID string `json:"artifactId"`
	Ecosystem  string `json:"ecosystem"`
	Coordinate string `json:"coordinate"`
}

const contractDocsStagedFile = "cdocs.tgz"

var contractAppRule = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

func contractShortName(name string) string {
	return strings.TrimPrefix(name, "qits-")
}

// contractCoordinate derives the package coordinate matching CiContracts.java.
func contractCoordinate(kind, owner, provider, eco string) string {
	suffix := "-golden-masters"
	if kind == ContractKindPacts {
		suffix = "-pacts-" + provider
	}
	switch eco {
	case TypeMaven:
		return "eu.wohlben.qits:" + owner + suffix
	case TypeNpm:
		return "@qits/" + contractShortName(owner) + suffix
	case TypeGo:
		return owner + suffix
	default:
		return ""
	}
}

func contractRoot(kind string) string {
	if kind == ContractKindPacts {
		return "pacts"
	}
	return "golden-masters"
}

func contractDescription(a Artifact) string {
	if a.ContractKind == ContractKindPacts {
		return a.ContractApp + " pacts with " + a.ContractProvider + " (contracts)"
	}
	return a.ContractApp + " golden masters (contracts)"
}

func contractGoSource(a Artifact) (filename, content string) {
	pkg := "goldenmasters"
	if a.ContractKind == ContractKindPacts {
		pkg = "pacts"
	}
	root := contractRoot(a.ContractKind)
	src := fmt.Sprintf("// Package %s embeds %s under %s.\npackage %s\n\nimport \"embed\"\n\n//go:embed all:%s\nvar FS embed.FS\n",
		pkg, contractDescription(a), root, pkg, root)
	return pkg + ".go", src
}

func contractPomXML(group, artifact, version, desc string) []byte {
	var b bytes.Buffer
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	b.WriteString("<project xmlns=\"http://maven.apache.org/POM/4.0.0\">\n")
	b.WriteString("  <modelVersion>4.0.0</modelVersion>\n")
	b.WriteString("  <groupId>")
	_ = xml.EscapeText(&b, []byte(group))
	b.WriteString("</groupId>\n")
	b.WriteString("  <artifactId>")
	_ = xml.EscapeText(&b, []byte(artifact))
	b.WriteString("</artifactId>\n")
	b.WriteString("  <version>")
	_ = xml.EscapeText(&b, []byte(version))
	b.WriteString("</version>\n")
	b.WriteString("  <packaging>jar</packaging>\n")
	b.WriteString("  <description>")
	_ = xml.EscapeText(&b, []byte(desc))
	b.WriteString("</description>\n")
	b.WriteString("</project>\n")
	return b.Bytes()
}

// writeStoredJar writes a deterministic uncompressed (STORED) JAR matching
// Archives.writeJar(..., stored=true): directory entries, META-INF/MANIFEST.MF,
// and regular files sorted by UTF-8 byte order of name, DOS epoch 1980-01-01.
func writeStoredJar(files []entry) ([]byte, error) {
	dirs := map[string]bool{"META-INF/": true}
	all := make([]entry, 0, len(files)+4)
	all = append(all, entry{name: "META-INF/MANIFEST.MF", data: []byte("Manifest-Version: 1.0\r\n\r\n")})
	for _, f := range files {
		if f.dir {
			continue
		}
		all = append(all, f)
		for dir := path.Dir(f.name); dir != "." && dir != "/"; dir = path.Dir(dir) {
			dirs[dir+"/"] = true
		}
	}
	for d := range dirs {
		all = append(all, entry{name: d, dir: true})
	}
	slices.SortFunc(all, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range all {
		method := zip.Deflate
		if e.dir {
			method = zip.Store
		}
		hdr := &zip.FileHeader{
			Name:     e.name,
			Method:   method,
			Modified: zipTime,
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return nil, err
		}
		if !e.dir {
			if _, err := w.Write(e.data); err != nil {
				return nil, err
			}
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// contractSbom builds a deterministic CycloneDX 1.6 SBOM for a pact or
// golden-master contract package (qits-3927). Contract packages contain only
// static data files (plus a stdlib-only embed.go for Go) and carry no external
// dependencies.
func contractSbom(a Artifact, m Manifest) ([]byte, error) {
	if !a.hasGeneratedSbom() {
		return nil, fmt.Errorf("artifact %s is not a contract package", a.Name)
	}
	type sbomComponent struct {
		BomRef  string `json:"bom-ref"`
		Type    string `json:"type"`
		Group   string `json:"group,omitempty"`
		Name    string `json:"name"`
		Version string `json:"version"`
		Purl    string `json:"purl"`
	}
	type sbomMetadata struct {
		Component sbomComponent `json:"component"`
	}
	type sbomDependency struct {
		Ref       string   `json:"ref"`
		DependsOn []string `json:"dependsOn"`
	}
	type sbomDocument struct {
		BomFormat    string           `json:"bomFormat"`
		SpecVersion  string           `json:"specVersion"`
		Version      int              `json:"version"`
		Metadata     sbomMetadata     `json:"metadata"`
		Components   []sbomComponent  `json:"components"`
		Dependencies []sbomDependency `json:"dependencies"`
	}
	var comp sbomComponent
	switch a.Type {
	case TypeMaven:
		group, artifact, _ := strings.Cut(a.Name, ":")
		purl := "pkg:maven/" + group + "/" + artifact + "@" + m.Version
		comp = sbomComponent{
			BomRef:  purl,
			Type:    "library",
			Group:   group,
			Name:    artifact,
			Version: m.Version,
			Purl:    purl,
		}
	case TypeNpm:
		encoded := a.Name
		if strings.HasPrefix(encoded, "@") {
			encoded = "%40" + encoded[1:]
		}
		purl := "pkg:npm/" + encoded + "@" + m.Version
		comp = sbomComponent{
			BomRef:  purl,
			Type:    "library",
			Name:    a.Name,
			Version: m.Version,
			Purl:    purl,
		}
	case TypeGo:
		purl := "pkg:golang/" + a.Module + "@" + m.GoVersion + "?type=module"
		comp = sbomComponent{
			BomRef:  purl,
			Type:    "library",
			Name:    a.Module,
			Version: m.GoVersion,
			Purl:    purl,
		}
	default:
		return nil, fmt.Errorf("unsupported contract ecosystem %q", a.Type)
	}
	doc := sbomDocument{
		BomFormat:   "CycloneDX",
		SpecVersion: "1.6",
		Version:     1,
		Metadata:    sbomMetadata{Component: comp},
		Components:  []sbomComponent{},
		Dependencies: []sbomDependency{
			{Ref: comp.BomRef, DependsOn: []string{}},
		},
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// stageContract builds the staged files for a contract package (maven, npm, go).
func stageContract(wt *os.Root, a Artifact, m Manifest, now time.Time, out map[string][]byte) error {
	root := contractRoot(a.ContractKind)
	files := make([]entry, 0, len(a.Files))
	for _, rel := range a.Files {
		b, err := readRegular(wt, path.Join(a.Path, rel), capOf(".jar"))
		if err != nil {
			return err
		}
		files = append(files, entry{name: root + "/" + rel, data: b})
	}
	if len(files) == 0 {
		return fmt.Errorf("contract %s holds no files", a.Name)
	}
	sbomBytes, err := contractSbom(a, m)
	if err != nil {
		return err
	}
	switch a.Type {
	case TypeMaven:
		group, artifact, _ := strings.Cut(a.Name, ":")
		jar, err := writeStoredJar(files)
		if err != nil {
			return err
		}
		out[a.ID+".jar"] = jar
		out[a.ID+".pom"] = contractPomXML(group, artifact, m.Version, contractDescription(a))
		out[a.ID+".sbom.json"] = sbomBytes
		return nil
	case TypeNpm:
		pkgDoc, _ := json.MarshalIndent(struct {
			Name        string   `json:"name"`
			Version     string   `json:"version"`
			Description string   `json:"description"`
			License     string   `json:"license"`
			Files       []string `json:"files"`
		}{
			Name:        a.Name,
			Version:     m.Version,
			Description: contractDescription(a),
			License:     "UNLICENSED",
			Files:       []string{root + "/"},
		}, "", "  ")
		pkgDoc = append(pkgDoc, '\n')
		tarEntries := make([]entry, 0, len(files)+1)
		tarEntries = append(tarEntries, entry{name: "package/package.json", data: pkgDoc})
		for _, f := range files {
			tarEntries = append(tarEntries, entry{name: "package/" + f.name, data: f.data})
		}
		tgz, err := writeDeterministicTarGz(tarEntries)
		if err != nil {
			return err
		}
		out[a.ID+".tgz"] = tgz
		out[a.ID+".sbom.json"] = sbomBytes
		return nil
	case TypeGo:
		goMod := []byte("module " + a.Module + "\n\ngo 1.18\n")
		goFile, goSrc := contractGoSource(a)
		modEntries := make([]entry, 0, len(files)+2)
		modEntries = append(modEntries,
			entry{name: "go.mod", data: goMod},
			entry{name: goFile, data: []byte(goSrc)},
		)
		modEntries = append(modEntries, files...)
		slices.SortFunc(modEntries, func(x, y entry) int { return strings.Compare(x.name, y.name) })
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		prefix := a.Module + "@" + m.GoVersion + "/"
		for _, e := range modEntries {
			w, err := zw.CreateHeader(&zip.FileHeader{Name: prefix + e.name, Method: zip.Deflate, Modified: zipTime})
			if err != nil {
				return err
			}
			if _, err := w.Write(e.data); err != nil {
				return err
			}
		}
		if err := zw.Close(); err != nil {
			return err
		}
		out[a.ID+".zip"] = buf.Bytes()
		out[a.ID+".mod"] = goMod
		info, _ := json.Marshal(struct {
			Version string `json:"Version"`
			Time    string `json:"Time"`
		}{m.GoVersion, now.UTC().Format(time.RFC3339)})
		out[a.ID+".info"] = info
		out[a.ID+".sbom.json"] = sbomBytes
		return nil
	}
	return fmt.Errorf("unsupported contract ecosystem %q", a.Type)
}

func checkContractMaven(a Artifact, version string, pomBytes, jarBytes []byte) (string, error) {
	group, artifact, _ := strings.Cut(a.Name, ":")
	g, art, v, err := pomCoordinates(pomBytes)
	if err != nil {
		return "", err
	}
	if g != group || art != artifact || v != version {
		return "", fmt.Errorf("the contract pom names %s:%s:%s, and the release is %s:%s", g, art, v, a.Name, version)
	}
	entries, err := readZip(jarBytes)
	if err != nil {
		return "", err
	}
	root := contractRoot(a.ContractKind) + "/"
	seen := map[string]bool{}
	for _, e := range entries {
		if e.dir || e.name == "META-INF/MANIFEST.MF" {
			continue
		}
		rel, ok := strings.CutPrefix(e.name, root)
		if !ok {
			return "", fmt.Errorf("contract jar holds unexpected entry %s", e.name)
		}
		want, ok := a.Tag[rel]
		if !ok {
			return "", fmt.Errorf("contract jar holds undeclared file %s", rel)
		}
		sum := sha256.Sum256(e.data)
		if hex.EncodeToString(sum[:]) != want {
			return "", fmt.Errorf("contract jar entry %s does not match the tag", rel)
		}
		seen[rel] = true
	}
	if len(seen) != len(a.Tag) {
		return "", fmt.Errorf("contract jar has %d of %d tag files", len(seen), len(a.Tag))
	}
	return MavenHash(entries, nil)
}

func checkContractNpm(a Artifact, version string, tgzBytes []byte) (string, error) {
	hash, err := checkNpm(a, version, tgzBytes, nil)
	if err != nil {
		return "", err
	}
	entries, err := readTarGz(tgzBytes)
	if err != nil {
		return "", err
	}
	root := "package/" + contractRoot(a.ContractKind) + "/"
	seen := map[string]bool{}
	for _, e := range entries {
		if e.dir || e.name == "package/package.json" {
			continue
		}
		rel, ok := strings.CutPrefix(e.name, root)
		if !ok {
			return "", fmt.Errorf("contract tarball holds unexpected entry %s", e.name)
		}
		want, ok := a.Tag[rel]
		if !ok {
			return "", fmt.Errorf("contract tarball holds undeclared file %s", rel)
		}
		sum := sha256.Sum256(e.data)
		if hex.EncodeToString(sum[:]) != want {
			return "", fmt.Errorf("contract tarball entry %s does not match the tag", rel)
		}
		seen[rel] = true
	}
	if len(seen) != len(a.Tag) {
		return "", fmt.Errorf("contract tarball has %d of %d tag files", len(seen), len(a.Tag))
	}
	return hash, nil
}

func checkContractGo(a Artifact, goVersion string, zipBytes, modBytes, infoBytes []byte) (string, error) {
	wantMod := "module " + a.Module + "\n\ngo 1.18\n"
	if string(modBytes) != wantMod {
		return "", errors.New("contract go.mod does not match declared module")
	}
	var info struct {
		Version string `json:"Version"`
	}
	if strict.JSON(infoBytes) != nil || json.Unmarshal(infoBytes, &info) != nil || info.Version != goVersion {
		return "", errors.New("contract .info does not name the release's Go version")
	}
	entries, err := readZip(zipBytes)
	if err != nil {
		return "", err
	}
	prefix := a.Module + "@" + goVersion + "/"
	root := contractRoot(a.ContractKind) + "/"
	goFile, goSrc := contractGoSource(a)
	seen := map[string]bool{}
	seenMod, seenGo := false, false
	for _, e := range entries {
		if e.dir {
			return "", fmt.Errorf("contract go zip holds directory entry %s", e.name)
		}
		rel, ok := strings.CutPrefix(e.name, prefix)
		if !ok {
			return "", fmt.Errorf("contract go zip entry %s leaves %s", e.name, prefix)
		}
		switch {
		case rel == "go.mod":
			if string(e.data) != wantMod {
				return "", errors.New("contract go zip go.mod does not match .mod")
			}
			seenMod = true
		case rel == goFile:
			if string(e.data) != goSrc {
				return "", fmt.Errorf("contract go zip %s does not match generated embed source", goFile)
			}
			seenGo = true
		case strings.HasPrefix(rel, root):
			fileRel := strings.TrimPrefix(rel, root)
			want, ok := a.Tag[fileRel]
			if !ok {
				return "", fmt.Errorf("contract go zip holds undeclared file %s", fileRel)
			}
			sum := sha256.Sum256(e.data)
			if hex.EncodeToString(sum[:]) != want {
				return "", fmt.Errorf("contract go zip entry %s does not match the tag", fileRel)
			}
			seen[fileRel] = true
		default:
			return "", fmt.Errorf("contract go zip holds unexpected entry %s", rel)
		}
	}
	if !seenMod || !seenGo || len(seen) != len(a.Tag) {
		return "", fmt.Errorf("contract go zip missing required entries (mod=%v go=%v files=%d/%d)", seenMod, seenGo, len(seen), len(a.Tag))
	}
	return GoHash(entries, nil)
}

// stageContractDocs packs golden-masters files, optional entities.json, and
// optional database diagrams + database/index.json into cdocs.tgz.
func stageContractDocs(wt *os.Root, spec *ContractDocsSpec) ([]byte, error) {
	entries := make([]entry, 0, len(spec.Files)+len(spec.DatabaseFiles)+3)
	for _, rel := range spec.Files {
		b, err := readRegular(wt, path.Join(spec.From, rel), 64<<20)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry{name: "golden-masters/" + rel, data: b})
	}
	if spec.Entities != "" {
		b, err := readRegular(wt, spec.Entities, 64<<20)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry{name: "entities.json", data: b})
	}
	if spec.Excluded != "" {
		b, err := readRegular(wt, spec.Excluded, 16<<20)
		if err != nil {
			return nil, err
		}
		if _, err := excludedCallSites(b); err != nil {
			return nil, fmt.Errorf("%s: %v", spec.Excluded, err)
		}
		entries = append(entries, entry{name: ExcludedCallsFile, data: b})
	}
	if spec.Database != "" && len(spec.DatabaseFiles) > 0 {
		type dbUnit struct {
			Unit     string     `json:"unit"`
			File     string     `json:"file"`
			Entities []dbEntity `json:"entities"`
		}
		var units []dbUnit
		for _, f := range spec.DatabaseFiles {
			b, err := readRegular(wt, path.Join(spec.Database, f), 16<<20)
			if err != nil {
				return nil, err
			}
			if !strings.HasPrefix(string(b), "<!-- Generated by `qits database diagram`") {
				continue
			}
			entries = append(entries, entry{name: "database/" + f, data: b})
			unitName := strings.TrimSuffix(f, ".md")
			units = append(units, dbUnit{Unit: unitName, File: f, Entities: parseErDiagramEntities(string(b))})
		}
		if len(units) > 0 {
			idx, _ := json.MarshalIndent(struct {
				FormatVersion int      `json:"formatVersion"`
				Units         []dbUnit `json:"units"`
			}{FormatVersion: 1, Units: units}, "", "  ")
			entries = append(entries, entry{name: "database/index.json", data: append(idx, '\n')})
		}
	}
	return writeDeterministicTarGz(entries)
}

// excludedCallSites is how many entries an excluded-calls.json lists: the
// file the contract guards write, {"formatVersion":1,"repository":...,
// "guard":"go|java","excluded":[{"kind","name","reason","where","count",
// "stale"}]}.
func excludedCallSites(b []byte) (int, error) {
	if err := strict.JSON(b); err != nil {
		return 0, fmt.Errorf("is not JSON: %v", err)
	}
	var doc struct {
		FormatVersion int               `json:"formatVersion"`
		Excluded      []json.RawMessage `json:"excluded"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return 0, fmt.Errorf("is not an excluded calls file: %v", err)
	}
	if doc.FormatVersion != 1 {
		return 0, fmt.Errorf("has formatVersion %d; this release reads 1", doc.FormatVersion)
	}
	return len(doc.Excluded), nil
}

type dbEntity struct {
	Entity string `json:"entity"`
	Table  string `json:"table"`
}

// The two notations of a table and its entity in a generated diagram: today's comment above the table,
// `%% release_request: ReleaseRequest (service)`, and the older alias, `release_request["ReleaseRequest"] {`.
var (
	erCommentRule = regexp.MustCompile(`^\s*%%\s*([A-Za-z0-9_]+):\s+(\S+)\s+\([^)]*\)\s*$`)
	erTableRule   = regexp.MustCompile(`^\s*([A-Za-z0-9_]+)\s*\["?([^"\]]+)"?\]\s*\{`)
)

// parseErDiagramEntities lists the diagram's tables with their entities. It is never nil: the index is
// read by programs that expect a list (qits-5253).
func parseErDiagramEntities(md string) []dbEntity {
	out := []dbEntity{}
	inDiagram := false
	for _, line := range strings.Split(md, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "erDiagram" {
			inDiagram = true
			continue
		}
		if inDiagram && strings.HasPrefix(trimmed, "```") {
			inDiagram = false
			continue
		}
		if !inDiagram {
			continue
		}
		m := erCommentRule.FindStringSubmatch(line)
		if m == nil {
			m = erTableRule.FindStringSubmatch(line)
		}
		if m != nil {
			out = append(out, dbEntity{Entity: m[2], Table: m[1]})
		}
	}
	slices.SortFunc(out, func(a, b dbEntity) int {
		if a.Entity != b.Entity {
			return strings.Compare(a.Entity, b.Entity)
		}
		return strings.Compare(a.Table, b.Table)
	})
	return out
}

func checkContractDocs(spec *ContractDocsSpec, tgzBytes []byte) error {
	entries, err := readTarGz(tgzBytes)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if e.dir {
			continue
		}
		if want, ok := spec.Tag[e.name]; ok {
			sum := sha256.Sum256(e.data)
			if hex.EncodeToString(sum[:]) != want {
				return fmt.Errorf("contract docs entry %s does not match the tag", e.name)
			}
			seen[e.name] = true
		} else if e.name != "database/index.json" {
			return fmt.Errorf("contract docs holds unexpected entry %s", e.name)
		}
	}
	for k := range spec.Tag {
		if !seen[k] {
			return fmt.Errorf("contract docs is missing %s", k)
		}
	}
	return nil
}

// publishContractDocs runs after all golden-masters artifacts have been
// published, building contracts.json and uploading @contracts/<app>.
func (r registry) publishContractDocs(spec *ContractDocsSpec, m Manifest, baseTgz []byte, published []Published, log io.Writer) (*Published, error) {
	byID := map[string]Published{}
	for _, p := range published {
		byID[p.ID] = p
	}
	type pkgEntry struct {
		Ecosystem  string `json:"ecosystem"`
		Coordinate string `json:"coordinate"`
		Version    string `json:"version"`
		Published  bool   `json:"published"`
	}
	pkgs := make([]pkgEntry, 0, len(spec.Packages))
	anyMoved := false
	for _, dp := range spec.Packages {
		p, ok := byID[dp.ArtifactID]
		if !ok {
			return nil, fmt.Errorf("contract-docs: missing publish result for %s", dp.ArtifactID)
		}
		ver := p.Version
		// One an earlier attempt of this release published is present now:
		// the bundle that attempt may have left out names it (qits-5285).
		moved := p.Outcome == OutcomePublished || p.Outcome == OutcomePresent
		if p.Outcome == OutcomeUnchanged && p.Since != "" {
			ver = p.Since
		}
		if moved {
			anyMoved = true
		}
		pkgs = append(pkgs, pkgEntry{
			Ecosystem:  dp.Ecosystem,
			Coordinate: dp.Coordinate,
			Version:    ver,
			Published:  moved,
		})
	}
	site := spec.Site()
	if !anyMoved && !spec.Always() {
		fmt.Fprintf(log, "qits-release: contract docs %s unchanged; not published\n", site)
		return &Published{ID: ContractDocsID, Type: TypeDocs, Name: site, Version: m.Version, Outcome: OutcomeUnchanged}, nil
	}
	entries, err := readTarGz(baseTgz)
	if err != nil {
		return nil, err
	}
	// The calls the repository does not make (qits-3877): how many sites
	// its contract guard excludes, and the counterpart's operations its
	// mirror excludes. Omitted when it declares neither.
	type excludedEntry struct {
		CallSites int                   `json:"callSites"`
		Mirror    []parity.ExclusionRow `json:"mirror"`
	}
	var excluded *excludedEntry
	if spec.Excluded != "" || len(spec.Mirror) > 0 {
		excluded = &excludedEntry{Mirror: spec.Mirror}
		if excluded.Mirror == nil {
			excluded.Mirror = []parity.ExclusionRow{}
		}
		for _, e := range entries {
			if e.name == ExcludedCallsFile {
				if excluded.CallSites, err = excludedCallSites(e.data); err != nil {
					return nil, fmt.Errorf("%s: %v", ExcludedCallsFile, err)
				}
			}
		}
	}
	doc, _ := json.MarshalIndent(struct {
		FormatVersion int            `json:"formatVersion"`
		Application   string         `json:"application"`
		Version       string         `json:"version"`
		Packages      []pkgEntry     `json:"packages"`
		Excluded      *excludedEntry `json:"excluded,omitempty"`
	}{
		FormatVersion: 1,
		Application:   spec.Application,
		Version:       m.Version,
		Packages:      pkgs,
		Excluded:      excluded,
	}, "", "  ")
	entries = append(entries, entry{name: "contracts.json", data: append(doc, '\n')})
	tgz, err := writeDeterministicTarGz(entries)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{}
	if m.CommitSha != "" {
		headers["X-Artifacts-Meta-git.commit.hash"] = m.CommitSha
	}
	if m.Repository != "" {
		headers["X-Artifacts-Meta-git.repository.name"] = m.Repository
	}
	if m.ProjectSlug != "" {
		headers["X-Artifacts-Meta-qits.project.slug"] = m.ProjectSlug
	}
	url := r.base + "/artifacts/docs/docs/" + site + "/-/" + m.Version
	status, _, answer, err := r.doWithHeaders(http.MethodPut, url, tgz, "application/gzip", headers)
	if err != nil {
		return nil, err
	}
	p := Published{ID: ContractDocsID, Type: TypeDocs, Name: site, Version: m.Version}
	switch status {
	case http.StatusCreated, http.StatusOK:
		p.Outcome = OutcomePublished
		fmt.Fprintf(log, "qits-release: published contract docs %s %s\n", site, m.Version)
		return &p, nil
	case http.StatusConflict:
		_, _ = r.once(r.context(), http.MethodGet, url, nil, "", nil)
		fmt.Fprintf(log, "qits-release: warning: contract docs %s@%s already exists (bytes not verified)\n", site, m.Version)
		p.Outcome = OutcomePresent
		return &p, nil
	default:
		return nil, fmt.Errorf("PUT %s answered %d: %s", url, status, excerpt(answer))
	}
}
