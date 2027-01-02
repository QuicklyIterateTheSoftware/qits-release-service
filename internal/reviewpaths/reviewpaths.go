// Package reviewpaths parses, validates, and matches the configurable
// review-paths setting in .config/qits/release-requests.yml (qits-6232).
//
// It is shared between runtime requirement evaluation (internal/requests) and
// fold-time CI consistency checks (internal/consistency) so both enforce the
// exact same schema, validation rules, and path-matching semantics.
package reviewpaths

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// FilePath is the repository-relative path of the release-requests settings
// file.
const FilePath = ".config/qits/release-requests.yml"

// ParseResult holds the parsed settings from .config/qits/release-requests.yml.
type ParseResult struct {
	// ManualReview is true when manual-review: true is set.
	ManualReview bool
	// ReviewPaths are the validated, deduplicated review-paths entries in
	// declaration order.
	ReviewPaths []string
	// ParseErr is non-nil when the YAML document is malformed or not a mapping.
	ParseErr error
	// ReviewPathsErr is non-nil when the document is a valid YAML mapping but
	// its review-paths value is invalid.
	ReviewPathsErr error
}

// Parse parses raw bytes of .config/qits/release-requests.yml.
//
// Empty, comment-only, or null documents are valid with ManualReview=false and
// no ReviewPaths. Malformed YAML or non-mapping top-level values set ParseErr.
// When the document is a valid mapping, manual-review is read and review-paths
// is strictly validated (setting ReviewPathsErr on any schema or entry error).
func Parse(raw []byte) ParseResult {
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return ParseResult{ParseErr: err}
	}
	if doc == nil {
		return ParseResult{}
	}
	manual, _ := doc["manual-review"].(bool)
	paths, err := parseEntries(doc["review-paths"])
	return ParseResult{
		ManualReview:   manual,
		ReviewPaths:    paths,
		ReviewPathsErr: err,
	}
}

func parseEntries(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	seq, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("review-paths must be a list of strings, not %s", yamlTypeName(raw))
	}
	if len(seq) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(seq))
	seen := make(map[string]bool, len(seq))
	for i, elem := range seq {
		s, ok := elem.(string)
		if !ok {
			return nil, fmt.Errorf("review-paths[%d] must be a string, not %s", i, yamlTypeName(elem))
		}
		if err := ValidateEntry(s); err != nil {
			return nil, fmt.Errorf("review-paths[%d] %q: %w", i, s, err)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out, nil
}

func yamlTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case int, int64, uint64, float64:
		return "number"
	case map[string]any:
		return "mapping"
	case []any:
		return "list"
	default:
		return fmt.Sprintf("%T", v)
	}
}

// ValidateEntry validates a single review-paths entry strictly (no silent
// normalization).
func ValidateEntry(entry string) error {
	if entry == "" {
		return errors.New("must not be empty")
	}
	for _, r := range entry {
		if unicode.IsControl(r) {
			return errors.New("must not contain control characters")
		}
	}
	if strings.TrimSpace(entry) != entry {
		return errors.New("must not have leading or trailing whitespace")
	}
	if strings.ContainsRune(entry, '\\') {
		return errors.New("must not contain backslashes (`\\`); use `/` separators")
	}
	if strings.HasPrefix(entry, "/") {
		return errors.New("must be repo-relative (must not start with `/`)")
	}
	if strings.Contains(entry, "//") {
		return errors.New("must not contain empty path segments (`//`)")
	}
	if strings.ContainsAny(entry, "*?[]") {
		return errors.New("glob/wildcard characters (`*`, `?`, `[`, `]`) are not supported; use literal file or directory paths")
	}
	trimmed := strings.TrimSuffix(entry, "/")
	if trimmed == "" {
		return errors.New("must not be empty")
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "" {
			return errors.New("must not contain empty path segments")
		}
		if seg == "." || seg == ".." {
			return errors.New("must not contain `.` or `..` path segments")
		}
	}
	return nil
}

// EffectivePaths returns the active review-paths list for requirement
// evaluation. Whenever configured is non-empty, .config/qits/release-requests.yml
// is implicitly included as an exact-file entry so review-paths cannot be
// weakened or removed without person review. Returns nil when configured is
// empty.
func EffectivePaths(configured []string) []string {
	if len(configured) == 0 {
		return nil
	}
	if slices.Contains(configured, FilePath) {
		return slices.Clone(configured)
	}
	out := make([]string, 0, len(configured)+1)
	out = append(out, configured...)
	out = append(out, FilePath)
	return out
}

// Match reports whether repo-relative path p matches a single validated
// review-paths entry.
//
// An entry ending with "/" matches only paths under that directory prefix
// (strings.HasPrefix(p, entry)). An entry without a trailing "/" matches the
// exact path or anything beneath it on a "/" boundary
// (p == entry || strings.HasPrefix(p, entry+"/")).
func Match(entry, p string) bool {
	if strings.HasSuffix(entry, "/") {
		return strings.HasPrefix(p, entry)
	}
	return p == entry || strings.HasPrefix(p, entry+"/")
}

// Matches reports whether repo-relative path p matches any entry in entries.
func Matches(entries []string, p string) bool {
	for _, entry := range entries {
		if Match(entry, p) {
			return true
		}
	}
	return false
}
