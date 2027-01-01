package publish

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"qits.wohlben.eu/qits-release-service/internal/strict"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// StageCommand is the stage step's command: a 0-MB platform step with no
// token, after the archetype's publish steps, on the release worktree.
const StageCommand = "stage-artifacts"

// volumeOf is the volume of the release's worktree, QITS_WORKTREE: it
// must be the worktree rel/<version> of this very release.
func volumeOf(getenv func(string) string, m Manifest) (string, bool) {
	wt := getenv("QITS_WORKTREE")
	if !tool.IsWorktree(wt) || filepath.Base(wt) != m.Version || filepath.Base(filepath.Dir(wt)) != "rel" {
		return "", false
	}
	return filepath.Dir(filepath.Dir(wt)), true
}

// zipTime is a module zip's entry time (the CLI's Archives.JAR_TIME).
var zipTime = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

// StageMain writes the release's files into the release directory, made
// anew: a Go module's zip, .mod and .info, built here from the module's
// files at the tag; a Maven module's jar (target/<artifactId>-<version>.jar)
// and pom; an npm package's tarball (<path>/<package>-<version>.tgz, as
// npm pack names it); each declared SBOM. It reads the worktree through an
// os.Root and refuses a link. What it writes is checked again by the
// publish step, which trusts nothing of the volume.
func StageMain(getenv func(string) string, stdout, stderr io.Writer) int {
	m, _, err := ReadManifestEnv(getenv)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release:", err)
		return 2
	}
	volume, ok := volumeOf(getenv, m)
	if !ok {
		fmt.Fprintln(stderr, "qits-release: QITS_WORKTREE is not this release's worktree")
		return 2
	}
	wt, code := tool.Worktree(getenv, stderr)
	if code != 0 {
		return code
	}
	defer wt.Close()
	var files map[string][]byte
	refs, err := refsOf(volume, m)
	if err == nil {
		files, err = stage(wt, m, refs, time.Now().UTC())
	}
	if err == nil {
		err = writeRelease(volume, m.Version, files)
	}
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the release's files are not staged:", err)
		return 1
	}
	fmt.Fprintf(stdout, "qits-release: %d file(s) of %d artifact(s) are in %s\n", len(files), len(m.Artifacts), ReleaseDir(m.Version))
	for _, a := range m.Artifacts {
		if n := len(refs[a.ID]); n > 0 {
			fmt.Fprintf(stdout, "qits-release: %s has %d file(s) in ci-baselines; none is staged\n", a.Name, n)
		}
	}
	staged := Staged{Files: map[string]string{}}
	for name, b := range files {
		sum := sha256.Sum256(b)
		staged.Files[name] = hex.EncodeToString(sum[:])
	}
	raw, _ := json.Marshal(staged)
	fmt.Fprintln(stdout, tool.Bound(getenv)+StagedPrefix+string(raw))
	return 0
}

// packageFile is the file or directory of the worktree stage reads a's package
// from; "" for a Go module, whose files are a.Files.
func packageFile(a Artifact, version string) string {
	switch a.Type {
	case TypeMaven:
		_, artifact, _ := strings.Cut(a.Name, ":")
		suffix := ".jar"
		if a.Packaging == PackagingAar {
			suffix = ".aar"
		}
		return path.Join(a.Path, "target", artifact+"-"+version+suffix)
	case TypeNpm:
		return path.Join(a.Path, strings.ReplaceAll(strings.TrimPrefix(a.Name, "@"), "/", "-")+"-"+version+".tgz")
	case TypeDaemon:
		return path.Join(a.Path, "out")
	case TypeDocs, TypeApk:
		return a.Path
	}
	return ""
}

// gradlePomFile is the Gradle-generated pom file staged for a
// kotlin-android-library Maven .aar (qits-6157).
func gradlePomFile(a Artifact, version string) string {
	_, artifact, _ := strings.Cut(a.Name, ":")
	return path.Join(a.Path, "target", artifact+"-"+version+".pom")
}

