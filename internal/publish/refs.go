package publish

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A frontend keeps its frozen pages out of git (qits-3013): git holds
// .baselines/<path>.ref for each, one line "sha256:<hex> <bytes>", and
// qits-artifacts holds the files in ci-baselines. The @routes site of such
// an app is published from that list alone (qits-5507): the store links the
// files it has into the new version, so none is downloaded, packed or sent.
//
// The refs are read from the release commit in the request's git store,
// which only the platform's code writes, never from the worktree. The check
// reads them, with no token, and writes the request's body to a file; the
// publish step sends that file as it is.

const (
	baselinesDir = ".baselines"
	refSuffix    = ".ref"
	// refsFile is the check's file of an artifact's list, after its id. The
	// list of 5,400 pages is over 1 MiB, more than the manifest and the
	// check's stdout hold.
	refsFile = ".refs.json"
	// maxRef is the longest a ref is: "sha256:", 64 digits, a space, a size
	// of at most 19 digits and a newline.
	maxRef = 7 + 64 + 1 + 19 + 1
	// gitTime bounds one git call.
	gitTime = time.Minute
)

var (
	commitRule = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	refRule    = regexp.MustCompile(`^sha256:([0-9a-f]{64}) (0|[1-9][0-9]{0,18})\n$`)
	// refPathRule are the characters a page's path may hold; a route's
	// parameter brings the brackets.
	refPathRule = regexp.MustCompile(`^[][A-Za-z0-9._/@+-]+$`)
)

// docsFile is one file of a docs site that ci-baselines holds.
type docsFile struct {
	Path   string `json:"path"`
	Sha256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// docsFiles is the body of a docs publish that names stored files.
type docsFiles struct {
	Files []docsFile `json:"files"`
}

// isRoutes says whether a is the site of an app's frozen pages
// (contracts.routes).
func (a Artifact) isRoutes() bool {
	return a.Type == TypeDocs && a.DocsKind == DocsKindDir && strings.HasPrefix(a.Name, "@routes/") && a.Path != "."
}

// checkedFiles are the files the check answers for a: FilesOf, or the list
// of a routes site when the check made one.
func checkedFiles(a Artifact, c Checked) []string {
	if _, ok := c.Files[a.ID+refsFile]; ok && a.isRoutes() {
		return []string{a.ID + refsFile}
	}
	return FilesOf(a)
}

// refsOf are the files of each routes site of m that the release commit
// holds as refs, by artifact id. A site whose files are in git has no entry.
func refsOf(volume string, m Manifest) (map[string][]docsFile, error) {
	out := map[string][]docsFile{}
	for _, a := range m.Artifacts {
		if !a.isRoutes() {
			continue
		}
		files, err := refsAt(volume, m.CommitSha, a.Path)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %v", a.Type, a.Name, err)
		}
		if len(files) > 0 {
			out[a.ID] = files
		}
	}
	return out, nil
}

