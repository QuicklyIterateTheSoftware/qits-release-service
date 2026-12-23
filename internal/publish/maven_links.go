package publish

import (
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
)

var includeGlobRule = regexp.MustCompile(`^[A-Za-z0-9._:/@+*?-]+$`)

// matchGlob matches path p against a Java-style glob pattern supporting *, ?,
// and ** (matching across / segments).
func matchGlob(pattern, p string) bool {
	return matchGlobParts(strings.Split(pattern, "/"), strings.Split(p, "/"))
}

func matchGlobParts(pat, seg []string) bool {
	if len(pat) == 0 {
		return len(seg) == 0
	}
	if pat[0] == "**" {
		if matchGlobParts(pat[1:], seg) {
			return true
		}
		return len(seg) > 0 && matchGlobParts(pat, seg[1:])
	}
	if len(seg) == 0 {
		return false
	}
	ok, err := path.Match(pat[0], seg[0])
	if err != nil || !ok {
		return false
	}
	return matchGlobParts(pat[1:], seg[1:])
}

func matchesAnyInclude(includes []string, p string) bool {
	if len(includes) == 0 {
		return true
	}
	for _, g := range includes {
		if matchGlob(g, p) {
			return true
		}
	}
	return false
}

// resolveMavenLinks resolves artifactId link: references on maven artifacts to
// groupId:artifactId coordinates, enforces same publish policy and acyclicity,
// topologically orders maven artifacts so linked siblings publish first, and
// assigns LinkGroup IDs to connected components of >=2 if-changed linked
// maven artifacts (matching CiReleaseComposer.publishOrder / publishBlock).
func resolveMavenLinks(artifacts []Artifact) ([]Artifact, error) {
	byArtifactID := map[string]int{}
	for i, a := range artifacts {
		if a.Type == TypeMaven && a.ContractKind == "" {
			_, art, _ := strings.Cut(a.Name, ":")
			byArtifactID[art] = i
		}
	}
	hasLinks := false
	resolved := make([][]string, len(artifacts))
	adj := map[int][]int{}
	undir := map[int][]int{}
	for i, a := range artifacts {
		if len(a.Link) == 0 {
			continue
		}
		if a.Type != TypeMaven || a.ContractKind != "" {
			return nil, fmt.Errorf("release.yml's %s artifact %s cannot declare link:", a.Type, a.Name)
		}
		hasLinks = true
		seen := map[string]bool{}
		for _, target := range a.Link {
			idx, ok := byArtifactID[target]
			if !ok {
				return nil, fmt.Errorf("release.yml's maven artifact %s links %q, which is not a declared maven artifact", a.Name, target)
			}
			if idx == i {
				return nil, fmt.Errorf("release.yml's maven artifact %s cannot link itself", a.Name)
			}
			if artifacts[idx].IfChanged != a.IfChanged {
				return nil, fmt.Errorf("release.yml's maven artifact %s and linked %s must share the same publish: policy", a.Name, artifacts[idx].Name)
			}
			if seen[artifacts[idx].Name] {
				continue
			}
			seen[artifacts[idx].Name] = true
			resolved[i] = append(resolved[i], artifacts[idx].Name)
			// idx must come before i
			adj[idx] = append(adj[idx], i)
			if a.IfChanged {
				undir[i] = append(undir[i], idx)
				undir[idx] = append(undir[idx], i)
			}
		}
	}
	if !hasLinks {
		return artifacts, nil
	}
	out := slices.Clone(artifacts)
	for i := range out {
		if len(resolved[i]) > 0 {
			out[i].Link = resolved[i]
		}
	}
	// Cycle detection + topological sort across maven artifacts (preserving
	// relative order of non-maven artifacts and independent maven entries).
	var mavenIdx []int
	inDeg := map[int]int{}
	for i, a := range out {
		if a.Type == TypeMaven && a.ContractKind == "" {
			mavenIdx = append(mavenIdx, i)
			inDeg[i] = 0
		}
	}
	for _, edges := range adj {
		for _, to := range edges {
			inDeg[to]++
		}
	}
	var ready []int
	for _, i := range mavenIdx {
		if inDeg[i] == 0 {
			ready = append(ready, i)
		}
	}
	var sortedMaven []int
	for len(ready) > 0 {
		cur := ready[0]
		ready = ready[1:]
		sortedMaven = append(sortedMaven, cur)
		for _, nxt := range adj[cur] {
			inDeg[nxt]--
			if inDeg[nxt] == 0 {
				ready = append(ready, nxt)
			}
		}
		slices.Sort(ready)
	}
	if len(sortedMaven) != len(mavenIdx) {
		return nil, errors.New("release.yml's maven link: graph contains a cycle")
	}
	// Connected components for if-changed link groups (>= 2 members).
	visited := map[int]bool{}
	groupNum := 0
	for _, i := range mavenIdx {
		if visited[i] || len(undir[i]) == 0 {
			continue
		}
		var comp []int
		q := []int{i}
		visited[i] = true
		for len(q) > 0 {
			cur := q[0]
			q = q[1:]
			comp = append(comp, cur)
			for _, nb := range undir[cur] {
				if !visited[nb] {
					visited[nb] = true
					q = append(q, nb)
				}
			}
		}
		if len(comp) >= 2 {
			groupNum++
			gid := fmt.Sprintf("lg%d", groupNum)
			for _, idx := range comp {
				out[idx].LinkGroup = gid
			}
		}
	}
	// Place sorted maven artifacts back into the maven slots of out.
	reordered := slices.Clone(out)
	for pos, slot := range mavenIdx {
		reordered[slot] = out[sortedMaven[pos]]
	}
	return reordered, nil
}

