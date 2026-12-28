package automations

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The restore's private copy of the git index keeps the modification time of
// the worktree's, which git reads to tell a file changed in the second the
// index was written (qits-5574: it is copied without cp).
func TestTheCopiedIndexKeepsItsTime(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	npm := "[ \"$1\" = run ] || exit 0\n"
	for name, c := range map[string]struct {
		kind  string
		files []string
		tools map[string]string
	}{
		"pacts-go": {"pacts-go", []string{"go.mod", "module x\n", "c/pacts_test.go", "package c\n\nfunc TestOwnPacts(t *testing.T) {}\n"},
			map[string]string{"go": ":\n"}},
		"maven": {"golden-recordings-maven", []string{"pom.xml", "<project/>\n", "+x mvnw", "#!/bin/bash\n"}, map[string]string{}},
		"npm":   {"golden-recordings-npm", []string{"package.json", "{}\n", "package-lock.json", "{}\n"}, map[string]string{"npm": npm}},
		"pnpm":  {"golden-recordings-npm", []string{"package.json", "{}\n", "pnpm-lock.yaml", "{}\n"}, map[string]string{"pnpm": npm}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, c.kind, nil, append(c.files, "pacts/a_b.json", "{}\n", "docs/openapi.yml", "old\n")...)
			seen := filepath.Join(t.TempDir(), "seen")
			c.tools["git"] = `case " $* " in *" checkout "*)
  index=$(env -u GIT_INDEX_FILE ` + git + ` rev-parse --git-path index)
  cmp -- "$index" "$GIT_INDEX_FILE"
  [ "$index" != "$GIT_INDEX_FILE" ]
  stat -c %y -- "$index" "$GIT_INDEX_FILE" > ` + seen + ` ;;
esac
exec ` + git + ` "$@"
`
			f.runKind(c.kind, c.tools)
			b, err := os.ReadFile(seen)
			if err != nil {
				t.Fatal(err)
			}
			if times := strings.Split(strings.TrimSpace(string(b)), "\n"); len(times) != 2 || times[0] != times[1] {
				t.Fatalf("the index and its copy are of %q", times)
			}
		})
	}
}
