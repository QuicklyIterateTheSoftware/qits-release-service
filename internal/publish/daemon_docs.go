package publish

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/tool"
)

// deterministicTarTime matches the Java CLI's Archives.TAR_EPOCH
// (1985-10-26T08:15:00Z, 499162500).
var deterministicTarTime = time.Unix(499162500, 0).UTC()

// writeDeterministicTarGz packs regular-file entries into a deterministic
// gzipped ustar tar archive, sorted by UTF-8 byte order of name.
func writeDeterministicTarGz(entries []entry) ([]byte, error) {
	if len(entries) == 0 {
		return nil, errors.New("docs archive holds no regular files")
	}
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	gz.ModTime = time.Time{}
	tw := tar.NewWriter(gz)
	for _, e := range sorted {
		if e.dir {
			continue
		}
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     e.name,
			Size:     int64(len(e.data)),
			Mode:     0o644,
			Uid:      0,
			Gid:      0,
			Uname:    "",
			Gname:    "",
			ModTime:  deterministicTarTime,
			Format:   tar.FormatUSTAR,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, fmt.Errorf("tar header %s: %v", e.name, err)
		}
		if _, err := tw.Write(e.data); err != nil {
			return nil, fmt.Errorf("tar write %s: %v", e.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// DocsHash computes DocsContent.hash: "sha256:<hex>" over sorted
// "<path>\x00<sha256_hex>\n" lines for every regular file in entries.
func DocsHash(entries []entry) (string, error) {
	var regs []entry
	seen := map[string]bool{}
	for _, e := range entries {
		if e.dir {
			continue
		}
		if strings.ContainsAny(e.name, "\x00\n") {
			return "", fmt.Errorf("docs entry %q holds a forbidden character", e.name)
		}
		if seen[e.name] {
			return "", fmt.Errorf("docs archive repeats %s", e.name)
		}
		seen[e.name] = true
		regs = append(regs, e)
	}
	if len(regs) == 0 {
		return "", errors.New("docs archive holds no regular files")
	}
	slices.SortFunc(regs, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	h := sha256.New()
	for _, e := range regs {
		sum := sha256.Sum256(e.data)
		fmt.Fprintf(h, "%s\x00%s\n", e.name, hex.EncodeToString(sum[:]))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// stageDaemon reads the single exported daemon binary from out/ (or <path>/out)
// excluding sbom.json.
func stageDaemon(wt *os.Root, a Artifact) ([]byte, error) {
	dirName := packageFile(a, "")
	d, err := tool.OpenDir(wt, dirName)
	if err != nil {
		return nil, fmt.Errorf("daemon output directory %s cannot be opened: %v", dirName, err)
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return nil, fmt.Errorf("daemon output directory %s cannot be listed: %v", dirName, err)
	}
	slices.Sort(names)
	var found []string
	for _, n := range names {
		if n == "sbom.json" {
			continue
		}
		info, err := wt.Lstat(path.Join(dirName, n))
		if err == nil && info.Mode().IsRegular() {
			found = append(found, n)
		}
	}
	if len(found) != 1 {
		return nil, fmt.Errorf("%s holds %d regular binary file(s) besides sbom.json; want 1", dirName, len(found))
	}
	return readRegular(wt, path.Join(dirName, found[0]), capOf(".bin"))
}

// stageDocs builds a deterministic tar.gz from an OpenAPI file or directory.
func stageDocs(wt *os.Root, a Artifact) ([]byte, error) {
	switch a.DocsKind {
	case DocsKindOpenAPI:
		b, err := readRegular(wt, a.Path, 64<<20)
		if err != nil {
			return nil, err
		}
		if len(b) == 0 {
			return nil, fmt.Errorf("OpenAPI file %s is empty", a.Path)
		}
		name := "openapi.yml"
		if strings.HasSuffix(a.Path, ".json") {
			name = "openapi.json"
		}
		return writeDeterministicTarGz([]entry{{name: name, data: b}})
	case DocsKindDir:
		entries, err := walkRegularFiles(wt, a.Path)
		if err != nil {
			return nil, err
		}
		return writeDeterministicTarGz(entries)
	default:
		return nil, fmt.Errorf("unsupported docs kind %q", a.DocsKind)
	}
}

// walkRegularFiles collects every regular file beneath dir inside wt (skipping
// symlinks and non-regular files) with paths relative to dir.
func walkRegularFiles(wt *os.Root, dir string) ([]entry, error) {
	var out []entry
	var total int64
	const maxTotal = 512 << 20
	var walk func(rel string) error
	walk = func(rel string) error {
		full := dir
		if rel != "" {
			full = path.Join(dir, rel)
		}
		f, err := tool.OpenDir(wt, full)
		if err != nil {
			return fmt.Errorf("%s cannot be opened: %v", full, err)
		}
		names, err := f.Readdirnames(-1)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("%s cannot be listed: %v", full, err)
		}
		slices.Sort(names)
		for _, n := range names {
			childRel := n
			if rel != "" {
				childRel = rel + "/" + n
			}
			childFull := path.Join(dir, childRel)
			info, err := wt.Lstat(childFull)
			if err != nil {
				return fmt.Errorf("%s cannot be read: %v", childFull, err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if info.IsDir() {
				if err := walk(childRel); err != nil {
					return err
				}
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}
			b, err := readRegular(wt, childFull, maxTotal-total)
			if err != nil {
				return err
			}
			total += int64(len(b))
			out = append(out, entry{name: childRel, data: b})
		}
		return nil
	}
	if err := walk(""); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s holds no regular files", dir)
	}
	return out, nil
}

func checkDaemon(a Artifact, read map[string][]byte) (string, error) {
	bin := read[a.ID+".bin"]
	if len(bin) == 0 {
		return "", errors.New("daemon binary is empty")
	}
	sum := sha256.Sum256(bin)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

func checkDocs(a Artifact, read map[string][]byte) (string, error) {
	entries, err := readTarGz(read[a.ID+".tgz"])
	if err != nil {
		return "", err
	}
	if a.DocsKind == DocsKindOpenAPI {
		wantName := "openapi.yml"
		if strings.HasSuffix(a.Path, ".json") {
			wantName = "openapi.json"
		}
		if len(entries) != 1 || entries[0].dir || entries[0].name != wantName {
			return "", fmt.Errorf("OpenAPI docs tarball must hold only %s", wantName)
		}
		if wantSum, ok := a.Tag[a.Path]; ok {
			sum := sha256.Sum256(entries[0].data)
			if hex.EncodeToString(sum[:]) != wantSum {
				return "", fmt.Errorf("%s does not match the tag's bytes", a.Path)
			}
		}
	}
	return DocsHash(entries)
}

// doWithHeaders is do with the answer's headers.
func (r registry) doWithHeaders(method, url string, body []byte, ctype string, headers map[string]string) (int, http.Header, []byte, error) {
	a, err := r.send(method, url, body, ctype, headers)
	return a.status, a.header, a.body, err
}

// normalizeSha256 normalizes Docker-Content-Digest / ETag values to "sha256:<64 hex>".
func normalizeSha256(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "W/")
	s = strings.Trim(s, `"`)
	s = strings.TrimPrefix(s, "sha256:")
	s = strings.ToLower(s)
	if !digestRule.MatchString(s) {
		return "", false
	}
	return "sha256:" + s, true
}

func (r registry) publishDaemon(a Artifact, m Manifest, files map[string][]byte, hash string, log io.Writer) (Published, error) {
	p := Published{ID: a.ID, Type: TypeDaemon, Name: a.Name, Version: m.Version}
	component, arch, signable := SignableDaemon(a.Name)
	if signable && len(r.daemonSigningKey) != ed25519.PrivateKeySize {
		return p, fmt.Errorf("daemon %s requires signing but no daemon signing key is available", a.Name)
	}
	url := r.base + "/artifacts/daemons/" + a.Name + "/" + m.Version
	status, _, answer, err := r.doWithHeaders(http.MethodPut, url, files[a.ID+".bin"], "application/octet-stream", nil)
	if err != nil {
		return p, err
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
		p.Outcome = OutcomePublished
		fmt.Fprintf(log, "qits-release: published daemon %s %s\n", a.Name, m.Version)
		r.recordStored(Stored{Type: TypeDaemon, Name: a.Name, Version: m.Version, Digest: hash})
		if signable {
			if err := r.publishDaemonSig(a, m.Version, hash, arch, component, log); err != nil {
				return p, err
			}
		}
		return p, r.sbom(a, m.Version, files)
	case http.StatusConflict:
		hStatus, hdr, _, herr := r.doWithHeaders(http.MethodHead, url, nil, "", nil)
		if herr != nil {
			return p, herr
		}
		if hStatus != http.StatusOK {
			return p, storeError{fmt.Sprintf("HEAD %s answered %d", url, hStatus)}
		}
		stored, ok := normalizeSha256(hdr.Get("Docker-Content-Digest"))
		if !ok {
			stored, ok = normalizeSha256(hdr.Get("ETag"))
		}
		signedDigest := hash
		if ok && stored != hash {
			// A native daemon binary is not byte-for-byte reproducible, so
			// a retry of this release rebuilds other bytes than the ones an
			// earlier attempt stored. Those are adopted, never overwritten,
			// but only when the record says this release stored them.
			why, mine := r.earlier.storedBy(TypeDaemon, a.Name, m.Version, stored)
			if !mine {
				return p, fmt.Errorf("daemon %s@%s already holds other bytes: store has %s, local is %s, and no earlier publish attempt of this release is on record as storing them; never overwritten", a.Name, m.Version, stored, hash)
			}
			signedDigest = stored
			fmt.Fprintf(log, "qits-release: daemon %s@%s: the store holds %s from an earlier attempt of this release (%s); keeping those bytes, this attempt's rebuild %s is not uploaded\n", a.Name, m.Version, stored, why, hash)
		} else if !ok {
			if signable {
				return p, fmt.Errorf("daemon %s@%s already exists and HEAD returned no comparable digest; cannot sign unknown stored bytes", a.Name, m.Version)
			}
			fmt.Fprintf(log, "qits-release: warning: daemon %s@%s already exists and HEAD returned no comparable digest\n", a.Name, m.Version)
		}
		if ok && stored == hash {
			// These bytes, so on record as this release's: the answer to
			// their upload may have been lost, and a rerun rebuilds others.
			r.recordStored(Stored{Type: TypeDaemon, Name: a.Name, Version: m.Version, Digest: hash})
		}
		if signable {
			if err := r.publishDaemonSig(a, m.Version, signedDigest, arch, component, log); err != nil {
				return p, err
			}
		}
		p.Outcome = OutcomePresent
		if err := r.sbom(a, m.Version, files); err != nil {
			if adopted, aerr := r.adoptDaemonSbom(a, m.Version, files, log); aerr == nil && adopted {
				return p, nil
			}
			return p, err
		}
		return p, nil
	default:
		return p, fmt.Errorf("PUT %s answered %d: %s", url, status, excerpt(answer))
	}
}

// adoptDaemonSbom checks whether the store already holds a daemon SBOM for
// (a, version) that matches the rebuilt SBOM once non-reproducible hashes on
// reactor-sibling components at the same release version are ignored (a
// Maven multi-module daemon rebuild produces fresh JAR timestamps for its
// sibling modules on a publish retry).
func (r registry) adoptDaemonSbom(a Artifact, version string, files map[string][]byte, log io.Writer) (bool, error) {
	doc, ok := files[a.ID+".sbom.json"]
	if !ok {
		return false, nil
	}
	url := r.base + "/artifacts/sboms/" + a.Type + "/" + a.Name + "/-/" + version
	status, held, err := r.do(http.MethodGet, url, nil, "", nil)
	if err != nil || status != http.StatusOK {
		return false, err
	}
	if !sameSbomIgnoringReleaseHashes(held, doc, version) {
		return false, nil
	}
	fmt.Fprintf(log, "qits-release: warning: daemon %s@%s SBOM differs only in reactor-sibling hashes for %s; adopting stored SBOM\n", a.Name, version, version)
	return true, nil
}

// sameSbomIgnoringReleaseHashes is sameSbom, also ignoring hashes on any
// component whose version equals releaseVersion (reactor siblings built in the
// same release, whose JAR entry timestamps differ across retries).
func sameSbomIgnoringReleaseHashes(a, b []byte, releaseVersion string) bool {
	norm := func(raw []byte) (string, bool) {
		v, err := decode(raw)
		doc, ok := v.(map[string]any)
		if err != nil || !ok {
			return "", false
		}
		delete(doc, "serialNumber")
		if meta, ok := doc["metadata"].(map[string]any); ok {
			delete(meta, "timestamp")
			if comp, ok := meta["component"].(map[string]any); ok {
				if ver, _ := textOf(comp, "version"); ver == releaseVersion {
					delete(comp, "hashes")
				}
			}
		}
		var strip func([]any)
		strip = func(list []any) {
			for _, item := range list {
				c, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if ver, _ := textOf(c, "version"); ver == releaseVersion {
					delete(c, "hashes")
				}
				if nested, ok := c["components"].([]any); ok {
					strip(nested)
				}
			}
		}
		if comps, ok := doc["components"].([]any); ok {
			strip(comps)
		}
		var s strings.Builder
		canonical(doc, &s)
		return s.String(), true
	}
	x, okA := norm(a)
	y, okB := norm(b)
	return okA && okB && x == y
}

func (r registry) newestDocs(site string) (version, contentHash string, found bool, err error) {
	url := r.base + "/artifacts/docs/docs/" + site
	status, _, body, err := r.doWithHeaders(http.MethodGet, url, nil, "", nil)
	if err != nil {
		return "", "", false, err
	}
	if status == http.StatusNotFound {
		return "", "", false, nil
	}
	if status != http.StatusOK {
		return "", "", false, storeError{fmt.Sprintf("GET %s answered %d; not deciding on an error", url, status)}
	}
	var doc struct {
		Versions []struct {
			Version  string            `json:"version"`
			Metadata map[string]string `json:"metadata"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return "", "", false, storeError{fmt.Sprintf("GET %s returned unreadable JSON: %v", url, err)}
	}
	if len(doc.Versions) == 0 {
		return "", "", false, nil
	}
	return doc.Versions[0].Version, doc.Versions[0].Metadata["content.hash"], true, nil
}

func (r registry) publishDocs(a Artifact, m Manifest, files map[string][]byte, hash string, log io.Writer) (Published, error) {
	p := Published{ID: a.ID, Type: TypeDocs, Name: a.Name, Version: m.Version}
	if a.IfChanged {
		newestVer, newestHash, found, err := r.newestDocs(a.Name)
		if err != nil {
			return p, err
		}
		if found {
			if norm, ok := normalizeSha256(newestHash); ok && norm == hash {
				p.Outcome, p.Since = OutcomeUnchanged, newestVer
				fmt.Fprintf(log, "qits-release: docs %s is unchanged since %s; not published\n", a.Name, newestVer)
				return p, nil
			}
		}
	}
	headers := map[string]string{}
	if m.CommitSha != "" {
		headers["X-Artifacts-Meta-git.commit.hash"] = m.CommitSha
	}
	if m.Repository != "" {
		headers["X-Artifacts-Meta-git.repository.name"] = m.Repository
	}
	if m.ProjectSlug != "" {
		headers["X-Artifacts-Meta-qits.project.slug"] = m.ProjectSlug
	}
	if a.IfChanged {
		headers["X-Artifacts-Meta-content.hash"] = hash
	}
	url := r.base + "/artifacts/docs/docs/" + a.Name + "/-/" + m.Version
	body, ctype := files[a.ID+".tgz"], "application/gzip"
	list, stored := files[a.ID+refsFile]
	if stored {
		body, ctype = list, "application/json"
	}
	status, _, answer, err := r.doWithHeaders(http.MethodPut, url, body, ctype, headers)
	if err != nil {
		return p, err
	}
	if stored && status == http.StatusUnprocessableEntity {
		return p, missingBlobs(url, list, answer)
	}
	switch status {
	case http.StatusCreated, http.StatusOK:
		p.Outcome = OutcomePublished
		fmt.Fprintf(log, "qits-release: published docs %s %s\n", a.Name, m.Version)
		return p, nil
	case http.StatusConflict:
		// The store explodes docs tarballs into per-file blobs and keeps no
		// archive digest; probe the existing version and adopt with a warning.
		_, _ = r.once(r.context(), http.MethodGet, url, nil, "", nil)
		fmt.Fprintf(log, "qits-release: warning: docs %s@%s already exists (bytes not verified)\n", a.Name, m.Version)
		p.Outcome = OutcomePresent
		return p, nil
	default:
		return p, fmt.Errorf("PUT %s answered %d: %s", url, status, excerpt(answer))
	}
}
