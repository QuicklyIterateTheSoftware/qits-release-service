package automations

import (
	"bytes"
	"compress/flate"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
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
//
// The manifest's grammar is frozen (qits-4158): the binary that reads it is
// the release-tools image's (QITS_RELEASE_TOOLS_IMAGE), which lags the
// service that writes it by a bump, and it refuses every line it does not
// know, so a new kind of line fails every check until the image catches up
// (as qits-4053's references line did). New check data travels in a new
// environment variable instead, which an older binary simply ignores.
const (
	EnvCheckKind     = "QITS_CHECK_KIND"
	EnvCheckManifest = "QITS_CHECK_MANIFEST"
	// EnvCheckReferences carries the fold's references set
	// (encodeReferences' payload), when the check has one: see referencesLine.
	EnvCheckReferences = "QITS_CHECK_REFERENCES"
	// EnvCheckDigests carries what those references say of each PNG
	// (encodeDigests' payload), when the set names one: see digestBytes.
	EnvCheckDigests = "QITS_CHECK_DIGESTS"
)

// maxManifest caps the manifest the environment carries.
const maxManifest = 96 << 10

// maxReferencesPayload caps the references payload the environment carries,
// well under Linux's 128 KiB limit on one environment string.
const maxReferencesPayload = 96 << 10

// maxDigestsPayload caps the digests payload the same way: 9216 PNGs.
const maxDigestsPayload = 96 << 10

// manifestLine is the manifest's one line: "<mode> <blob id> <path>". Its
// grammar is frozen, see EnvCheckManifest: never add another kind of line.
var manifestLine = regexp.MustCompile(`^(100644|100755|120000) ([0-9a-f]{40}) (.+)$`)

// The references set of a check (qits-4053). A kind whose .baselines/
// references the manifest leaves out (Rules.SkipBaselines: thousands of
// "<mode> <blob id> <path>" lines would overflow it, qits-3382) carries
// instead, when the fold has a .baselines/ directory, the set of rendered
// paths the fold holds a reference for: the deflated sorted paths, each
// after the prefix it shares with the one before, in base64
// (encodeReferences). It travels in EnvCheckReferences (qits-4158), never in
// the manifest: qits-4053 first sent it as a "references <base64>" line of
// the manifest, which the lagging release-tools binary refused as a line no
// manifest has, failing every screenshot check. manifestFrom still reads
// that legacy line, so a newer binary run by an older service passes; the
// variable wins when both are there. An empty set (a .baselines/ directory
// with no reference in it) is still a payload, never the empty string, so
// it is told apart from no set at all. The check requires every rendered
// baseline file to have its reference in the fold, and every rendered PNG to
// be the one its reference names (digestBytes). Without it the gitignored
// rendered files were never compared at all: the build renders in an update
// run, which writes a screenshot that has no reference, or another one than
// its reference, and passes (qlana-rr-63, qlana-rr-141). References the fold
// holds that nothing rendered are orphans, `qits-angular screenshots
// --check`'s business, not this check's.
var referencesLine = regexp.MustCompile(`^references ([A-Za-z0-9+/]*={0,2})$`)

// digestBytes is how much of a reference's git blob id EnvCheckDigests
// carries (qits-5211). A reference file is only the SHA-256 and size of its
// PNG, so the blob id the githost lists says which PNG it names, with no
// reference read. The payload is the first digestBytes of each PNG
// reference's blob id, concatenated in the sorted order of the PNGs the
// references set names, in base64. Without the variable (an older service) the
// check asks only that a reference is there. The frozen pages, and all they
// load, are never compared: a freeze embeds the whole stylesheet, so it
// changes when its picture does not.
const digestBytes = 8

// isPicture says whether a rendered baseline file is held to its
// reference's digest: a PNG that is no part of a frozen page.
func isPicture(p string) bool {
	return baselineMediaType(p) == "image/png" && !dsl.MatchGlob(freezesGlob, p)
}

// encodeDigests is the digests payload of refs, the blob id of each
// reference by the rendered path it names; "" when none names a PNG.
func encodeDigests(refs map[string]string) (string, error) {
	var raw []byte
	for _, p := range slices.Sorted(maps.Keys(refs)) {
		if !isPicture(p) {
			continue
		}
		id, err := hex.DecodeString(refs[p])
		if err != nil || len(id) != sha1.Size {
			return "", fmt.Errorf("the githost listed no blob id of %s, so its picture cannot be checked", baselineRefPath(p))
		}
		raw = append(raw, id[:digestBytes]...)
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// decodeDigests reads encodeDigests' payload back, by the PNGs of the
// references set refs, refusing anything it would not have written for them.
func decodeDigests(payload string, refs map[string]bool) (map[string]string, error) {
	raw, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil, err
	}
	if base64.StdEncoding.EncodeToString(raw) != payload {
		return nil, errors.New("the digests are malformed")
	}
	var pictures []string
	for p := range refs {
		if isPicture(p) {
			pictures = append(pictures, p)
		}
	}
	if len(raw) != len(pictures)*digestBytes {
		return nil, fmt.Errorf("%d bytes are not the digests of the %d PNG references", len(raw), len(pictures))
	}
	sort.Strings(pictures)
	digests := make(map[string]string, len(pictures))
	for i, p := range pictures {
		digests[p] = hex.EncodeToString(raw[i*digestBytes : (i+1)*digestBytes])
	}
	return digests, nil
}

// maxReferencesBytes caps the decoded references set the check inflates.
const maxReferencesBytes = 64 << 20

// encodeReferences is the references line's payload for the rendered paths
// the fold's references name.
func encodeReferences(targets []string) (string, error) {
	sorted := append([]string(nil), targets...)
	sort.Strings(sorted)
	var raw []byte
	prev := ""
	for i, p := range sorted {
		if i > 0 && p == prev {
			continue
		}
		n := 0
		for n < len(prev) && n < len(p) && prev[n] == p[n] {
			n++
		}
		raw = binary.AppendUvarint(raw, uint64(n))
		raw = binary.AppendUvarint(raw, uint64(len(p)-n))
		raw = append(raw, p[n:]...)
		prev = p
	}
	var b bytes.Buffer
	w, err := flate.NewWriter(&b, flate.BestCompression)
	if err != nil {
		return "", err
	}
	if _, err := w.Write(raw); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b.Bytes()), nil
}

// decodeReferences reads encodeReferences' payload back into the set of
// rendered paths, refusing anything it would not have written.
func decodeReferences(payload string) (map[string]bool, error) {
	z, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(z)), maxReferencesBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxReferencesBytes {
		return nil, errors.New("the references set is too large")
	}
	set := map[string]bool{}
	prev := ""
	for len(raw) > 0 {
		n, k := binary.Uvarint(raw)
		if k <= 0 || n > uint64(len(prev)) {
			return nil, errors.New("the references set is malformed")
		}
		raw = raw[k:]
		size, k := binary.Uvarint(raw)
		if k <= 0 || size > uint64(len(raw)-k) {
			return nil, errors.New("the references set is malformed")
		}
		raw = raw[k:]
		p := prev[:n] + string(raw[:size])
		raw = raw[size:]
		if p <= prev || !safePath(p) {
			return nil, errors.New("the references set is malformed")
		}
		set[p] = true
		prev = p
	}
	return set, nil
}

