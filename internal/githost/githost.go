// Package githost is this service's client of the githost: the repository
// row (with its short slug), files at a revision, a branch's head, the
// merge API that makes a request's fold, and the reads of a commit against
// a base (its log, its changed files, one file's diff, and a submodule it
// moves), and which commit added each operation of a pact file.
package githost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// Repository is the githost's repository row, as far as this service reads it.
// ProjectSlug is "" when the githost knows none.
type Repository struct {
	ID          string  `json:"id"`
	ProjectSlug string  `json:"projectSlug"`
	Name        *string `json:"name"`
	MainBranch  *string `json:"mainBranch"`
	Archetype   *string `json:"archetype"`
	ShortSlug   *string `json:"shortSlug"`
	Archived    bool    `json:"archived"`
	// Names are every name the repository had, its former ones too.
	Names []string `json:"names"`
}

// Main is the repository's main branch, "main" when the row names none.
func (r Repository) Main() string {
	if r.MainBranch == nil || strings.TrimSpace(*r.MainBranch) == "" {
		return "main"
	}
	return *r.MainBranch
}

// Branch is where a branch stands.
type Branch struct {
	Ref     string   `json:"ref"`
	SHA     string   `json:"sha"`
	Parents []string `json:"parents"`
	Message string   `json:"message"`
}

// Merge asks the githost to fold sources into target.
type Merge struct {
	Target    string   `json:"target"`
	Sources   []string `json:"sources"`
	Message   string   `json:"message"`
	Author    Author   `json:"author"`
	ProjectID string   `json:"projectId,omitempty"`
	RepoName  string   `json:"repoName,omitempty"`
	// VersionPins and GitlinkPins let the githost decide version-only and
	// submodule-pin conflicts, as the Java flow asks it to.
	VersionPins bool `json:"versionPins"`
	GitlinkPins bool `json:"gitlinkPins"`
	// Rebuild builds the fold from the sources alone, never onto the old fold.
	Rebuild bool `json:"rebuild"`
	// ExpectedTargetSha is where the caller read the target standing, NoSha
	// for a target that must not be there yet: a target standing elsewhere
	// answers 409 ref-moved, ErrRefMoved.
	ExpectedTargetSha string `json:"expectedTargetSha,omitempty"`
}

// NoSha is the expected sha of a ref that must not exist yet.
const NoSha = "0000000000000000000000000000000000000000"

// Author is who the fold commit names.
type Author struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// The outcomes of a merge.
const (
	Merged        = "merged"
	FastForward   = "fast-forward"
	Unchanged     = "unchanged"
	Conflicted    = "conflicted"
	MissingSource = "missing-source"
)

// MergeResult is what a merge came to. Outcome says which fields are set.
type MergeResult struct {
	Outcome string
	// SHA is the target's tip after a merged, fast-forward or unchanged fold.
	SHA string
	// Parents are the heads of a merged fold, in source order; for a single
	// head, the parents of that commit.
	Parents []string
	// Skipped are the sources another source contains, as they were spelled.
	Skipped []string
	// Conflict is the githost's merge-conflict answer, as it sent it.
	Conflict json.RawMessage
	// Source is the source the githost does not have.
	Source string
}

// ErrNotFound means the githost answered that the thing asked for is not there.
var ErrNotFound = errors.New("githost: not found")

// ErrNoSuchRev means the githost does not hold a commit a read names: the
// commit or its base.
var ErrNoSuchRev = errors.New("githost: no such commit")

// ErrRefused means the githost refused the read as asked (400): a path or
// a revision it does not take.
var ErrRefused = errors.New("githost: refused")

// ErrTooLarge means the githost answers no text for a file, because it is
// over MaxTextBytes; ErrBinary, because it is no text.
var (
	ErrTooLarge = errors.New("too large")
	ErrBinary   = errors.New("binary")
)

// MaxTextBytes is the largest file the githost's file read answers as text.
const MaxTextBytes = 2 << 20

// Client calls the githost. Every call carries the service's own bearer.
type Client struct {
	// BaseURL is the githost's origin, e.g. https://githost.qits.<domain>.
	BaseURL string
	// HTTP makes the calls; it adds the bearer.
	HTTP *http.Client
}

