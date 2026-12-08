package automations

import (
	"path"
	"regexp"
	"strings"
)

// git's ignore rules (gitignore(5)), read from the fold's tracked
// .gitignore files only: the root's and every nested one, each relative to
// its directory, a deeper file outranking a shallower one and a later line
// an earlier one. Not read, on purpose: .git/info/exclude and
// core.excludesFile (the volume's git and a user's configuration, which
// no step may steer), and a .gitignore the run added or changed.

// ignorePattern is one line of a .gitignore.
type ignorePattern struct {
	re      *regexp.Regexp
	negate  bool
	dirOnly bool
	// base: the pattern holds no slash, so it matches a name at any depth
	// below the file's directory.
	base bool
}

// ignoreRules are the patterns of the fold's .gitignore files, by the
// directory holding each ("" for the root).
type ignoreRules map[string][]ignorePattern

// add reads the .gitignore at p.
func (r ignoreRules) add(p, content string) {
	dir := path.Dir(p)
	if dir == "." {
		dir = ""
	}
	r[dir] = parseIgnore(content)
}

// parseIgnore reads one .gitignore. A line it cannot translate is skipped,
// as git skips a pattern it cannot read.
func parseIgnore(content string) []ignorePattern {
	var out []ignorePattern
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSuffix(line, "\r")
		// Trailing spaces go, unless escaped.
		for strings.HasSuffix(line, " ") && !strings.HasSuffix(line, "\\ ") {
			line = line[:len(line)-1]
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var p ignorePattern
		if strings.HasPrefix(line, "!") {
			p.negate, line = true, line[1:]
		} else if strings.HasPrefix(line, "\\!") || strings.HasPrefix(line, "\\#") {
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			p.dirOnly, line = true, strings.TrimRight(line, "/")
		}
		if line == "" {
			continue
		}
		p.base = !strings.Contains(line, "/")
		line = strings.TrimPrefix(line, "/")
		re, err := regexp.Compile("^" + globRegexp(line) + "$")
		if err != nil {
			continue
		}
		p.re = re
		out = append(out, p)
	}
	return out
}

// globRegexp translates a gitignore glob: * and ? stop at a slash, ** spans
// directories (leading **/, trailing /**, inner /**/), [...] is a class,
// and a backslash escapes the next character.
func globRegexp(g string) string {
	var b strings.Builder
	for i := 0; i < len(g); i++ {
		c := g[i]
		switch {
		case c == '\\' && i+1 < len(g):
			i++
			b.WriteString(regexp.QuoteMeta(string(g[i])))
		case strings.HasPrefix(g[i:], "**/") && (i == 0 || g[i-1] == '/'):
			b.WriteString("(?:.*/)?")
			i += 2
		case g[i:] == "**" && (i == 0 || g[i-1] == '/'):
			b.WriteString(".*")
			i++
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '[':
			end := strings.IndexByte(g[i+1:], ']')
			if end < 0 {
				b.WriteString(`\[`)
				continue
			}
			class := g[i+1 : i+1+end]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
			i += end + 1
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return b.String()
}

// ignored says whether git ignores p (a slash path of the worktree). The
// walk skips an ignored directory, so a parent's exclusion holds below it
// as git's does.
func (r ignoreRules) ignored(p string, dir bool) bool {
	// The deepest .gitignore with a matching line decides; within one file
	// the last matching line.
	for d := path.Dir(p); ; d = path.Dir(d) {
		key := d
		if d == "." {
			key = ""
		}
		rel := p
		if key != "" {
			rel = strings.TrimPrefix(p, key+"/")
		}
		pats := r[key]
		for i := len(pats) - 1; i >= 0; i-- {
			pat := pats[i]
			if pat.dirOnly && !dir {
				continue
			}
			subject := rel
			if pat.base {
				subject = path.Base(rel)
			}
			if pat.re.MatchString(subject) {
				return !pat.negate
			}
		}
		if key == "" {
			return false
		}
	}
}
