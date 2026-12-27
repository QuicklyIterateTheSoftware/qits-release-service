package publish

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A daemon declaring sbom: .sbom/sbom.json stages the binary from out and
// the SBOM from .sbom, where the export wrote it (qits-3879).
func TestStageDaemonSbomAtItsDeclaredPath(t *testing.T) {
	wt := t.TempDir()
	write(t, filepath.Join(wt, "out/qits-workspace-daemon"), "\x7fELF-daemon")
	write(t, filepath.Join(wt, ".sbom/sbom.json"), sbomDoc)
	m, blocked, err := Declare([]byte("artifacts:\n  - { type: daemon, name: qits-workspace-daemon, sbom: .sbom/sbom.json }\n"), nil, version, goVersion, modulePrefix)
	if err != nil || len(blocked) != 0 || len(m.Artifacts) != 1 {
		t.Fatalf("%+v %+v %v", m, blocked, err)
	}
	root, err := os.OpenRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	files, err := stage(root, m, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	id := m.Artifacts[0].ID
	if string(files[id+".bin"]) != "\x7fELF-daemon" || string(files[id+".sbom.json"]) != sbomDoc {
		t.Fatalf("%v", files)
	}
}
