package publish

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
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
	m, err := ParseManifest(getenv(EnvManifest))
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
	files, err := stage(wt, m, time.Now().UTC())
	if err == nil {
		err = writeRelease(volume, m.Version, files)
	}
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: the release's files are not staged:", err)
		return 1
	}
	fmt.Fprintf(stdout, "qits-release: %d file(s) of %d artifact(s) are in %s\n", len(files), len(m.Artifacts), ReleaseDir(m.Version))
	return 0
}

// stage builds the release's files, by name.
func stage(wt *os.Root, m Manifest, now time.Time) (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, a := range m.Artifacts {
		var err error
		switch a.Type {
		case TypeGo:
			err = stageGo(wt, a, m.GoVersion, now, out)
		case TypeMaven:
			_, artifact, _ := strings.Cut(a.Name, ":")
			if out[a.ID+".jar"], err = readRegular(wt, path.Join(a.Path, "target", artifact+"-"+m.Version+".jar"), capOf(".jar")); err == nil {
				out[a.ID+".pom"], err = readRegular(wt, path.Join(a.Path, "pom.xml"), capOf(".pom"))
			}
		case TypeNpm:
			flat := strings.ReplaceAll(strings.TrimPrefix(a.Name, "@"), "/", "-")
			out[a.ID+".tgz"], err = readRegular(wt, path.Join(a.Path, flat+"-"+m.Version+".tgz"), capOf(".tgz"))
		}
		if err == nil && a.Sbom != "" {
			out[a.ID+".sbom.json"], err = readRegular(wt, a.Sbom, capOf(".sbom.json"))
		}
		if err != nil {
			return nil, fmt.Errorf("%s %s: %v", a.Type, a.Name, err)
		}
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
