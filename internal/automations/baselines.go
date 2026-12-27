package automations

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
)

// Test baselines kept in qits-artifacts' ci-baselines blob store (qits-3013,
// CLI tapes GIFs too). When a fold carries a .baselines/ directory, an
// automation never commits the binary baseline files into git:
//
//  1. The tokenless stage (StageMain) scans the worktree's rendered baseline
//     files (through os.OpenRoot, symlink-safe), hashes each one, skips those
//     whose fold .baselines/<path>.ref already names that digest and size,
//     copies the rest into its private staging directory, and puts their
//     computed .baselines/<path>.ref files into the candidate commit.
//  2. The tokenized publish step (PublishMain) re-hashes each staged copy and
//     uploads it to ci-baselines (skipping blobs HEAD reports stored) BEFORE
//     pushing the git commit. A failed upload stops the push, so no committed
//     reference ever names an un-uploaded blob.
//
// A file whose reference the fold already names is not uploaded: the store holds
// it since the run that made the reference. A new platform's store is empty
// while its repositories arrive with their references (qits-4843), so there the
// stage keeps every rendered file and the publish step uploads what the store
// lacks, a commit or not: always until this platform published a release of the
// repository (EnvAllBaselines), later when the store lacks one of a few
// references of the fold (sampleMissing). A store that has them is asked for
// that sample alone.
//
// An orphan .baselines/<path>.ref deleted by the run (e.g. screenshots:prune
// or cli-tapes deleting a removed tape's ref) is committed as a deletion; any
// worktree edit to a .baselines/*.ref without a matching rendered file on disk
// is refused. The stage itself drops the reference of a freeze the run did not
// write (orphanFreezes): the app's prune judges the screenshots alone.
//
// A run told to (Rules.ChangedOnly, qits-5506) leaves out the files whose bytes
// their references name already. An unwritten screenshot changes nothing here;
// an unwritten page keeps its reference while the freeze manifest, which every
// run writes, names it (unchangedFreezes).

const (
	baselinesDir         = ".baselines"
	baselineRefSuffix    = ".ref"
	envBaselineDir       = "QITS_AUTOMATION_BASELINE_DIR"
	baselineManifestName = "manifest.json"
	freezeManifestName   = "manifest.json" // of @qits/angular, in the freeze directory
	baselineRepo         = "ci-baselines"
	baselineParallelism  = 8
	// freezesGlob are the frozen pages. A run writes them all, or with
	// Rules.ChangedOnly the changed ones; it always writes their manifest.
	freezesGlob = "**/testing/browser/freezes/**"
	// baselineSample is how many of the fold's references sampleMissing asks for.
	baselineSample = 16
	// maxBaselineBytes matches qits-artifacts' ci-baselines 64 MiB upload cap.
	maxBaselineBytes int64 = 64 << 20
)