// referencesPayload is the references set of a fold and its PNGs' digests, as
// EnvCheckReferences and EnvCheckDigests carry them: none ("") when the kind
// carries its references itself, or the fold has no .baselines/ directory (it
// keeps its baselines in git, where the kind's paths compare them). refs is
// the blob id of each reference by the rendered path it names.
func referencesPayload(k Kind, rules Rules, opted bool, refs map[string]string) (references, digests string, err error) {
	if !rules.SkipBaselines || !opted {
		return "", "", nil
	}
	if references, err = encodeReferences(slices.Collect(maps.Keys(refs))); err != nil {
		return "", "", fmt.Errorf("encoding the fold's %s references: %w", k.Name, err)
	}
	if len(references) > maxReferencesPayload {
		return "", "", fmt.Errorf("the fold holds more %s references than the check can carry (%d bytes)", k.Name, len(references))
	}
	if digests, err = encodeDigests(refs); err != nil {
		return "", "", err
	}
	if len(digests) > maxDigestsPayload {
		return "", "", fmt.Errorf("the fold holds more %s PNG digests than the check can carry (%d bytes)", k.Name, len(digests))
	}
	return references, digests, nil
}

// referenceTarget is the rendered path a fold path references, when it is
// one of the kind's .baselines/<path>.ref files.
func referenceTarget(kind, p string) (string, bool) {
	if !isBaselineRefPath(kind, p) {
		return "", false
	}
	return strings.TrimSuffix(strings.TrimPrefix(p, baselinesDir+"/"), baselineRefSuffix), true
}

// checkRules returns the allowlist rules for QA's check-outputs step.
func checkRules(k Kind) Rules {
	return Rules{Kind: k.Name, Paths: k.Paths, SkipBaselines: k.Name == "screenshot-baselines"}
}

// CheckInput is what the fold holds, as the check step's environment carries
// it: the manifest, "<mode> <blob id> <path>" per line, the references set for
// EnvCheckReferences and its PNGs' digests for EnvCheckDigests, each "" when
// there is none.
type CheckInput struct{ Manifest, References, Digests string }

