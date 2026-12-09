package githost

import "strings"

// Gitmodule is one section of a .gitmodules.
type Gitmodule struct{ Path, URL string }

// Name is the url's last segment without .git, else the path's last
// segment: Java's submoduleName.
func (g Gitmodule) Name() string {
	if tail := strings.TrimSuffix(lastSegment(g.URL), ".git"); strings.TrimSpace(tail) != "" {
		return strings.TrimSpace(tail)
	}
	return lastSegment(g.Path)
}

func lastSegment(s string) string {
	s = strings.TrimSpace(s)
	return strings.TrimSpace(s[strings.LastIndexByte(s, '/')+1:])
}

// MaxGitmodulesSections bounds the sections ParseGitmodules reads; the rest
// are not read.
const MaxGitmodulesSections = 100

// ParseGitmodules maps each path a .gitmodules declares to its section;
// the first section that claims a path wins. At most MaxGitmodulesSections
// sections are read.
func ParseGitmodules(content string) map[string]Gitmodule {
	out := map[string]Gitmodule{}
	var sections []*Gitmodule
	var at *Gitmodule
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "[submodule"):
			if len(sections) >= MaxGitmodulesSections {
				at = nil
				continue
			}
			at = &Gitmodule{}
			sections = append(sections, at)
		case strings.HasPrefix(line, "["):
			at = nil
		case at != nil:
			key, value, _ := strings.Cut(line, "=")
			switch strings.ToLower(strings.TrimSpace(key)) {
			case "path":
				at.Path = strings.TrimSpace(value)
			case "url":
				at.URL = strings.TrimSpace(value)
			}
		}
	}
	for _, sec := range sections {
		if _, taken := out[sec.Path]; sec.Path != "" && !taken {
			out[sec.Path] = *sec
		}
	}
	return out
}