// Need is one file stage reads from the worktree, or a directory of files.
type Need struct {
	Path      string
	Dir, Sbom bool
}

// Needs are the files stage reads for a in a release of version: what the
// tag's tree holds or a publish step makes (qits-5801). None for what comes
// from contracts:, whose files DeclareWithRepo took from the tree: the
// contract packages, and the @routes site, whose files may be references
// (refsOf).
func Needs(a Artifact, version string) []Need {
	if a.ContractKind != "" || a.isRoutes() {
		return nil
	}
	var out []Need
	for _, f := range a.Files {
		out = append(out, Need{Path: path.Join(a.Path, f)})
	}
	if p := packageFile(a, version); p != "" {
		out = append(out, Need{Path: p, Dir: a.Type == TypeDaemon || a.Type == TypeDocs && a.DocsKind == DocsKindDir})
	}
	if a.Type == TypeMaven && a.Packaging == PackagingAar && a.GradlePom {
		out = append(out, Need{Path: gradlePomFile(a, version)})
	}
	if a.Sbom != "" {
		out = append(out, Need{Path: a.Sbom, Sbom: true})
	}
	return out
}

// stage builds the release's files, by name. A docs site in refs (refsOf)
// has none: ci-baselines holds its files.
func stage(wt *os.Root, m Manifest, refs map[string][]docsFile, now time.Time) (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, a := range m.Artifacts {
		var err error
		if a.ContractKind != "" {
			if err = stageContract(wt, a, m, now, out); err != nil {
				return nil, fmt.Errorf("%s %s: %v", a.Type, a.Name, err)
			}
			continue
		}
		switch a.Type {
		case TypeGo:
			err = stageGo(wt, a, m.GoVersion, now, out)
		case TypeMaven:
			if a.Packaging == PackagingAar {
				if out[a.ID+".aar"], err = readRegular(wt, packageFile(a, m.Version), capOf(".aar")); err == nil {
					if a.GradlePom {
						// The kotlin-android-library's Gradle-generated pom (qits-6157).
						out[a.ID+".pom"], err = readRegular(wt, gradlePomFile(a, m.Version), capOf(".pom"))
					} else {
						// The android-library's .aar (qits-4185), beside the pom
						// the service made.
						out[a.ID+".pom"] = a.Pom
					}
				}
				break
			}
			if out[a.ID+".jar"], err = readRegular(wt, packageFile(a, m.Version), capOf(".jar")); err == nil {
				if len(a.Pom) > 0 {
					out[a.ID+".pom"] = a.Pom
				} else {
					// A manifest from a service before qits-3888: flatten
					// here, with no BOM read, so an import that a
					// dependency's version needs is refused.
					out[a.ID+".pom"], err = flattenMavenPom(func(p string) ([]byte, error) {
						return readRegularMaybe(wt, p, capOf(".pom"))
					}, a.Path, nil)
				}
			}
		case TypeNpm:
			out[a.ID+".tgz"], err = readRegular(wt, packageFile(a, m.Version), capOf(".tgz"))
		case TypeDaemon:
			out[a.ID+".bin"], err = stageDaemon(wt, a)
		case TypeDocs:
			if len(refs[a.ID]) > 0 {
				break
			}
			out[a.ID+".tgz"], err = stageDocs(wt, a)
		case TypeApk:
			out[a.ID+".apk"], err = readRegular(wt, packageFile(a, m.Version), capOf(".apk"))
		}
		if err == nil && a.Sbom != "" {
			out[a.ID+".sbom.json"], err = readRegular(wt, a.Sbom, capOf(".sbom.json"))
		}
		if err != nil {
			return nil, fmt.Errorf("%s %s: %v", a.Type, a.Name, err)
		}
	}
	if m.ContractDocs != nil {
		tgz, err := stageContractDocs(wt, m.ContractDocs)
		if err != nil {
			return nil, fmt.Errorf("contract-docs %s: %v", m.ContractDocs.Application, err)
		}
		out[contractDocsStagedFile] = tgz
	}
	return out, nil
}

