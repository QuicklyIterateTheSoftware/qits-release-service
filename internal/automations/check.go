package automations

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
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

// The baselines line of a manifest (qits-4053). A kind whose references
// the manifest leaves out (Rules.SkipBaselines: thousands of
// .baselines/<path>.ref files would overflow it, qits-3382) carries
// instead one digest of every reference the fold holds, when the fold has
// a .baselines/ directory: the sha256 of their sorted "<mode> <blob id>
// <path>" lines. The check holds the worktree's references to it, and then
// each rendered baseline file to its reference. Without it a fold whose
// baselines are gitignored checked nothing: the build renders in an update
// run, which passes a screenshot that has no reference, and the rendered
// files are ignored, so no new or changed baseline was ever stale.
var baselinesLine = regexp.MustCompile(`^baselines sha256:([0-9a-f]{64})$`)

// baselinesDigest is the baselines line's digest of the reference lines.
func baselinesDigest(lines []string) string {
	sorted := append([]string(nil), lines...)
	sort.Strings(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return hex.EncodeToString(sum[:])
}

// baselinesManifestLine is the line for the fold's reference lines, or ""
// when the kind carries its references itself or the fold has no
// .baselines/ directory.
func baselinesManifestLine(rules Rules, opted bool, refs []string) []string {
	if !rules.SkipBaselines || !opted {
		return nil
	}
	return []string{"baselines sha256:" + baselinesDigest(refs)}
}

// checkRules returns the allowlist rules for QA's check-outputs step.
func checkRules(k Kind) Rules {
	return Rules{Kind: k.Name, Paths: k.Paths, SkipBaselines: k.Name == "screenshot-baselines"}
}

// Manifest is what the fold holds under the kind's paths, as the check
// step's environment carries it: "<mode> <blob id> <path>" per line,
// from the githost's listing of the fold against the empty tree.
func Manifest(k Kind, all githost.Changes) (string, error) {
	if all.Truncated {
		return "", errors.New("the githost listed only part of the fold's files; the outputs cannot be checked")
	}
	rules := checkRules(k)
	var lines, refs []string
	opted := false
	for _, f := range all.Files {
		if strings.HasPrefix(f.Path, baselinesDir+"/") && f.NewMode != nil && f.NewSha != nil {
			opted = true
			if isBaselineRefPath(k.Name, f.Path) {
				refs = append(refs, *f.NewMode+" "+*f.NewSha+" "+f.Path)
			}
		}
		// The fold's .gitignore files ride along: the check reads git's
		// ignore rules from them, once their content is the fold's.
		if f.NewMode == nil || f.NewSha == nil || *f.NewMode == "160000" || !rules.allowed(f.Path) && path.Base(f.Path) != ".gitignore" {
			continue
		}
		lines = append(lines, *f.NewMode+" "+*f.NewSha+" "+f.Path)
	}
	return formatManifest(k.Name, append(lines, baselinesManifestLine(rules, opted, refs)...))
}

// TreeFile is one fold file as the tree fallback reads it from the
// githost: its mode and its bytes, binary or not (a link's are its target).
type TreeFile struct {
	Mode    string
	Content []byte
}

// ManifestFromTree builds the same check manifest when the githost's
// listing of the fold against the empty tree is truncated (more files than
// its changes cap): paths is the fold's whole tree. A file the truncated
// listing holds keeps the listing's mode and blob id; any other file under
// the kind's paths, and any .gitignore, is read and hashed here.
func ManifestFromTree(k Kind, listed githost.Changes, paths []string, read func(string) (TreeFile, error)) (string, error) {
	rules := checkRules(k)
	known := map[string]githost.FileChange{}
	for _, f := range listed.Files {
		if f.NewMode != nil && f.NewSha != nil {
			known[f.Path] = f
		}
	}
	var lines, refs []string
	opted := false
	for _, p := range paths {
		inBaselines := strings.HasPrefix(p, baselinesDir+"/")
		opted = opted || inBaselines
		ref := rules.SkipBaselines && inBaselines && isBaselineRefPath(k.Name, p)
		if !ref && !rules.allowed(p) && path.Base(p) != ".gitignore" {
			continue
		}
		line := ""
		if f, ok := known[p]; ok {
			if *f.NewMode == "160000" {
				continue
			}
			line = *f.NewMode + " " + *f.NewSha + " " + p
		} else {
			file, err := read(p)
			if err != nil {
				return "", fmt.Errorf("reading %s for %s check: %w", p, k.Name, err)
			}
			if file.Mode != "100644" && file.Mode != "100755" && file.Mode != "120000" {
				return "", fmt.Errorf("the fold holds %s as mode %q, which the %s check cannot compare", p, file.Mode, k.Name)
			}
			sha, err := blobID(bytes.NewReader(file.Content), int64(len(file.Content)))
			if err != nil {
				return "", fmt.Errorf("hashing %s for %s check: %w", p, k.Name, err)
			}
			line = file.Mode + " " + sha + " " + p
		}
		if ref {
			refs = append(refs, line)
		} else {
			lines = append(lines, line)
		}
	}
	return formatManifest(k.Name, append(lines, baselinesManifestLine(rules, opted, refs)...))
}

var addedMode = regexp.MustCompile(`(?m)^new file mode ([0-7]{6})$`)

// AddedMode is the mode the githost's patch of one file against the empty
// tree gives it ("new file mode …", binary files' included). A patch past
// the githost's diff cap (1 MiB) comes without its text: no link's target
// is that long, so it is a file, taken as 100644; the exec bit of a file
// that large is the one thing the fallback cannot read.
func AddedMode(d githost.FileDiff) (string, error) {
	if m := addedMode.FindStringSubmatch(d.Diff); m != nil {
		return m[1], nil
	}
	if d.Truncated && d.Diff == "" {
		return "100644", nil
	}
	return "", fmt.Errorf("the githost's patch of %s names no new file mode", d.Path)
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
// the kind's outputs, the fold's .gitignore files apart, and the baselines
// line (its digest; "" when there is none).
func manifestFrom(raw string, rules Rules) (tree, ignores map[string]entry, baselines string, err error) {
	tree, ignores = map[string]entry{}, map[string]entry{}
	if raw == "" {
		return tree, ignores, "", nil
	}
	for _, line := range strings.Split(raw, "\n") {
		if b := baselinesLine.FindStringSubmatch(line); b != nil && rules.SkipBaselines && baselines == "" {
			baselines = b[1]
			continue
		}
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
		return nil, nil, "", fmt.Errorf("%s holds a line no manifest has: %q", EnvCheckManifest, line)
	}
	return tree, ignores, baselines, nil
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
	rules := checkRules(k)
	tree, ignores, baselines, err := manifestFrom(getenv(EnvCheckManifest), rules)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 2
	}
	stale, err := staleOutputs(wt, rules, tree, ignores)
	if err == nil && baselines != "" {
		var rendered []string
		rendered, err = staleBaselines(wt, k.Name, baselines)
		stale = append(stale, rendered...)
		sort.Strings(stale)
	}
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
	changed, _, err := compare(root, rules, tree, false)
	if err != nil {
		return nil, err
	}
	added, err := untracked(root, rules, tree, ignore, true, false)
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

// staleBaselines are the rendered baseline files of a fold that keeps its
// baselines in the blob store (qits-4053): each one whose reference,
// .baselines/<path>.ref, is missing or names other bytes, as the
// automation's stage would upload it and commit its reference
// (scanBaselines). The references are read from the worktree only once
// they are the fold's, every one: their digest is the manifest's. One the
// build added, changed or removed (screenshots:prune deletes a reference no
// test asked for) is stale, since only the automation commits them. The
// rendered files are gitignored, so git's ignore rules are not read here.
func staleBaselines(wt, kind, digest string) ([]string, error) {
	root, err := os.OpenRoot(wt)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var lines []string
	refs := map[string][]byte{}
	err = fs.WalkDir(root.FS(), baselinesDir, func(p string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && p == baselinesDir {
			return fs.SkipDir
		}
		if err != nil || d.IsDir() || !isBaselineRefPath(kind, p) {
			return err
		}
		id, mode, what, err := state(root, p)
		if err != nil {
			return err
		}
		if what != "file" && what != "link" {
			return fmt.Errorf("the worktree's %s is no file", p)
		}
		lines = append(lines, mode+" "+id+" "+p)
		if what == "file" {
			if refs[p], err = readWorktree(root, p); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if baselinesDigest(lines) != digest {
		return nil, fmt.Errorf("the worktree's %s/ is not the fold's: the build added, changed or removed a reference, "+
			"which only the %s automation commits", baselinesDir, kind)
	}
	var stale []string
	seen := 0
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if seen++; seen > maxWalk {
			return fmt.Errorf("the worktree holds more than %d entries", maxWalk)
		}
		if d.IsDir() {
			if p != "." && (d.Name() == ".git" || d.Name() == "node_modules" || p == baselinesDir) {
				return fs.SkipDir
			}
			return nil
		}
		if !matchesBaselinePath(kind, p) {
			return nil
		}
		if !d.Type().IsRegular() {
			stale = append(stale, p)
			return nil
		}
		want, size, ok := parseBaselineRef(refs[baselineRefPath(p)])
		if !ok {
			stale = append(stale, p)
			return nil
		}
		f, info, err := openFile(root, p)
		if err != nil {
			return err
		}
		defer f.Close()
		if info.Size() != size {
			stale = append(stale, p)
			return nil
		}
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != want {
			stale = append(stale, p)
		}
		return nil
	})
	return stale, err
}