// StagedBaseline is one changed or new baseline copied out of the worktree by
// the tokenless stage for PublishMain to upload to ci-baselines.
type StagedBaseline struct {
	Path      string `json:"path"`
	RefPath   string `json:"refPath"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	MediaType string `json:"mediaType"`
	Copy      string `json:"copy"`
}

// baselineGlobs are the working-tree baseline paths that move to ci-baselines
// when a repository opts in with .baselines/.
func baselineGlobs(kind string) []string {
	switch kind {
	case "cli-tapes":
		return []string{"tapes/recordings/**"}
	case "screenshot-baselines":
		return []string{"**/__screenshots__/**", freezesGlob}
	default:
		return nil
	}
}

var baselineMediaTypes = map[string]string{
	"png":   "image/png",
	"gif":   "image/gif",
	"html":  "text/html",
	"json":  "application/json",
	"woff2": "font/woff2",
}

func baselineMediaType(p string) string {
	base := path.Base(p)
	dot := strings.LastIndexByte(base, '.')
	if dot <= 0 || dot == len(base)-1 {
		return ""
	}
	return baselineMediaTypes[strings.ToLower(base[dot+1:])]
}

// hasBaselinesDir reports whether the fold's git tree carries .baselines/.
func hasBaselinesDir(tree map[string]entry) bool {
	for p := range tree {
		if strings.HasPrefix(p, baselinesDir+"/") {
			return true
		}
	}
	return false
}

// matchesBaselinePath reports whether p matches one of kind's baseline globs.
func matchesBaselinePath(kind, p string) bool {
	for _, g := range baselineGlobs(kind) {
		if dsl.MatchGlob(g, p) {
			return true
		}
	}
	return false
}

// baselineRefPath is the mirrored reference path for baseline file p.
func baselineRefPath(p string) string {
	return baselinesDir + "/" + p + baselineRefSuffix
}

// isBaselineRefPath reports whether p is a .baselines/<target>.ref whose
// target matches one of kind's baseline globs.
func isBaselineRefPath(kind, p string) bool {
	inner, ok := strings.CutPrefix(p, baselinesDir+"/")
	if !ok {
		return false
	}
	target, ok := strings.CutSuffix(inner, baselineRefSuffix)
	if !ok || target == "" {
		return false
	}
	return matchesBaselinePath(kind, target)
}

func formatBaselineRef(sha256Hex string, size int64) string {
	return fmt.Sprintf("sha256:%s %d\n", sha256Hex, size)
}

var baselineRefPattern = regexp.MustCompile(`^sha256:([0-9a-f]{64}) (0|[1-9][0-9]{0,18})\n$`)

func parseBaselineRef(raw []byte) (sha256Hex string, size int64, ok bool) {
	m := baselineRefPattern.FindSubmatch(raw)
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.ParseInt(string(m[2]), 10, 64)
	if err != nil {
		return "", 0, false
	}
	return string(m[1]), n, true
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] >= 0x7f {
			return false
		}
	}
	return true
}

// scanBaselines walks the worktree for rendered baseline files matching
// rules.Kind's baselineGlobs, compares each file's SHA-256 and size against
// the fold's tracked .baselines/<path>.ref, copies changed/new files into
// outDir, and returns the staged uploads, corresponding .ref git changes, and
// the set of .ref paths backed by a rendered file on disk. With
// rules.AllBaselines the unchanged files are staged too, each content once.
func scanBaselines(r *repo, root *os.Root, rules Rules, tree map[string]entry, outDir string) ([]StagedBaseline, []change, map[string]bool, error) {
	globs := baselineGlobs(rules.Kind)
	if len(globs) == 0 {
		return nil, nil, nil, nil
	}
	if outDir == "" || !filepath.IsAbs(outDir) || filepath.Clean(outDir) != outDir {
		return nil, nil, nil, fmt.Errorf("%s is not set for baseline staging", envBaselineDir)
	}
	var matched []string
	seen := 0
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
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
			if _, isGitlink := tree[p]; isGitlink || d.Name() == ".git" || d.Name() == "node_modules" || p == baselinesDir || nested(root, p) {
				return fs.SkipDir
			}
			return nil
		}
		if !matchesBaselinePath(rules.Kind, p) {
			return nil
		}
		if !safePath(p) {
			return fmt.Errorf("the run left %q, a baseline path no automation takes", p)
		}
		if !printableASCII(p) {
			return fmt.Errorf("the baseline path %q holds non-ASCII characters the store refuses", p)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("the run made %s a link; an automation never uploads a link", p)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("the run left %s as no file; an automation uploads only files", p)
		}
		if baselineMediaType(p) == "" {
			return fmt.Errorf("the run left %s, whose extension ci-baselines does not accept", p)
		}
		matched = append(matched, p)
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	sort.Strings(matched)

	var staged []StagedBaseline
	var refChanges []change
	handled, kept := map[string]bool{}, map[string]bool{}
	for i, p := range matched {
		refPath := baselineRefPath(p)
		copyPath := filepath.Join(outDir, "blob-"+strconv.Itoa(i))
		sum, size, err := copyAndHashBaseline(root, p, copyPath)
		if err != nil {
			return nil, nil, nil, err
		}
		handled[refPath] = true
		item := StagedBaseline{Path: p, RefPath: refPath, SHA256: sum, Size: size, MediaType: baselineMediaType(p), Copy: copyPath}

		wantRef := formatBaselineRef(sum, size)
		if e, ok := tree[refPath]; ok && e.mode == "100644" {
			existing, err := r.git(nil, "cat-file", "blob", e.id)
			if err != nil {
				_ = os.Remove(copyPath)
				return nil, nil, nil, err
			}
			if oldHash, oldSize, valid := parseBaselineRef(existing); valid && oldHash == sum && oldSize == size {
				if rules.AllBaselines && !kept[sum] {
					kept[sum] = true
					staged = append(staged, item)
				} else {
					_ = os.Remove(copyPath)
				}
				continue
			}
		}

		refCopy := filepath.Join(r.work, "baseline-ref-"+strconv.Itoa(i))
		if err := os.WriteFile(refCopy, []byte(wantRef), 0o600); err != nil {
			return nil, nil, nil, err
		}
		kept[sum] = true
		staged = append(staged, item)
		refChanges = append(refChanges, change{
			path: refPath,
			mode: "100644",
			copy: refCopy,
		})
	}
	return staged, refChanges, handled, nil
}

// hasBaselines reports whether a fold's paths hold .baselines/.
func hasBaselines(tree []string) bool {
	return slices.ContainsFunc(tree, func(p string) bool { return strings.HasPrefix(p, baselinesDir+"/") })
}

// unchangedFreezes adds to handled the references of the pages a run with
// Rules.ChangedOnly left out: those a manifest it wrote names. A page the
// manifest names with neither a file nor a reference is an error.
func unchangedFreezes(root *os.Root, kind string, tree map[string]entry, handled map[string]bool) error {
	for _, refPath := range slices.Sorted(maps.Keys(handled)) {
		p, _ := referenceTarget(kind, refPath)
		if path.Base(p) != freezeManifestName || !dsl.MatchGlob(freezesGlob, p) {
			continue
		}
		in, _, err := openFile(root, p)
		if err != nil {
			return err
		}
		var manifest struct {
			Freezes []struct {
				File string `json:"file"`
			} `json:"freezes"`
		}
		err = json.NewDecoder(io.LimitReader(in, maxBaselineBytes)).Decode(&manifest)
		in.Close()
		if err != nil {
			return fmt.Errorf("the run left %s, which is no freeze manifest: %w", p, err)
		}
		for _, f := range manifest.Freezes {
			page := baselineRefPath(path.Join(path.Dir(p), f.File))
			if _, ok := tree[page]; !ok && !handled[page] {
				return fmt.Errorf("%s names %s, which has neither a file nor a reference", p, f.File)
			}
			handled[page] = true
		}
	}
	return nil
}

// orphanFreezes are the fold's references of frozen pages the run did not
// write, but for those it removed itself and those it left out as unchanged
// (unchangedFreezes). No page backs such a reference any more: a spec was deleted or a shot renamed.
// The release fetches every freeze's blob, and on a new platform no run can
// upload this one's (qits-4843). A run that wrote no freeze at all says nothing
// about them.
func orphanFreezes(kind string, tree map[string]entry, handled map[string]bool, changes []change) []change {
	ref := func(p string) bool { return isBaselineRefPath(kind, p) && dsl.MatchGlob(freezesGlob, p) }
	wrote := false
	for p := range handled {
		wrote = wrote || ref(p)
	}
	if !wrote {
		return nil
	}
	gone := map[string]bool{}
	for _, c := range changes {
		gone[c.path] = c.removed
	}
	var out []change
	for p := range tree {
		if ref(p) && !handled[p] && !gone[p] {
			out = append(out, change{path: p, removed: true})
		}
	}
	return out
}

func copyAndHashBaseline(root *os.Root, p, dst string) (string, int64, error) {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, err
	}
	sum, n, err := hashBaseline(root, p, out)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(dst)
		return "", 0, err
	}
	return sum, n, nil
}

// hashBaseline is the SHA-256 and size of the rendered file p, which it
// copies to out: a file of at most maxBaselineBytes, never a link.
func hashBaseline(root *os.Root, p string, out io.Writer) (string, int64, error) {
	in, info, err := openFile(root, p)
	if err != nil {
		return "", 0, err
	}
	defer in.Close()
	if info.Size() > maxBaselineBytes {
		return "", 0, fmt.Errorf("the run left %s at %d bytes; ci-baselines accepts at most %d", p, info.Size(), maxBaselineBytes)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), io.LimitReader(in, maxBaselineBytes+1))
	if err != nil {
		return "", 0, err
	}
	if n > maxBaselineBytes {
		return "", 0, fmt.Errorf("the run left %s over %d bytes", p, maxBaselineBytes)
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// baselineRegistryBase is the artifacts store's origin; tests override it.
var baselineRegistryBase = func(domain string) string { return "https://registry.qits." + domain }

// baselineHTTPClient is the HTTP client for ci-baselines uploads; tests override it.
var baselineHTTPClient = &http.Client{Timeout: 5 * time.Minute}

// baselineRetryWaits is the backoff schedule for transient 5xx/transport errors; tests override it.
var baselineRetryWaits = []time.Duration{0, 1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second}

// BaselineStore is the ci-baselines HTTP client used by the automation publish
// step (and exercised directly by the consumer pact tests in internal/contracts).
type BaselineStore struct {
	base, token, repoName string
	client                *http.Client
}

// NewBaselineStore constructs a BaselineStore against base.
func NewBaselineStore(base, token, repoName string, client *http.Client) *BaselineStore {
	if client == nil {
		client = baselineHTTPClient
	}
	return &BaselineStore{base: base, token: token, repoName: repoName, client: client}
}

// do builds and sends one HTTP request to qits-artifacts.
func (b *BaselineStore) do(ctx context.Context, method, target string, body io.Reader, size int64, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if size >= 0 {
		req.ContentLength = size
	}
	req.Header.Set("Authorization", "Bearer "+b.token)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return b.client.Do(req)
}

func (b *BaselineStore) blobURL(sha256Hex string) string {
	return strings.TrimRight(b.base, "/") + "/artifacts/api/repositories/" + baselineRepo + "/blobs/" + sha256Hex
}

func (b *BaselineStore) uploadURL() string {
	return strings.TrimRight(b.base, "/") + "/artifacts/api/repositories/" + baselineRepo + "/blobs"
}

type baselineError struct {
	transient bool
	msg       string
}

func (e *baselineError) Error() string { return e.msg }

// Has reports whether ci-baselines already holds sha256Hex.
func (b *BaselineStore) Has(ctx context.Context, sha256Hex string) (bool, error) {
	var lastErr error
	for _, wait := range baselineRetryWaits {
		if wait > 0 {
			select {
			case <-ctx.Done():
				return false, &baselineError{transient: true, msg: ctx.Err().Error()}
			case <-time.After(wait):
			}
		}
		res, err := b.do(ctx, http.MethodHead, b.blobURL(sha256Hex), nil, -1, nil)
		if err != nil {
			lastErr = &baselineError{transient: true, msg: fmt.Sprintf("HEAD %s: %v", sha256Hex, err)}
			continue
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		switch {
		case res.StatusCode == http.StatusOK:
			return true, nil
		case res.StatusCode == http.StatusNotFound:
			return false, nil
		case res.StatusCode == http.StatusBadGateway || res.StatusCode == http.StatusServiceUnavailable || res.StatusCode == http.StatusGatewayTimeout:
			lastErr = &baselineError{transient: true, msg: fmt.Sprintf("HEAD %s answered HTTP %d", sha256Hex, res.StatusCode)}
			continue
		default:
			return false, &baselineError{transient: res.StatusCode >= 500, msg: fmt.Sprintf("HEAD %s answered HTTP %d", sha256Hex, res.StatusCode)}
		}
	}
	return false, lastErr
}

// Upload sends item's staged bytes to ci-baselines and verifies the returned id.
func (b *BaselineStore) Upload(ctx context.Context, item StagedBaseline) error {
	var lastErr error
	headers := map[string]string{
		"Content-Type":                         item.MediaType,
		"X-Artifacts-Meta-git.repository.name": b.repoName,
		"X-Artifacts-Meta-qits.path":           item.Path,
	}
	for _, wait := range baselineRetryWaits {
		if wait > 0 {
			select {
			case <-ctx.Done():
				return &baselineError{transient: true, msg: ctx.Err().Error()}
			case <-time.After(wait):
			}
		}
		f, err := os.Open(item.Copy)
		if err != nil {
			return &baselineError{msg: fmt.Sprintf("open staged %s: %v", item.Path, err)}
		}
		res, err := b.do(ctx, http.MethodPost, b.uploadURL(), f, item.Size, headers)
		f.Close()
		if err != nil {
			lastErr = &baselineError{transient: true, msg: fmt.Sprintf("upload %s: %v", item.Path, err)}
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		res.Body.Close()
		switch {
		case res.StatusCode == http.StatusOK || res.StatusCode == http.StatusCreated:
			var reply struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(body, &reply); err != nil || strings.ToLower(strings.TrimPrefix(reply.ID, "sha256:")) != item.SHA256 {
				return &baselineError{msg: fmt.Sprintf("upload %s answered unexpected content id %q (want %s)", item.Path, reply.ID, item.SHA256)}
			}
			return nil
		case res.StatusCode == http.StatusBadGateway || res.StatusCode == http.StatusServiceUnavailable || res.StatusCode == http.StatusGatewayTimeout:
			lastErr = &baselineError{transient: true, msg: fmt.Sprintf("upload %s answered HTTP %d: %s", item.Path, res.StatusCode, strings.TrimSpace(string(body)))}
			continue
		default:
			return &baselineError{transient: res.StatusCode >= 500, msg: fmt.Sprintf("upload %s answered HTTP %d: %s", item.Path, res.StatusCode, strings.TrimSpace(string(body)))}
		}
	}
	return lastErr
}

// sampleMissing asks the store for a few of the references the fold holds of
// kind, picked at random, and says whether it lacks one. Asking for all of them
// would cost thousands of requests a run. Only the kind whose run renders every
// file is asked about: cli-tapes plays a GIF only when its golden changed.
func sampleMissing(ctx context.Context, r *repo, kind, base, domain, token string) (bool, error) {
	if kind != "screenshot-baselines" || domain == "" || token == "" {
		return false, nil
	}
	tree, err := treeOf(r, base)
	if err != nil {
		return false, err
	}
	var refs []string
	for p := range tree {
		if isBaselineRefPath(kind, p) {
			refs = append(refs, p)
		}
	}
	rand.Shuffle(len(refs), func(i, j int) { refs[i], refs[j] = refs[j], refs[i] })
	store := NewBaselineStore(baselineRegistryBase(domain), token, "", baselineHTTPClient)
	for _, p := range refs[:min(baselineSample, len(refs))] {
		raw, err := r.git(nil, "cat-file", "blob", tree[p].id)
		if err != nil {
			return false, err
		}
		sum, _, ok := parseBaselineRef(raw)
		if !ok {
			continue
		}
		if held, err := store.Has(ctx, sum); err != nil || !held {
			return err == nil, err
		}
	}
	return false, nil
}

// verifyStagedBaseline ensures copy lives directly inside outDir and its bytes
// match item.SHA256 and item.Size before the tokenized step sends them.
func verifyStagedBaseline(outDir string, item StagedBaseline) error {
	cleanDir := filepath.Clean(outDir)
	cleanCopy := filepath.Clean(item.Copy)
	if filepath.Dir(cleanCopy) != cleanDir {
		return fmt.Errorf("staged baseline %s is outside the staging directory", item.Path)
	}
	f, err := os.Open(cleanCopy)
	if err != nil {
		return fmt.Errorf("staged baseline %s cannot be opened: %v", item.Path, err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxBaselineBytes+1))
	if err != nil {
		return fmt.Errorf("staged baseline %s cannot be read: %v", item.Path, err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if n != item.Size || got != item.SHA256 {
		return fmt.Errorf("staged baseline %s digest mismatch (got sha256:%s %d, want sha256:%s %d)",
			item.Path, got, n, item.SHA256, item.Size)
	}
	return nil
}

// uploadBaselines uploads every staged baseline to ci-baselines in parallel.
// Returns (exitCode, error) where exitCode is 0 on success, ExitPushRefused on
// transient/5xx failures, or 1 on policy/4xx failures.
func uploadBaselines(ctx context.Context, domain, repoName, token, outDir string, items []StagedBaseline, stdout, stderr io.Writer) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	if domain == "" {
		return 2, errors.New("QITS_DOMAIN is not set; cannot upload baselines")
	}
	if repoName == "" {
		return 2, errors.New("QITS_CI_REPO_NAME is not set; cannot label baseline uploads")
	}
	if token == "" {
		return 2, errors.New("QITS_TOKEN is not set; cannot upload baselines")
	}
	for _, item := range items {
		if err := verifyStagedBaseline(outDir, item); err != nil {
			return 1, err
		}
	}

	store := NewBaselineStore(baselineRegistryBase(domain), token, repoName, baselineHTTPClient)

	type result struct {
		item     StagedBaseline
		uploaded bool
		err      error
	}
	results := make([]result, len(items))
	sem := make(chan struct{}, min(baselineParallelism, len(items)))
	var wg sync.WaitGroup
	for i, item := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, it StagedBaseline) {
			defer wg.Done()
			defer func() { <-sem }()
			present, err := store.Has(ctx, it.SHA256)
			if err != nil {
				results[idx] = result{item: it, err: err}
				return
			}
			if present {
				results[idx] = result{item: it, uploaded: false}
				return
			}
			if err := store.Upload(ctx, it); err != nil {
				results[idx] = result{item: it, err: err}
				return
			}
			results[idx] = result{item: it, uploaded: true}
		}(i, item)
	}
	wg.Wait()

	uploaded, stored := 0, 0
	var errs []error
	allTransient := true
	for _, res := range results {
		if res.err != nil {
			errs = append(errs, res.err)
			var be *baselineError
			if !errors.As(res.err, &be) || !be.transient {
				allTransient = false
			}
			continue
		}
		if res.uploaded {
			uploaded++
		} else {
			stored++
		}
	}
	fmt.Fprintf(stdout, "baselines: %d file(s), %d uploaded, %d already stored\n", len(items), uploaded, stored)
	if len(errs) > 0 {
		for i, err := range errs {
			if i == 20 {
				fmt.Fprintf(stderr, "qits-release: ... and %d more baseline upload error(s)\n", len(errs)-20)
				break
			}
			fmt.Fprintf(stderr, "qits-release: %s\n", redact(err.Error()))
		}
		code := 1
		if allTransient {
			code = ExitPushRefused
		}
		return code, fmt.Errorf("%d of %d baseline(s) could not be uploaded to %s", len(errs), len(items), baselineRepo)
	}
	return 0, nil
}

func writeBaselineManifest(outDir string, items []StagedBaseline) error {
	if len(items) == 0 {
		return nil
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(outDir, baselineManifestName), raw, 0o600)
}

func readBaselineManifest(outDir string) ([]StagedBaseline, error) {
	if outDir == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(outDir, baselineManifestName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var items []StagedBaseline
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("staged baseline manifest is unreadable: %v", err)
	}
	return items, nil
}

// Verify that our buffer helper matches bytes.Equal if needed.
var _ = bytes.Equal