// publishLinkGroup runs the two-phase all-or-nothing publish for a connected
// link group of if-changed maven artifacts:
//  1. Dry-run: compute each member's hash using its linked siblings' decided
//     versions and compare with the store's newest version.
//  2. If ALL members are unchanged, skip every upload; if ANY member changed,
//     upload EVERY member in topological order at m.Version.
func (r registry) publishLinkGroup(members []Artifact, checked []Checked, work string, m Manifest, log io.Writer) ([]Published, error) {
	allFiles := make([]map[string][]byte, len(members))
	jarEntries := make([][]entry, len(members))
	for i, a := range members {
		files, err := r.load(work, checked[i])
		if err != nil {
			return nil, err
		}
		allFiles[i] = files
		entries, err := readZip(files[a.ID+".jar"])
		if err != nil {
			return nil, err
		}
		jarEntries[i] = entries
	}
	// Phase 1: dry-run decision in topological order.
	decided := map[string]string{}
	dryResults := make([]Published, len(members))
	anyChanged := false
	for i, a := range members {
		linked := map[string]string{}
		for _, dep := range a.Link {
			if v, ok := decided[dep]; ok {
				linked[dep] = v
			} else {
				v, err := r.decidedMavenVersion(dep, m.Version, true)
				if err != nil {
					return nil, err
				}
				linked[dep] = v
			}
		}
		var sbom []byte
		if a.Sbom != "" {
			sbom = allFiles[i][a.ID+".sbom.json"]
		}
		hash, err := MavenHashWithOptions(jarEntries[i], sbom, a.Include, linked)
		if err != nil {
			return nil, err
		}
		p := Published{ID: a.ID, Type: a.Type, Name: a.Name, Version: m.Version}
		existing, err := r.hashOf(a.Type, a.Name, m.Version)
		if err != nil {
			return nil, err
		}
		if existing != nil {
			if existing.ContentHash != nil && *existing.ContentHash != hash {
				return nil, fmt.Errorf("%s@%s already holds other content: the store records %s and this release hashes to %s; it is never overwritten",
					a.Name, m.Version, *existing.ContentHash, hash)
			}
			p.Outcome = OutcomePresent
			decided[a.Name] = m.Version
			dryResults[i] = p
			anyChanged = true
			continue
		}
		newest, err := r.hashOf(a.Type, a.Name, "newest")
		if err != nil {
			return nil, err
		}
		if newest != nil && newest.ContentHash != nil && *newest.ContentHash == hash {
			// Only onto this repository's own newest version (qits-3746), and
			// only while its tag stands (qits-4831).
			why, err := r.republish(a.Type, a.Name, newest.Version, m, log)
			if err != nil {
				return nil, err
			}
			if why == "" {
				p.Outcome, p.Since = OutcomeUnchanged, newest.Version
				decided[a.Name] = newest.Version
				dryResults[i] = p
				continue
			}
			fmt.Fprintf(log, "qits-release: %s: the newest version %s holds the same content, but %s; the link group publishes\n", a.Name, newest.Version, why)
		}
		decided[a.Name] = m.Version
		anyChanged = true
	}
	if !anyChanged {
		for _, p := range dryResults {
			fmt.Fprintf(log, "qits-release: %s is unchanged since %s (link group); not published\n", p.Name, p.Since)
		}
		return dryResults, nil
	}
	// Phase 2: any member changed -> publish every member in topological order
	// at m.Version so linked siblings share the release version.
	results := make([]Published, len(members))
	for i, a := range members {
		linked := map[string]string{}
		for _, dep := range a.Link {
			linked[dep] = m.Version
		}
		var sbom []byte
		if a.Sbom != "" {
			sbom = allFiles[i][a.ID+".sbom.json"]
		}
		hash, err := MavenHashWithOptions(jarEntries[i], sbom, a.Include, linked)
		if err != nil {
			return nil, err
		}
		forced := a
		forced.IfChanged = false
		p, err := r.publish(forced, m, allFiles[i], hash, log)
		if err != nil {
			return nil, err
		}
		results[i] = p
	}
	return results, nil
}

func (r registry) decidedMavenVersion(coord, releaseVersion string, dryRun bool) (string, error) {
	if existing, err := r.hashOf(TypeMaven, coord, releaseVersion); err != nil {
		return "", err
	} else if existing != nil {
		return releaseVersion, nil
	}
	if newest, err := r.hashOf(TypeMaven, coord, "newest"); err != nil {
		return "", err
	} else if newest != nil {
		return newest.Version, nil
	}
	if dryRun {
		return releaseVersion, nil
	}
	return "", fmt.Errorf("linked maven artifact %s has no published version in the store", coord)
}