// stageGo zips the module's files at the tag (Files), as the CLI does:
// DEFLATE, one time, no directories, in the order of the list.
func stageGo(wt *os.Root, a Artifact, goVersion string, now time.Time, out map[string][]byte) error {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	var goMod []byte
	for _, f := range a.Files {
		b, err := readRegular(wt, path.Join(a.Path, f), capOf(".zip"))
		if err != nil {
			return err
		}
		if f == "go.mod" {
			goMod = b
		}
		w, err := z.CreateHeader(&zip.FileHeader{Name: a.Module + "@" + goVersion + "/" + f, Method: zip.Deflate, Modified: zipTime})
		if err != nil {
			return err
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
	}
	if err := z.Close(); err != nil {
		return err
	}
	info, _ := json.Marshal(map[string]string{"Version": goVersion, "Time": now.Format(time.RFC3339)})
	out[a.ID+".zip"], out[a.ID+".mod"], out[a.ID+".info"] = buf.Bytes(), goMod, info
	return nil
}

// writeRelease makes the release directory anew and writes files into
// it. state and state/release may not be links.
func writeRelease(volume, version string, files map[string][]byte) error {
	vol, err := os.OpenRoot(volume)
	if err != nil {
		return err
	}
	defer vol.Close()
	for _, d := range []string{"state", "state/release"} {
		info, err := vol.Lstat(d)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := vol.Mkdir(d, 0o755); err != nil {
				return err
			}
		case err != nil:
			return err
		case !info.IsDir():
			return fmt.Errorf("%s/%s is not a directory; a step that ran the repository's code may have planted it", volume, d)
		}
	}
	dir := "state/release/" + version
	if err := vol.RemoveAll(dir); err != nil {
		return err
	}
	if err := vol.Mkdir(dir, 0o755); err != nil {
		return err
	}
	for name, b := range files {
		if err := vol.WriteFile(dir+"/"+name, b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// StagedPrefix starts the stage step's summary line: what it wrote.
const StagedPrefix = "qits-release-staged: "

// EnvStaged is what the stage step wrote, as the service recorded it when
// the step ended: the publish step's check holds the files to it.
const EnvStaged = "QITS_PUBLISH_STAGED"

// Staged is the stage step's summary: each file it wrote and its SHA-256.
type Staged struct {
	Files map[string]string `json:"files"`
}

// ParseStaged reads the stage step's summary from its log (the lines
// bound to its nonce): its last StagedPrefix line, strictly.
func ParseStaged(log string) (Staged, bool) {
	lines := strings.Split(log, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		raw, found := strings.CutPrefix(strings.TrimSpace(lines[i]), StagedPrefix)
		if !found {
			continue
		}
		s, err := stagedOf(raw)
		return s, err == nil
	}
	return Staged{}, false
}

var stagedName = regexp.MustCompile(`^(a[0-9]{1,3}\.(jar|aar|pom|tgz|zip|mod|info|bin|apk|sbom\.json)|cdocs\.tgz)$`)

// stagedOf reads and checks a Staged document.
func stagedOf(raw string) (Staged, error) {
	var s Staged
	if err := strict.JSON([]byte(raw)); err != nil {
		return s, err
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	// An empty record is a release that stages no file: one whose only
	// artifacts are images, whose SBOMs the publish step submits (qits-3934).
	// The check holds the record to the manifest, so it cannot hide a file.
	if err := dec.Decode(&s); err != nil || s.Files == nil {
		return s, errors.New("it names no staged files")
	}
	for name, sum := range s.Files {
		if !stagedName.MatchString(name) || !digestRule.MatchString(sum) {
			return s, fmt.Errorf("%q is no staged file", name)
		}
	}
	return s, nil
}
