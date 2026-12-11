package automations

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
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
		// The fold's .gitignore files ride along: the check reads git's
		// ignore rules from them, once their content is the fold's.
		if f.NewMode == nil || f.NewSha == nil || *f.NewMode == "160000" || !rules.allowed(f.Path) && path.Base(f.Path) != ".gitignore" {
			continue
		}
		lines = append(lines, *f.NewMode+" "+*f.NewSha+" "+f.Path)
	}
	return formatManifest(k.Name, lines)
}

// ManifestFromTree builds the same check manifest from the githost's full
// tree listing and blob reads when Changes(..., EmptyTree) is truncated on
// large repositories (more files than the changes endpoint's cap).
func ManifestFromTree(k Kind, paths []string, readFile func(string) (string, error)) (string, error) {
	rules := Rules{Kind: k.Name, Paths: k.Paths}
	var lines []string
	for _, p := range paths {
		if !rules.allowed(p) && path.Base(p) != ".gitignore" {
			continue
		}
		content, err := readFile(p)
		if err != nil {
			return "", fmt.Errorf("reading %s for %s check: %w", p, k.Name, err)
		}
		sha, err := blobID(strings.NewReader(content), int64(len(content)))
		if err != nil {
			return "", fmt.Errorf("hashing %s for %s check: %w", p, k.Name, err)
		}
		lines = append(lines, "100644 "+sha+" "+p)
	}
	return formatManifest(k.Name, lines)
}

func formatManifest(kind string, lines []string) (string, error) {
	sort.Strings(lines)
	out := strings.Join(lines, "\n")
	if len(out) > maxManifest {
		return "", fmt.Errorf("the fold holds more %s output than the check can carry (%d bytes)", kind, len(out))
	}
	return out, nil
}

// manifestFrom reads the manifest back, refusing any line it did not write:
// the kind's outputs, and the fold's .gitignore files apart.
func manifestFrom(raw string, rules Rules) (tree, ignores map[string]entry, err error) {
	tree, ignores = map[string]entry{}, map[string]entry{}
	if raw == "" {
		return tree, ignores, nil
	}
	for _, line := range strings.Split(raw, "\n") {
		m := manifestLine.FindStringSubmatch(line)
		switch {
		case m == nil || !safePath(m[3]):
		case rules.allowed(m[3]):
			tree[m[3]] = entry{mode: m[1], id: m[2]}
			continue
		case path.Base(m[3]) == ".gitignore" && m[1] != "120000":
			ignores[m[3]] = entry{mode: m[1], id: m[2]}
			continue
		}
		return nil, nil, fmt.Errorf("%s holds a line no manifest has: %q", EnvCheckManifest, line)
	}
	return tree, ignores, nil
}

// worktreeIgnores reads the worktree's .gitignore files the manifest names,
// each only when it is the fold's blob: one the build changed, removed or
// replaced is an error, so it hides nothing.
func worktreeIgnores(root *os.Root, ignores map[string]entry) (ignoreRules, error) {
	rules := ignoreRules{}
	for p, e := range ignores {
		id, _, kind, err := state(root, p)
		if err != nil || kind != "file" || id != e.id {
			return nil, fmt.Errorf("the worktree's %s is not the fold's, so git's ignore rules cannot be read from it", p)
		}
		content, err := readWorktree(root, p)
		if err != nil {
			return nil, err
		}
		rules.add(p, string(content))
	}
	return rules, nil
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
	tree, ignores, err := manifestFrom(getenv(EnvCheckManifest), rules)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 2
	}
	stale, err := staleOutputs(wt, rules, tree, ignores)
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
func staleOutputs(wt string, rules Rules, tree, ignores map[string]entry) ([]string, error) {
	root, err := os.OpenRoot(wt)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	ignore, err := worktreeIgnores(root, ignores)
	if err != nil {
		return nil, err
	}
	changed, err := compare(root, rules, tree)
	if err != nil {
		return nil, err
	}
	added, err := untracked(root, rules, tree, ignore, true)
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