// Manifest is what the fold holds under the kind's paths, from the githost's
// listing of the fold against the empty tree.
func Manifest(k Kind, all githost.Changes) (CheckInput, error) {
	if all.Truncated {
		return CheckInput{}, errors.New("the githost listed only part of the fold's files; the outputs cannot be checked")
	}
	rules := checkRules(k)
	var lines []string
	refs := map[string]string{}
	opted := false
	for _, f := range all.Files {
		if f.NewMode != nil && f.NewSha != nil && *f.NewMode != "160000" && strings.HasPrefix(f.Path, baselinesDir+"/") {
			opted = true
			if t, ok := referenceTarget(k.Name, f.Path); ok {
				refs[t] = *f.NewSha
			}
		}
		// The fold's .gitignore files ride along: the check reads git's
		// ignore rules from them, once their content is the fold's.
		if f.NewMode == nil || f.NewSha == nil || *f.NewMode == "160000" || !rules.allowed(f.Path) && path.Base(f.Path) != ".gitignore" {
			continue
		}
		lines = append(lines, *f.NewMode+" "+*f.NewSha+" "+f.Path)
	}
	return checkInput(k, rules, lines, opted, refs)
}

// TreeFile is one fold file as the tree fallback reads it from the
// githost: its mode and its bytes, binary or not (a link's are its target).
type TreeFile struct {
	Mode    string
	Content []byte
}

// checkInput is the check's input of the manifest's lines and the fold's
// references.
func checkInput(k Kind, rules Rules, lines []string, opted bool, refs map[string]string) (CheckInput, error) {
	references, digests, err := referencesPayload(k, rules, opted, refs)
	if err != nil {
		return CheckInput{}, err
	}
	manifest, err := formatManifest(k.Name, lines)
	if err != nil {
		return CheckInput{}, err
	}
	return CheckInput{Manifest: manifest, References: references, Digests: digests}, nil
}

