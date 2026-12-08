package automations

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/githost"
)

// QA's output check (Java qits-1179): a build step that declares
// check-outputs: [<kind>] runs the kind's script after its own; then the
// check <kind> step compares the worktree's files under the kind's paths
// with what the fold holds. A difference fails QA as stale, naming the
// kind; QA never commits the regenerated output. The check reads the
// worktree only as files, and what the fold holds from the githost (the
// manifest the service passes in), never the volume's git.

// CheckCommand is the binary's command of the check <kind> step.
const CheckCommand = "check-outputs"

// The check step's environment.
const (
	EnvCheckKind     = "QITS_CHECK_KIND"
	EnvCheckManifest = "QITS_CHECK_MANIFEST"
)

// maxManifest caps the manifest the environment carries.
const maxManifest = 96 << 10

var manifestLine = regexp.MustCompile(`^(100644|100755|120000) ([0-9a-f]{40}) (.+)$`)

// Manifest is what the fold holds under the kind's paths, as the check
// step's environment carries it: "<mode> <blob id> <path>" per line,
// from the githost's listing of the fold against the empty tree.
func Manifest(k Kind, all githost.Changes) (string, error) {
	if all.Truncated {
		return "", errors.New("the githost listed only part of the fold's files; the outputs cannot be checked")
	}
	rules := Rules{Kind: k.Name, Paths: k.Paths}
	var lines []string
	for _, f := range all.Files {
		if f.NewMode == nil || f.NewSha == nil || *f.NewMode == "160000" || !rules.allowed(f.Path) {
			continue
		}
		lines = append(lines, *f.NewMode+" "+*f.NewSha+" "+f.Path)
	}
	sort.Strings(lines)
	out := strings.Join(lines, "\n")
	if len(out) > maxManifest {
		return "", fmt.Errorf("the fold holds more %s output than the check can carry (%d bytes)", k.Name, len(out))
	}
	return out, nil
}

// manifestFrom reads the manifest back, refusing any line it did not write.
func manifestFrom(raw string, rules Rules) (map[string]entry, error) {
	tree := map[string]entry{}
	if raw == "" {
		return tree, nil
	}
	for _, line := range strings.Split(raw, "\n") {
		m := manifestLine.FindStringSubmatch(line)
		if m == nil || !safePath(m[3]) || !rules.allowed(m[3]) {
			return nil, fmt.Errorf("%s holds a line no manifest has: %q", EnvCheckManifest, line)
		}
		tree[m[3]] = entry{mode: m[1], id: m[2]}
	}
	return tree, nil
}

// CheckMain is the check <kind> step: 0 when the worktree's output is what
// the fold holds, 1 when it is stale (the paths named), 2 for a bad
// environment.
func CheckMain(getenv func(string) string, stdout, stderr io.Writer) int {
	wt := getenv("QITS_WORKTREE")
	k, ok := KindOf(getenv(EnvCheckKind))
	switch {
	case !filepath.IsAbs(wt) || filepath.Clean(wt) != wt:
		fmt.Fprintln(stderr, "qits-release: QITS_WORKTREE is no worktree")
		return 2
	case !ok || !k.CheckedByQA:
		fmt.Fprintf(stderr, "qits-release: %s names no kind QA checks\n", EnvCheckKind)
		return 2
	}
	rules := Rules{Kind: k.Name, Paths: k.Paths}
	tree, err := manifestFrom(getenv(EnvCheckManifest), rules)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 2
	}
	stale, err := staleOutputs(wt, rules, tree)
	if err != nil {
		fmt.Fprintf(stderr, "qits-release: %s is stale: %v\n", k.Label, err)
		return 1
	}
	if len(stale) == 0 {
		fmt.Fprintf(stdout, "qits-release: %s is what the fold holds.\n", k.Label)
		return 0
	}
	fmt.Fprintf(stderr, "qits-release: %s is stale: the fold does not hold what %s generates. Regenerate it with "+
		"`qits release-request regenerate --kind %s` and push, or let the automation commit it.\n", k.Label, k.Name, k.Name)
	for i, p := range stale {
		if i == 20 {
			fmt.Fprintf(stderr, "  … and %d more\n", len(stale)-20)
			break
		}
		fmt.Fprintln(stderr, "  "+p)
	}
	return 1
}

// staleOutputs are the paths under the kind's globs where the worktree's
// files differ from the manifest: changed, gone or new.
func staleOutputs(wt string, rules Rules, tree map[string]entry) ([]string, error) {
	root, err := os.OpenRoot(wt)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	changed, err := compare(root, rules, tree)
	if err != nil {
		return nil, err
	}
	added, err := untracked(root, rules, tree, true)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range append(changed, added...) {
		out = append(out, c.path)
	}
	sort.Strings(out)
	return out, nil
}