// New returns a client for the githost at base, sending the bearer of tokens.
func New(base string, tokens httpx.TokenSource) *Client {
	base = strings.TrimRight(base, "/")
	t := &httpx.Transport{Tokens: tokens, AllowedHosts: []string{base}}
	return &Client{BaseURL: base, HTTP: &http.Client{Transport: t, Timeout: 60 * time.Second}}
}

// Repository reads the repository row; ErrNotFound when there is none.
func (c *Client) Repository(ctx context.Context, repoID string) (Repository, error) {
	var answer struct {
		Repository Repository `json:"repository"`
	}
	status, body, err := c.do(ctx, http.MethodGet, "/githost/api/repository-records/"+url.PathEscape(repoID), nil)
	switch {
	case err != nil:
		return Repository{}, err
	case status == http.StatusNotFound:
		return Repository{}, ErrNotFound
	case status != http.StatusOK:
		return Repository{}, answered(status, body)
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return Repository{}, fmt.Errorf("githost: a repository row that is no JSON: %w", err)
	}
	return answer.Repository, nil
}

// ProjectRepositories reads a project's repository rows; project is its id or slug.
func (c *Client) ProjectRepositories(ctx context.Context, project string) ([]Repository, error) {
	var answer struct {
		Repositories []Repository `json:"repositories"`
	}
	status, body, err := c.do(ctx, http.MethodGet, "/githost/api/projects/"+url.PathEscape(project)+"/repositories", nil)
	switch {
	case err != nil:
		return nil, err
	case status != http.StatusOK:
		return nil, answered(status, body)
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, fmt.Errorf("githost: a repository list that is no JSON: %w", err)
	}
	return answer.Repositories, nil
}

// Tags reads the names of a repository's tags; ErrNotFound when there is
// no such repository.
func (c *Client) Tags(ctx context.Context, repoID string) ([]string, error) {
	tags, err := c.TagList(ctx, repoID)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(tags))
	for _, t := range tags {
		names = append(names, t.Name)
	}
	return names, nil
}

// Tag is one tag of a repository and the commit it names.
type Tag struct {
	Name      string `json:"name"`
	CommitSha string `json:"commitSha"`
}

// TagList reads a repository's tags with their commits; ErrNotFound when
// there is no such repository.
func (c *Client) TagList(ctx context.Context, repoID string) ([]Tag, error) {
	var answer struct {
		Tags []Tag `json:"tags"`
	}
	status, body, err := c.do(ctx, http.MethodGet, "/githost/api/repositories/"+url.PathEscape(repoID)+"/tags", nil)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound:
		return nil, ErrNotFound
	case status != http.StatusOK:
		return nil, answered(status, body)
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, fmt.Errorf("githost: a tag list that is no JSON: %w", err)
	}
	return answer.Tags, nil
}

// Tree reads the paths of every file of a repository at rev (no gitlinks);
// ErrNoSuchRev or ErrNotFound when the githost has neither.
func (c *Client) Tree(ctx context.Context, repoID, rev string) ([]string, error) {
	var out struct {
		Paths []string `json:"paths"`
	}
	err := c.read(ctx, "/githost/api/repositories/"+url.PathEscape(repoID)+"/tree?"+url.Values{"rev": {rev}}.Encode(), &out)
	return out.Paths, err
}

