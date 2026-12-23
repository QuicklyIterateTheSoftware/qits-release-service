package dsl

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The Go origins check admits, out of the checksum database, the modules of
// the platform's domain and those of the module prefix it is told (qits-4823),
// nothing else; the checksum database is reached through the domain only.
func TestGoOriginsTakesTheModulePrefix(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Fatal("go is not on PATH; the ci-slot image has it")
	}
	tree := t.TempDir()
	if err := os.WriteFile(filepath.Join(tree, "go.mod"), []byte("module qits.sources.example/x\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const told = "QITS_GO_MODULE_PREFIX=qits.sources.example"
	for _, c := range []struct {
		name, refused string // refused is "" for a pass
		env           []string
	}{
		{"the domain's prefix", "", []string{"GONOSUMDB=qits.example.org"}},
		{"another prefix, untold", "GONOSUMDB names qits.sources.example", []string{"GONOSUMDB=qits.sources.example,qits.example.org"}},
		{"another prefix, told", "", []string{told, "GONOSUMDB=qits.sources.example,qits.example.org"}},
		{"a public host beside it", "GONOSUMDB names github.com", []string{told, "GONOSUMDB=qits.sources.example,github.com"}},
		{"a checksum database under the domain", "", []string{told, "GOSUMDB=sum.golang.org https://registry.qits.example.org/sumdb"}},
		{"a checksum database under the module prefix", "GOSUMDB reaches", []string{told, "GOSUMDB=sum.golang.org https://registry.qits.sources.example/sumdb"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command("bash", "-c", platformScript("go-origins.sh"))
			cmd.Dir = tree
			cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GOTOOLCHAIN=local", "QITS_DOMAIN=example.org",
				"GOPROXY=https://registry.qits.example.org/artifacts/go/go,off"}, c.env...)
			out, err := cmd.CombinedOutput()
			if (err == nil) != (c.refused == "") || !strings.Contains(string(out), c.refused) {
				t.Fatalf("%v, want refusal %q:\n%s", err, c.refused, out)
			}
		})
	}
}