// ManifestFromTree builds the same check input when the githost's
// listing of the fold against the empty tree is truncated (more files than
// its changes cap): paths is the fold's whole tree. A file the truncated
// listing holds keeps the listing's mode and blob id; any other file under
// the kind's paths, and any .gitignore, is read and hashed here. No reference
// is read, there are thousands: one of a PNG that the listing does not hold
// is an error.
func ManifestFromTree(k Kind, listed githost.Changes, paths []string, read func(string) (TreeFile, error)) (CheckInput, error) {
	rules := checkRules(k)
	known := map[string]githost.FileChange{}
	for _, f := range listed.Files {
		if f.NewMode != nil && f.NewSha != nil {
			known[f.Path] = f
		}
	}
	var lines []string
	refs := map[string]string{}
	opted := false
	for _, p := range paths {
		if strings.HasPrefix(p, baselinesDir+"/") {
			if f, ok := known[p]; !ok || *f.NewMode != "160000" {
				opted = true
				if t, isRef := referenceTarget(k.Name, p); isRef {
					refs[t] = ""
					if ok {
						refs[t] = *f.NewSha
					}
				}
			}
		}
		if !rules.allowed(p) && path.Base(p) != ".gitignore" {
			continue
		}
		if f, ok := known[p]; ok {
			if *f.NewMode != "160000" {
				lines = append(lines, *f.NewMode+" "+*f.NewSha+" "+p)
			}
			continue
		}
		file, err := read(p)
		if err != nil {
			return CheckInput{}, fmt.Errorf("reading %s for %s check: %w", p, k.Name, err)
		}
		if file.Mode != "100644" && file.Mode != "100755" && file.Mode != "120000" {
			return CheckInput{}, fmt.Errorf("the fold holds %s as mode %q, which the %s check cannot compare", p, file.Mode, k.Name)
		}
		sha, err := blobID(bytes.NewReader(file.Content), int64(len(file.Content)))
		if err != nil {
			return CheckInput{}, fmt.Errorf("hashing %s for %s check: %w", p, k.Name, err)
		}
		lines = append(lines, file.Mode+" "+sha+" "+p)
	}
	return checkInput(k, rules, lines, opted, refs)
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
// the kind's outputs, the fold's .gitignore files apart, and the legacy
// references line an older service wrote (refs, nil when there is none).
func manifestFrom(raw string, rules Rules) (tree, ignores map[string]entry, refs map[string]bool, err error) {
	tree, ignores = map[string]entry{}, map[string]entry{}
	if raw == "" {
		return tree, ignores, nil, nil
	}
	for _, line := range strings.Split(raw, "\n") {
		if r := referencesLine.FindStringSubmatch(line); r != nil && rules.SkipBaselines && refs == nil {
			if refs, err = decodeReferences(r[1]); err != nil {
				return nil, nil, nil, fmt.Errorf("%s holds a references line it cannot read: %v", EnvCheckManifest, err)
			}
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
		return nil, nil, nil, fmt.Errorf("%s holds a line no manifest has: %q", EnvCheckManifest, line)
	}
	return tree, ignores, refs, nil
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
	tree, ignores, refs, err := manifestFrom(getenv(EnvCheckManifest), rules)
	if err != nil {
		fmt.Fprintln(stderr, "qits-release: "+err.Error())
		return 2
	}
	if payload := getenv(EnvCheckReferences); payload != "" {
		if !rules.SkipBaselines {
			fmt.Fprintf(stderr, "qits-release: %s carries references, which the %s check never reads\n", EnvCheckReferences, k.Name)
			return 2
		}
		if refs, err = decodeReferences(payload); err != nil {
			fmt.Fprintf(stderr, "qits-release: %s holds a references set it cannot read: %v\n", EnvCheckReferences, err)
			return 2
		}
	}
	var digests map[string]string
	if payload := getenv(EnvCheckDigests); payload != "" {
		if !rules.SkipBaselines || refs == nil {
			fmt.Fprintf(stderr, "qits-release: %s carries digests of references the %s check was not told\n", EnvCheckDigests, k.Name)
			return 2
		}
		if digests, err = decodeDigests(payload, refs); err != nil {
			fmt.Fprintf(stderr, "qits-release: %s holds digests it cannot read: %v\n", EnvCheckDigests, err)
			return 2
		}
	}
	stale, err := staleOutputs(wt, rules, tree, ignores)
	var unreferenced, different []string
	if err == nil && refs != nil {
		unreferenced, different, err = renderedBaselines(wt, k.Name, refs, digests)
	}
	if err != nil {
		fmt.Fprintf(stderr, "qits-release: %s is stale: %v\n", k.Label, err)
		return 1
	}
	if len(stale) == 0 && len(unreferenced) == 0 && len(different) == 0 {
		fmt.Fprintf(stdout, "qits-release: %s is what the fold holds.\n", k.Label)
		return 0
	}
	if len(stale) > 0 {
		fmt.Fprintf(stderr, "qits-release: %s is stale: the fold does not hold what %s generates. Regenerate it with "+
			"`qits release-request regenerate --kind %s` and push, or let the automation commit it.\n", k.Label, k.Name, k.Name)
		listPaths(stderr, stale)
	}
	if len(unreferenced) > 0 {
		fmt.Fprintf(stderr, "qits-release: %s is stale: the build rendered %d baseline(s) whose reference the fold does not hold. "+
			"Record them with `qits release-request regenerate --kind %s`, or let the automation commit them. Missing:\n",
			k.Label, len(unreferenced), k.Name)
		listPaths(stderr, unreferenced)
	}
	if len(different) > 0 {
		fmt.Fprintf(stderr, "qits-release: %s is stale: %d picture(s) look different from the reference the fold holds. "+
			"Record them with `qits release-request regenerate --kind %s`, or let the automation commit them. Different:\n",
			k.Label, len(different), k.Name)
		listPaths(stderr, different)
	}
	return 1
}

// listPaths names up to 20 paths, and counts the rest.
func listPaths(w io.Writer, paths []string) {
	for i, p := range paths {
		if i == 20 {
			fmt.Fprintf(w, "  … and %d more\n", len(paths)-20)
			break
		}
		fmt.Fprintln(w, "  "+p)
	}
}

// renderedBaselines holds the baseline files the build rendered (qits-4053),
// every file under the kind's baseline globs wherever the worktree holds one,
// to the fold's references. missing are the .baselines/<path>.ref the fold
// lacks: refs, its references by rendered path, does not name them. different
// are the PNGs whose reference names another content (qits-5211): the
// reference the rendered file would get has another blob id than digests, by
// rendered path, says. Without digests every PNG passes.
func renderedBaselines(wt, kind string, refs map[string]bool, digests map[string]string) (missing, different []string, err error) {
	root, err := os.OpenRoot(wt)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	seen := 0
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if seen++; seen > maxWalk {
			return fmt.Errorf("the worktree holds more than %d entries", maxWalk)
		}
		if p == "." {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" || p == baselinesDir || nested(root, p) {
				return fs.SkipDir
			}
			return nil
		}
		if !matchesBaselinePath(kind, p) {
			return nil
		}
		if !refs[p] {
			missing = append(missing, baselineRefPath(p))
			return nil
		}
		want, ok := digests[p]
		if !ok {
			return nil
		}
		sum, size, err := hashBaseline(root, p, io.Discard)
		if err != nil {
			return err
		}
		ref := formatBaselineRef(sum, size)
		id, err := blobID(strings.NewReader(ref), int64(len(ref)))
		if err != nil {
			return err
		}
		if !strings.HasPrefix(id, want) {
			different = append(different, p)
		}
		return nil
	})
	sort.Strings(missing)
	sort.Strings(different)
	return missing, different, err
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