// File reads one text file at rev; ErrNotFound when the repository, the
// revision or the path is not there, ErrTooLarge or ErrBinary when it is no
// text the githost answers, ErrRefused when it does not take the path.
func (c *Client) File(ctx context.Context, repoID, rev, path string) (string, error) {
	q := url.Values{"rev": {rev}, "path": {path}}
	status, body, err := c.do(ctx, http.MethodGet, "/githost/api/repositories/"+url.PathEscape(repoID)+"/file?"+q.Encode(), nil)
	switch {
	case err != nil:
		return "", err
	case status == http.StatusNotFound:
		return "", ErrNotFound
	case status == http.StatusBadRequest:
		return "", fmt.Errorf("%w: %w", ErrRefused, answered(status, body))
	case status != http.StatusOK:
		return "", answered(status, body)
	}
	var file struct {
		Binary  bool   `json:"binary"`
		Size    int64  `json:"size"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(body, &file); err != nil {
		return "", fmt.Errorf("githost: a file answer that is no JSON: %w", err)
	}
	if file.Binary {
		why := ErrBinary
		if file.Size > MaxTextBytes {
			why = ErrTooLarge
		}
		return "", fmt.Errorf("githost: %s at %s is %w", path, rev, why)
	}
	return file.Content, nil
}

// MaxRawBytes is the largest blob the githost's raw read answers; past it
// the githost answers 413.
const MaxRawBytes = 16 << 20

// Raw reads one file's bytes at rev as git holds them, binary or not (a
// link's are its target); ErrNotFound when the repository, the revision or
// the path is not there.
func (c *Client) Raw(ctx context.Context, repoID, rev, path string) ([]byte, error) {
	q := url.Values{"rev": {rev}, "path": {path}}
	status, body, err := c.do(ctx, http.MethodGet, "/githost/api/repositories/"+url.PathEscape(repoID)+"/raw?"+q.Encode(), nil)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound:
		return nil, ErrNotFound
	case status != http.StatusOK:
		return nil, answered(status, body)
	case len(body) > MaxRawBytes:
		return nil, fmt.Errorf("githost: %s at %s is over %d bytes", path, rev, MaxRawBytes)
	}
	return body, nil
}

// Branch reads where a branch stands; ErrNotFound when it is not there.
func (c *Client) Branch(ctx context.Context, repoID, name string) (Branch, error) {
	status, body, err := c.do(ctx, http.MethodGet, "/githost/api/repositories/"+url.PathEscape(repoID)+"/branches/"+escapeBranch(name), nil)
	switch {
	case err != nil:
		return Branch{}, err
	case status == http.StatusNotFound:
		return Branch{}, ErrNotFound
	case status != http.StatusOK:
		return Branch{}, answered(status, body)
	}
	var b Branch
	if err := json.Unmarshal(body, &b); err != nil {
		return Branch{}, fmt.Errorf("githost: a branch answer that is no JSON: %w", err)
	}
	return b, nil
}

// Merge folds m.Sources into m.Target. An error means no answer that
// decides anything: the caller folds again later. ErrRefMoved: the target
// no longer stands at m.ExpectedTargetSha.
func (c *Client) Merge(ctx context.Context, repoID string, m Merge) (MergeResult, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return MergeResult{}, err
	}
	status, body, err := c.do(ctx, http.MethodPost, "/githost/api/repositories/"+url.PathEscape(repoID)+"/merges", raw)
	if err != nil {
		return MergeResult{}, err
	}
	var answer struct {
		Error   string          `json:"error"`
		Detail  string          `json:"detail"`
		Outcome string          `json:"outcome"`
		SHA     string          `json:"sha"`
		Parents []string        `json:"parents"`
		Skipped []string        `json:"skipped"`
		Conf    json.RawMessage `json:"conflicts"`
	}
	_ = json.Unmarshal(body, &answer)
	switch {
	case status == http.StatusOK && answer.SHA != "" &&
		(answer.Outcome == Merged || answer.Outcome == FastForward || answer.Outcome == Unchanged):
		return MergeResult{Outcome: answer.Outcome, SHA: answer.SHA, Parents: answer.Parents, Skipped: answer.Skipped}, nil
	case status == http.StatusNotFound && answer.Error == "no-such-source":
		// The one definitive 404: a missing repository may yet appear.
		return MergeResult{Outcome: MissingSource, Source: answer.Detail}, nil
	case status == http.StatusConflict && answer.Error == "merge-conflict":
		return MergeResult{Outcome: Conflicted, Conflict: json.RawMessage(body)}, nil
	case status == http.StatusConflict && answer.Error == "ref-moved":
		// The target moved past the head the caller read: nothing merged.
		return MergeResult{}, fmt.Errorf("%w: %s", ErrRefMoved, answered(status, body))
	}
	// A missing repository, a 5xx: nothing is decided.
	return MergeResult{}, answered(status, body)
}

// ErrRefMoved means the githost refused a write because the ref no longer
// stands where the write expected it (409 ref-moved).
var ErrRefMoved = errors.New("githost: the ref moved")

// ErrTagExists means the tag is taken (409 tag-exists).
var ErrTagExists = errors.New("githost: the tag exists")

// writeError reads a refused write's {error} code.
func writeError(status int, body []byte) error {
	var answer struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &answer)
	switch {
	case status == http.StatusConflict && answer.Error == "ref-moved":
		return fmt.Errorf("%w: %s", ErrRefMoved, answered(status, body))
	case status == http.StatusConflict && answer.Error == "tag-exists":
		return fmt.Errorf("%w: %s", ErrTagExists, answered(status, body))
	case status == http.StatusNotFound:
		return fmt.Errorf("%w: %s", ErrNotFound, answered(status, body))
	}
	return answered(status, body)
}

// KeepsGivenUp tells whether the githost keeps commit under the ref of a branch
// that was given up (qits-5025); false when it has no such ref or commit.
func (c *Client) KeepsGivenUp(ctx context.Context, repoID, branch, commit string) (bool, error) {
	return c.Contains(ctx, repoID, commit, "refs/qits/given-up/"+branch+"/"+commit)
}

// Contains tells whether commit is in the history of in, a commit or a ref;
// false also when the githost has no such repository, commit or ref.
func (c *Client) Contains(ctx context.Context, repoID, commit, in string) (bool, error) {
	var out struct {
		Contains bool `json:"contains"`
	}
	q := url.Values{"commit": {commit}, "in": {in}}
	err := c.read(ctx, "/githost/api/repositories/"+url.PathEscape(repoID)+"/contains?"+q.Encode(), &out)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return out.Contains, err
}

// DeleteBranch deletes a branch (DELETE …/branches/{name}, qits:system). A
// branch that is not there counts as deleted.
func (c *Client) DeleteBranch(ctx context.Context, repoID, name, projectID, repoName string) error {
	return c.deleteBranch(ctx, repoID, name, projectID, repoName, "")
}

// DeleteBranchIfAt deletes a branch only while it still points at expectedSHA
// (DELETE …/branches/{name}?expectedSha=<sha>, qits:system). A branch that is
// not there counts as deleted; one that moved returns ErrRefMoved.
func (c *Client) DeleteBranchIfAt(ctx context.Context, repoID, name, projectID, repoName, expectedSHA string) error {
	return c.deleteBranch(ctx, repoID, name, projectID, repoName, expectedSHA)
}

func (c *Client) deleteBranch(ctx context.Context, repoID, name, projectID, repoName, expectedSHA string) error {
	q := url.Values{}
	if projectID != "" {
		q.Set("projectId", projectID)
	}
	if repoName != "" {
		q.Set("repoName", repoName)
	}
	if expectedSHA != "" {
		q.Set("expectedSha", expectedSHA)
	}
	p := "/githost/api/repositories/" + url.PathEscape(repoID) + "/branches/" + escapeBranch(name)
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	status, body, err := c.do(ctx, http.MethodDelete, p, nil)
	switch {
	case err != nil:
		return err
	case status == http.StatusNoContent || status == http.StatusOK || status == http.StatusNotFound:
		return nil
	}
	return writeError(status, body)
}

// CommitFiles asks the githost to commit files onto a branch
// (POST …/commits, qits:system): one commit whose parent is Parent, written
// only while the branch stands at ExpectedOld.
type CommitFiles struct {
	Ref         string            `json:"ref"`
	Message     string            `json:"message"`
	Files       map[string]string `json:"files"`
	Author      Author            `json:"author"`
	ProjectID   string            `json:"projectId,omitempty"`
	RepoName    string            `json:"repoName,omitempty"`
	Parent      string            `json:"parent,omitempty"`
	ExpectedOld string            `json:"expectedOld,omitempty"`
}

// Committed is the commit the githost wrote. Outcome is committed, or
// unchanged when the files were already so.
type Committed struct {
	SHA     string `json:"sha"`
	Parent  string `json:"parent"`
	Outcome string `json:"outcome"`
}

// Commit writes c. ErrRefMoved: the branch moved past ExpectedOld.
func (c *Client) Commit(ctx context.Context, repoID string, cf CommitFiles) (Committed, error) {
	raw, err := json.Marshal(cf)
	if err != nil {
		return Committed{}, err
	}
	status, body, err := c.do(ctx, http.MethodPost, "/githost/api/repositories/"+url.PathEscape(repoID)+"/commits", raw)
	if err != nil {
		return Committed{}, err
	}
	if status != http.StatusOK && status != http.StatusCreated {
		return Committed{}, writeError(status, body)
	}
	var out Committed
	if json.Unmarshal(body, &out) != nil || !shaRule.MatchString(out.SHA) {
		return Committed{}, fmt.Errorf("githost: a commit answer with no commit: %s", answered(status, body))
	}
	return out, nil
}

// NewTag asks for an annotated tag (POST …/tags, qits:system).
type NewTag struct {
	Name      string `json:"name"`
	SHA       string `json:"sha"`
	Message   string `json:"message"`
	Author    Author `json:"author"`
	ProjectID string `json:"projectId,omitempty"`
	RepoName  string `json:"repoName,omitempty"`
}

// CreateTag writes the tag and answers the commit it points at.
// ErrTagExists: the name is taken.
func (c *Client) CreateTag(ctx context.Context, repoID string, t NewTag) (string, error) {
	raw, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	status, body, err := c.do(ctx, http.MethodPost, "/githost/api/repositories/"+url.PathEscape(repoID)+"/tags", raw)
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated && status != http.StatusOK {
		return "", writeError(status, body)
	}
	var out struct {
		Object string `json:"object"`
	}
	if json.Unmarshal(body, &out) != nil || !shaRule.MatchString(out.Object) {
		return "", fmt.Errorf("githost: a tag answer with no commit: %s", answered(status, body))
	}
	return out.Object, nil
}

var shaRule = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (c *Client) do(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("githost: %s %s: %w", method, path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, MaxRawBytes+1))
	if err != nil {
		return 0, nil, fmt.Errorf("githost: %s %s: %w", method, path, err)
	}
	return res.StatusCode, raw, nil
}

// escapeBranch escapes each segment of a branch name; the slashes stay.
func escapeBranch(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func answered(status int, body []byte) error {
	text := strings.TrimSpace(string(body))
	if len(text) > 300 {
		text = text[:300] + "…"
	}
	return fmt.Errorf("githost answered %d: %s", status, text)
}

// EmptyTree is git's empty tree: a base that reads a whole tree as added.
const EmptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// Commit is one commit of a log, as the githost answers it.
type Commit struct {
	Hash      string   `json:"hash"`
	ShortHash string   `json:"shortHash"`
	Author    string   `json:"author"`
	Email     string   `json:"email"`
	Date      string   `json:"date"`
	Message   string   `json:"message"`
	Files     []string `json:"files"`
	Parents   []string `json:"parents"`
}

// Log is the commits of base..tip, newest first. Truncated says the
// githost cut the list at its cap (1000).
type Log struct {
	Commits   []Commit `json:"commits"`
	Truncated bool     `json:"truncated"`
}

// FileChange is one changed path between a base and a commit.
type FileChange struct {
	Path       string  `json:"path"`
	OldPath    *string `json:"oldPath"`
	ChangeType string  `json:"changeType"`
	OldMode    *string `json:"oldMode"`
	NewMode    *string `json:"newMode"`
	OldSha     *string `json:"oldSha"`
	NewSha     *string `json:"newSha"`
}

// Gitlink reports whether either side of the change is a submodule pin.
func (f FileChange) Gitlink() bool {
	return f.OldMode != nil && *f.OldMode == "160000" || f.NewMode != nil && *f.NewMode == "160000"
}

// Changes is the files a commit changed against a base. Truncated says the
// githost cut the list at its cap (2000); Total counts every file.
type Changes struct {
	Files     []FileChange `json:"files"`
	Truncated bool         `json:"truncated"`
	Total     int          `json:"total"`
}

// FileDiff is the patch of one file. Truncated says the patch was over the
// githost's cap (1 MiB) and Diff is empty.
type FileDiff struct {
	Path       string `json:"path"`
	ChangeType string `json:"changeType"`
	Diff       string `json:"diff"`
	Truncated  bool   `json:"truncated"`
}

// Submodule is one gitlink a commit moves against a base, expanded into
// the submodule's own commits and files. Detail says where the githost's
// chain stopped, if it did.
type Submodule struct {
	Path string `json:"path"`
	// RepositoryName is the name of the submodule's repository, Name what
	// .gitmodules calls the submodule.
	RepositoryName *string      `json:"repositoryName"`
	Name           *string      `json:"name"`
	OldSha         *string      `json:"oldSha"`
	NewSha         *string      `json:"newSha"`
	Commits        []Commit     `json:"commits"`
	Files          []FileChange `json:"files"`
	Truncated      bool         `json:"truncated"`
	Detail         *string      `json:"detail"`
}

// Log reads the commits of base..tip; base is a commit or "" for the full
// history reachable from tip (a repository's first release). ErrNoSuchRev when
// the githost holds neither, ErrNotFound when it has no such repository.
func (c *Client) Log(ctx context.Context, repoID, tip, base string) (Log, error) {
	var out Log
	q := url.Values{"branch": {tip}}
	if base != "" {
		q.Set("parent", base)
	}
	return out, c.read(ctx, "/githost/api/repositories/"+url.PathEscape(repoID)+"/commits?"+q.Encode(), &out)
}

// Changes reads the files commit changed against base (a commit or
// EmptyTree).
func (c *Client) Changes(ctx context.Context, repoID, commit, base string) (Changes, error) {
	var out Changes
	return out, c.read(ctx, c.commitPath(repoID, commit, "/changes", url.Values{"parent": {base}}), &out)
}

// ChangesFrom reads the same list from its offset-th file on, one page of
// at most the githost's cap (qits-4002). A githost older than qits-4002
// ignores offset and answers the first page again.
func (c *Client) ChangesFrom(ctx context.Context, repoID, commit, base string, offset int) (Changes, error) {
	var out Changes
	q := url.Values{"parent": {base}, "offset": {strconv.Itoa(offset)}}
	return out, c.read(ctx, c.commitPath(repoID, commit, "/changes", q), &out)
}

// ChangesReader reads a commit's changes page by page. *Client is one.
type ChangesReader interface {
	Changes(ctx context.Context, repoID, commit, base string) (Changes, error)
	ChangesFrom(ctx context.Context, repoID, commit, base string, offset int) (Changes, error)
}

// maxChangePages bounds AllChanges: 100 pages of the githost's 2000 files.
const maxChangePages = 100

// AllChanges reads every page of commit's changes against base
// (qits-4002): the githost answers at most 2000 files a page, and a
// screenshot-baselines commit of the landing app changes more than 7000.
// The answer stays Truncated when a page brings a path already read (a
// githost older than qits-4002 ignores the offset and answers the first
// page again) or the pages run out.
func AllChanges(ctx context.Context, gh ChangesReader, repoID, commit, base string) (Changes, error) {
	all, err := gh.Changes(ctx, repoID, commit, base)
	if err != nil {
		return all, err
	}
	seen := make(map[string]bool, len(all.Files))
	for _, f := range all.Files {
		seen[f.Path] = true
	}
	for range maxChangePages {
		if !all.Truncated {
			return all, nil
		}
		page, err := gh.ChangesFrom(ctx, repoID, commit, base, len(all.Files))
		if err != nil {
			return all, err
		}
		if len(page.Files) == 0 {
			return all, nil
		}
		for _, f := range page.Files {
			if seen[f.Path] {
				return all, nil
			}
			seen[f.Path] = true
		}
		all.Files = append(all.Files, page.Files...)
		all.Truncated = page.Truncated
	}
	return all, nil
}

// Diff reads the patch of path in commit against base.
func (c *Client) Diff(ctx context.Context, repoID, commit, base, path string) (FileDiff, error) {
	return c.DiffFrom(ctx, repoID, commit, base, path, "")
}

// DiffFrom reads the patch of path in commit against base, where the file
// was oldPath in base (a rename): the githost passes both paths, so git
// pairs them and the patch reads as the rename's edits, not as an added
// file (qits-3639). An empty oldPath is Diff.
func (c *Client) DiffFrom(ctx context.Context, repoID, commit, base, path, oldPath string) (FileDiff, error) {
	var out FileDiff
	q := url.Values{"parent": {base}, "path": {path}}
	if oldPath != "" && oldPath != path {
		q.Set("oldPath", oldPath)
	}
	return out, c.read(ctx, c.commitPath(repoID, commit, "/diff", q), &out)
}

// Submodule reads the gitlink at path that commit moves against base.
func (c *Client) Submodule(ctx context.Context, repoID, commit, base, path string) (Submodule, error) {
	var out Submodule
	return out, c.read(ctx, c.commitPath(repoID, commit, "/submodule", url.Values{"parent": {base}, "path": {path}}), &out)
}

// SubmoduleDiff reads the patch of file inside the submodule at path,
// between the two pins commit moves it between against base.
func (c *Client) SubmoduleDiff(ctx context.Context, repoID, commit, base, path, file string) (FileDiff, error) {
	var out FileDiff
	q := url.Values{"parent": {base}, "path": {path}, "file": {file}}
	return out, c.read(ctx, c.commitPath(repoID, commit, "/submodule/diff", q), &out)
}

// Introduction is the commit that added one operation's interaction to a
// pact file (findIntroductions, qits-3721), with the work items its
// subject names.
type Introduction struct {
	OperationID  string   `json:"operationId"`
	Hash         string   `json:"hash"`
	ShortHash    string   `json:"shortHash"`
	Subject      string   `json:"subject"`
	AuthorName   string   `json:"authorName"`
	AuthorEmail  string   `json:"authorEmail"`
	Date         string   `json:"date"`
	QualifiedIDs []string `json:"qualifiedIds"`
}

// Introductions is which commit added each operation a pact file records
// at a revision. Untraced are the operations whose introduction lies past
// the githost's walk (300 commits); Truncated says the walk was cut.
type Introductions struct {
	CommitSha     string         `json:"commitSha"`
	Introductions []Introduction `json:"introductions"`
	Absent        []string       `json:"absent"`
	Untraced      []string       `json:"untraced"`
	Truncated     bool           `json:"truncated"`
}

// Introductions reads which commit added each operation the pact file at
// path records as of rev. ErrNoSuchRev or ErrNotFound when the githost
// holds neither the revision nor the repository or the file; a file that
// is no pact (422) is an error that decides nothing.
func (c *Client) Introductions(ctx context.Context, repoID, rev, path string) (Introductions, error) {
	var out Introductions
	q := url.Values{"path": {path}, "rev": {rev}}
	return out, c.read(ctx, "/githost/api/repositories/"+url.PathEscape(repoID)+"/introductions?"+q.Encode(), &out)
}

func (c *Client) commitPath(repoID, commit, read string, q url.Values) string {
	return "/githost/api/repositories/" + url.PathEscape(repoID) + "/commits/" + url.PathEscape(commit) + read + "?" + q.Encode()
}

// read GETs path into out. A 404 is ErrNoSuchRev or ErrNotFound, by the
// githost's error; a 400 is ErrRefused; any other answer but 200 is an
// error that decides nothing.
func (c *Client) read(ctx context.Context, path string, out any) error {
	status, body, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	switch status {
	case http.StatusOK:
	case http.StatusNotFound:
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil && e.Error == "no-such-rev" {
			return ErrNoSuchRev
		}
		return ErrNotFound
	case http.StatusBadRequest:
		return fmt.Errorf("%w: %w", ErrRefused, answered(status, body))
	default:
		return answered(status, body)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("githost: an answer to %s that is no JSON: %w", path, err)
	}
	return nil
}
