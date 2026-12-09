package dsl

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// The only config and HEAD a request's object store holds: checkout.sh
// writes them (qits_store_config, qits_store_head) and puts them back.
const (
	StoreConfig = "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n[gc]\n\tauto = 0\n[maintenance]\n\tauto = false"
	StoreHead   = "ref: refs/heads/qits-none"
)

var (
	projectIDRule = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	repoNameRule  = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]{0,99}$`)
)

// BorrowLine is the one line a request's store may hold in
// objects/info/alternates (qits-3545): the node git mirror's objects of
// the repository, as checkout.sh writes it. "" when the project id is no
// UUID or the name no repository name: then the store borrows nothing.
func BorrowLine(projectID, name string) string {
	if !projectIDRule.MatchString(projectID) || !repoNameRule.MatchString(name) || strings.Contains(name, "..") {
		return ""
	}
	return NodeGitObjects(projectID, name)
}

// CheckStore checks a request's object store at dir as checkout.sh's
// qits_trust does, before a step runs git in it with a token in reach: its
// config and HEAD are qits-release's, it holds nothing but objects, refs,
// worktrees, packed-refs and git's lock files, and objects/info/alternates
// is absent or exactly borrow, the node mirror's line. It changes nothing;
// a difference is an error that names it.
func CheckStore(dir, borrow string) error {
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return fmt.Errorf("the request's object store %s is no directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name, mode := e.Name(), e.Type()
		switch {
		case (name == "HEAD" || name == "config" || strings.HasSuffix(name, ".lock")) && mode.IsRegular():
		case (name == "objects" || name == "refs" || name == "worktrees") && mode.IsDir():
		case name == "packed-refs" && mode.IsRegular():
		default:
			return fmt.Errorf("the request's object store holds %s, which qits-release does not write", name)
		}
	}
	if !holds(filepath.Join(dir, "config"), StoreConfig) {
		return fmt.Errorf("the request's object store has a config qits-release did not write")
	}
	if !holds(filepath.Join(dir, "HEAD"), StoreHead) {
		return fmt.Errorf("the request's object store has a HEAD qits-release did not write")
	}
	if _, err := os.Lstat(filepath.Join(dir, "objects", "info", "http-alternates")); err == nil {
		return fmt.Errorf("the request's object store names an http alternate")
	}
	alternates := filepath.Join(dir, "objects", "info", "alternates")
	if _, err := os.Lstat(alternates); err == nil && (borrow == "" || !holds(alternates, borrow)) {
		return fmt.Errorf("the request's object store names an alternate other than the node git mirror's")
	}
	return nil
}

// holds says whether the file p is a regular file of exactly text and one
// newline. At most that many bytes and one more are read.
func holds(p, text string) bool {
	info, err := os.Lstat(p)
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(text)+1) {
		return false
	}
	f, err := os.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, int64(len(text)+2)))
	return err == nil && string(b) == text+"\n"
}