// refsAt reads the refs of the files below dir at commit, sorted by path;
// none when git holds the files themselves. A commit that holds both is
// refused: neither list is the whole site.
func refsAt(volume, commit, dir string) ([]docsFile, error) {
	if !commitRule.MatchString(commit) {
		return nil, errors.New("the manifest names no release commit to read the baselines' references from")
	}
	store := filepath.Join(volume, "git")
	if info, err := os.Lstat(store); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%s is no directory, so the baselines' references cannot be read", store)
	}
	refs := path.Join(baselinesDir, dir)
	listed, err := gitIn(store, nil, "ls-tree", "-r", "-l", "-z", "--full-tree", commit, "--", refs, dir)
	if err != nil {
		return nil, err
	}
	var files []docsFile
	var ids []string
	var tracked string
	for _, line := range strings.Split(strings.TrimSuffix(string(listed), "\x00"), "\x00") {
		if line == "" {
			continue
		}
		head, p, ok := strings.Cut(line, "\t")
		f := strings.Fields(head)
		if !ok || len(f) != 4 {
			return nil, fmt.Errorf("git listed a tree line it does not write: %q", line)
		}
		inner, isRef := strings.CutPrefix(p, refs+"/")
		if !isRef {
			if p != refs && tracked == "" {
				tracked = p
			}
			continue
		}
		name, ok := strings.CutSuffix(inner, refSuffix)
		if !ok {
			continue // a README, say
		}
		size, err := strconv.Atoi(f[3])
		if f[0] != "100644" && f[0] != "100755" || err != nil || size > maxRef {
			return nil, fmt.Errorf("%s is no baseline reference: want one line, sha256:<hex> <bytes>", p)
		}
		if !refPathRule.MatchString(name) || path.Clean(name) != name || strings.HasPrefix(name, "/") || strings.Contains(name, "..") {
			return nil, fmt.Errorf("%s names an unsafe path", p)
		}
		files, ids = append(files, docsFile{Path: name}), append(ids, f[2])
	}
	if len(files) == 0 {
		return nil, nil
	}
	if tracked != "" {
		return nil, fmt.Errorf("the release commit holds files (%s) and baseline references (%s/%s%s) of %s; keep the files in git or as references, not both", tracked, refs, files[0].Path, refSuffix, dir)
	}
	blobs, err := gitIn(store, []byte(strings.Join(ids, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	for i := range files {
		line, rest, _ := bytes.Cut(blobs, []byte("\n"))
		f := strings.Fields(string(line))
		if len(f) != 3 || f[0] != ids[i] || f[1] != "blob" {
			return nil, fmt.Errorf("git did not answer %s/%s%s: %q", refs, files[i].Path, refSuffix, line)
		}
		size, err := strconv.Atoi(f[2])
		if err != nil || size < 0 || size >= len(rest) {
			return nil, fmt.Errorf("git cut %s/%s%s short", refs, files[i].Path, refSuffix)
		}
		ref := refRule.FindSubmatch(rest[:size])
		if ref == nil {
			return nil, fmt.Errorf("%s/%s%s is no baseline reference: want one line, sha256:<hex> <bytes>", refs, files[i].Path, refSuffix)
		}
		files[i].Sha256 = string(ref[1])
		if files[i].Size, err = strconv.ParseInt(string(ref[2]), 10, 64); err != nil {
			return nil, fmt.Errorf("%s/%s%s names a size no file has", refs, files[i].Path, refSuffix)
		}
		blobs = rest[size+1:]
	}
	slices.SortFunc(files, func(a, b docsFile) int { return strings.Compare(a.Path, b.Path) })
	return files, nil
}

// gitIn runs git in the request's store with a clean environment and answers
// its stdout.
func gitIn(store string, stdin []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitTime)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = store
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=/nonexistent", "LANG=C.UTF-8", "GIT_DIR=" + store,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_LITERAL_PATHSPECS=1"}
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %v: %s", args[0], err, excerpt(errs.Bytes()))
	}
	return out.Bytes(), nil
}

// refsHash is DocsHash of the files the refs name.
func refsHash(files []docsFile) string {
	h := sha256.New()
	for _, f := range files {
		fmt.Fprintf(h, "%s\x00%s\n", f.Path, f.Sha256)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// checkRefs writes the list of a routes site into out and answers it as
// checked.
func checkRefs(a Artifact, files []docsFile, out string) (Checked, error) {
	body, err := json.Marshal(docsFiles{Files: files})
	if err != nil {
		return Checked{}, err
	}
	name := a.ID + refsFile
	if err := os.WriteFile(path.Join(out, name), body, 0o600); err != nil {
		return Checked{}, fmt.Errorf("%s cannot be written: %v", name, err)
	}
	sum := sha256.Sum256(body)
	return Checked{ID: a.ID, Files: map[string]string{name: hex.EncodeToString(sum[:])}, ContentHash: refsHash(files)}, nil
}

// missingShown is how many missing files an error names.
const missingShown = 5

// missingBlobs is the error of a docs publish the store refused (422) as
// ci-baselines lacks files of list: answer names their hashes.
func missingBlobs(url string, list, answer []byte) error {
	var sent docsFiles
	var said struct {
		Missing []string `json:"missing"`
	}
	if json.Unmarshal(list, &sent) != nil || json.Unmarshal(answer, &said) != nil || len(said.Missing) == 0 {
		return fmt.Errorf("PUT %s answered %d: %s", url, http.StatusUnprocessableEntity, excerpt(answer))
	}
	var shown []string
	for _, sum := range said.Missing[:min(missingShown, len(said.Missing))] {
		sum = excerpt([]byte(strings.TrimPrefix(sum, "sha256:")))
		if i := slices.IndexFunc(sent.Files, func(f docsFile) bool { return f.Sha256 == sum }); i >= 0 {
			sum += " (" + sent.Files[i].Path + ")"
		}
		shown = append(shown, sum)
	}
	if more := len(said.Missing) - len(shown); more > 0 {
		shown = append(shown, fmt.Sprintf("and %d more", more))
	}
	return fmt.Errorf("ci-baselines lacks %d file(s) of the site, so nothing is published: %s. Upload them with `qits release-request regenerate --kind screenshot-baselines`",
		len(said.Missing), strings.Join(shown, ", "))
}
