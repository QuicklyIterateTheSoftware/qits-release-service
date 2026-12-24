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

// An override for local tests never ships (qits-5150): neither a path out of
// the checkout, nor a copy of a provider's golden masters inside it. A module
// of the checkout's own may be replaced by its directory.
func TestGoOriginsRefusesALocalOverride(t *testing.T) {
	const module = "module qits.example.org/x\n\ngo 1.22\n"
	const masters = "module qits.example.org/qits-foo-golden-masters\n\ngo 1.18\n"
	outside := t.TempDir()
	for _, c := range []struct {
		name, refused string // refused is "" for a pass
		files         map[string]string
	}{
		{"a module of its own", "", map[string]string{
			"go.mod": module + "replace qits.example.org/x/lib => ./lib\n", "lib/go.mod": "module qits.example.org/x/lib\n\ngo 1.22\n"}},
		{"a go.work with an absolute path", "is an absolute path", map[string]string{
			"go.mod": module, "go.work": "go 1.22\n\nuse .\nuse " + outside + "\n"}},
		{"a replace out of the checkout", "leaves the checkout", map[string]string{
			"go.mod": module + "replace qits.example.org/qits-foo-goservice => ../\n"}},
		{"golden masters in the checkout, used", "golden masters come only from", map[string]string{
			"go.mod": module, "go.work": "go 1.22\n\nuse .\nuse ./gm\n", "gm/go.mod": masters}},
		{"golden masters in the checkout, replaced", "golden masters come only from", map[string]string{
			"go.mod": module + "replace qits.example.org/qits-foo-golden-masters => ./gm\n", "gm/go.mod": "module other\n\ngo 1.18\n"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tree := t.TempDir()
			for name, content := range c.files {
				p := filepath.Join(tree, name)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("bash", "-c", platformScript("go-origins.sh"))
			cmd.Dir = tree
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "GOTOOLCHAIN=local", "QITS_DOMAIN=example.org",
				"GOPROXY=https://registry.qits.example.org/artifacts/go/go,off", "GONOSUMDB=qits.example.org"}
			out, err := cmd.CombinedOutput()
			if (err == nil) != (c.refused == "") || !strings.Contains(string(out), c.refused) {
				t.Fatalf("%v, want refusal %q:\n%s", err, c.refused, out)
			}
		})
	}
}
