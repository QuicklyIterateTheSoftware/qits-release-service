package publish

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/strict"
)

// The SBOM of a release's docker image (qits-3934). The retired CI path
// published one per image with `qits artifacts publish sbom from-dockerfile`
// then `sbom submit`; qits-release builds the image in a build lease of
// qits-system, which holds a push credential and nothing else, so the SBOM
// is decided here instead: by the service, from the Dockerfile at the tag
// as the githost serves it, and carried to the publish step in the manifest
// (Manifest.Images), whose qits:ci-run token is the only one the store's
// SBOM PUT takes.
//
// The document is the one from-dockerfile wrote, byte for byte in shape:
// CycloneDX 1.6, the image itself as metadata.component, and one container
// component per distinct upstream image its FROM lines name. The images of
// this platform layer configuration and a few packages onto an upstream and
// declare no manifest a scanner could read, so what a consumer (qits-
// maintenance) needs is which upstream is inherited at which tag. Not a
// BuildKit attestation: that changes the build's inputs, and is SPDX, which
// qits-maintenance's parser does not read.

// ImageSbom is one image of the release and the SBOM the publish step
// submits for it.
type ImageSbom struct {
	// Name is the image as release.yml (and qits-maintenance) names it,
	// e.g. qits/qits-release.
	Name string `json:"name"`
	// Sbom is the CycloneDX document made from the image's Dockerfile.
	Sbom []byte `json:"sbom"`
	// Path, when set, is the SBOM the image's build exported (its
	// sbom-target, qits-3883), relative to the release worktree: the publish
	// step submits that file in place of Sbom, and Sbom when the file is
	// not there or not a CycloneDX document. A publish step from before
	// qits-3883 ignores it and submits Sbom.
	Path string `json:"path,omitempty"`
}

// maxImageSbom bounds one image SBOM in the manifest.
const maxImageSbom = 64 << 10

var (
	imageNameRule = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(/[a-z0-9][a-z0-9._-]*)*$`)
	fromLine      = regexp.MustCompile(`(?i)^\s*FROM\s+(.*)$`)
	argLine       = regexp.MustCompile(`(?i)^\s*ARG\s+([A-Za-z_][A-Za-z0-9_]*)(?:=(.*))?$`)
)

// dockerBase is one upstream image of a Dockerfile.
type dockerBase struct{ name, version string }

func (b dockerBase) purl() string { return "pkg:docker/" + b.name + "@" + b.version }

// DockerfileSbom is the CycloneDX 1.6 document of the image rootName at
// rootVersion, built from dockerfile's FROM lines with buildArgs as a build
// passes them (the qits CLI's `sbom from-dockerfile`). A Dockerfile that
// names no upstream image, or a FROM nothing resolves, is an error.
func DockerfileSbom(rootName, rootVersion string, dockerfile []byte, buildArgs map[string]string) ([]byte, error) {
	if !imageNameRule.MatchString(rootName) || !referenceChars(rootVersion) || rootVersion == "" {
		return nil, fmt.Errorf("the image %q at %q cannot be named in an SBOM", rootName, rootVersion)
	}
	refs, err := dockerReferences(string(dockerfile), buildArgs)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var bases []dockerBase
	for _, ref := range refs {
		if !seen[ref] {
			seen[ref] = true
			bases = append(bases, splitReference(ref))
		}
	}
	if len(bases) == 0 {
		return nil, fmt.Errorf("the Dockerfile declares no base image")
	}
	type component struct {
		Type    string `json:"type"`
		BomRef  string `json:"bom-ref"`
		Name    string `json:"name"`
		Version string `json:"version"`
		Purl    string `json:"purl"`
	}
	type dependency struct {
		Ref       string   `json:"ref"`
		DependsOn []string `json:"dependsOn"`
	}
	root := dockerBase{rootName, rootVersion}.purl()
	doc := struct {
		BomFormat   string `json:"bomFormat"`
		SpecVersion string `json:"specVersion"`
		Version     int    `json:"version"`
		Metadata    struct {
			Component component `json:"component"`
		} `json:"metadata"`
		Components   []component  `json:"components"`
		Dependencies []dependency `json:"dependencies"`
	}{BomFormat: "CycloneDX", SpecVersion: "1.6", Version: 1}
	doc.Metadata.Component = component{"container", root, rootName, rootVersion, root}
	dep := dependency{Ref: root, DependsOn: []string{}}
	for _, b := range bases {
		p := b.purl()
		doc.Components = append(doc.Components, component{"container", p, b.name, b.version, p})
		dep.DependsOn = append(dep.DependsOn, p)
	}
	doc.Dependencies = []dependency{dep}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// BareImageSbom is the CycloneDX 1.6 document of the image rootName at
// rootVersion that names no upstream: the stand-in an image whose build
// exports its SBOM (qits-3883) carries when its Dockerfile names no
// upstream image, so the manifest stays one every publish step takes.
func BareImageSbom(rootName, rootVersion string) ([]byte, error) {
	if !imageNameRule.MatchString(rootName) || !referenceChars(rootVersion) || rootVersion == "" {
		return nil, fmt.Errorf("the image %q at %q cannot be named in an SBOM", rootName, rootVersion)
	}
	root := dockerBase{rootName, rootVersion}.purl()
	doc := map[string]any{
		"bomFormat": "CycloneDX", "specVersion": "1.6", "version": 1,
		"metadata":     map[string]any{"component": map[string]string{"type": "container", "bom-ref": root, "name": rootName, "version": rootVersion, "purl": root}},
		"components":   []any{},
		"dependencies": []any{map[string]any{"ref": root, "dependsOn": []string{}}},
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// dockerReferences are the upstream references a Dockerfile names: every
// FROM that is not one of the file's own stages (nor scratch), variables
// resolved, flags dropped.
func dockerReferences(content string, buildArgs map[string]string) ([]string, error) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	stages := map[string]bool{}
	for _, line := range lines {
		if m := fromLine.FindStringSubmatch(line); m != nil {
			w := fromWords(m[1])
			if len(w) >= 3 && strings.EqualFold(w[len(w)-2], "AS") {
				stages[w[len(w)-1]] = true
			}
		}
	}
	args := map[string]string{}
	var refs []string
	for _, line := range lines {
		if m := argLine.FindStringSubmatch(line); m != nil {
			v := ""
			if m[2] != "" {
				// Docker substitutes earlier ARGs into a default when it is
				// declared; an unknown one reads empty there.
				v, _ = expandArgs(unquote(strings.TrimSpace(m[2])), args, buildArgs, true)
			}
			args[m[1]] = v
			continue
		}
		m := fromLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		w := fromWords(m[1])
		if len(w) == 0 {
			return nil, fmt.Errorf("a FROM line names no image")
		}
		ref, err := expandArgs(w[0], args, buildArgs, false)
		if err != nil {
			return nil, fmt.Errorf("%v: %s", err, strings.TrimSpace(line))
		}
		if stages[ref] || ref == "scratch" {
			continue
		}
		if ref == "" || !referenceChars(ref) {
			return nil, fmt.Errorf("unusable FROM %q", ref)
		}
		refs = append(refs, ref)
	}
	return refs, nil
}

func fromWords(rest string) []string {
	var out []string
	for _, w := range strings.Fields(rest) {
		if !strings.HasPrefix(w, "--") {
			out = append(out, w)
		}
	}
	return out
}

// expandArgs resolves $NAME, ${NAME}, ${NAME:-default} and ${NAME-default}
// against buildArgs first and the file's ARG defaults second. lenient (an
// ARG default) reads an unknown variable as empty; a FROM refuses it.
func expandArgs(s string, args, buildArgs map[string]string, lenient bool) (string, error) {
	var out strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		if c != '$' || i+1 >= len(s) {
			out.WriteByte(c)
			i++
			continue
		}
		var name string
		var fallback *string
		if s[i+1] == '{' {
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				if lenient {
					out.WriteString(s[i:])
					break
				}
				return "", fmt.Errorf("an unterminated ${…} in FROM")
			}
			body := s[i+2 : i+2+end]
			if k := strings.Index(body, ":-"); k >= 0 {
				name, fallback = body[:k], fallbackOf(body[k+2:])
			} else if k := strings.IndexByte(body, '-'); k > 0 {
				name, fallback = body[:k], fallbackOf(body[k+1:])
			} else {
				name = body
			}
			i += 2 + end + 1
		} else {
			j := i + 1
			for j < len(s) && (s[j] == '_' || s[j] >= 'a' && s[j] <= 'z' || s[j] >= 'A' && s[j] <= 'Z' || s[j] >= '0' && s[j] <= '9') {
				j++
			}
			name = s[i+1 : j]
			i = j
		}
		v := buildArgs[name]
		if v == "" {
			v = args[name]
		}
		if v == "" && fallback != nil {
			v = *fallback
		}
		if v == "" && fallback == nil && !lenient {
			if _, declared := args[name]; !declared {
				return "", fmt.Errorf("FROM names $%s, which no ARG defaults and no build arg supplies", name)
			}
		}
		out.WriteString(v)
	}
	return out.String(), nil
}

func fallbackOf(s string) *string { return &s }

func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		return v[1 : len(v)-1]
	}
	return v
}

// splitReference is name:tag, name@digest (the digest is the version: it
// pins harder) or a bare name meaning latest. A colon before a slash is a
// registry port, not a tag.
func splitReference(ref string) dockerBase {
	if at := strings.IndexByte(ref, '@'); at > 0 {
		return dockerBase{ref[:at], ref[at+1:]}
	}
	if colon := strings.LastIndexByte(ref, ':'); colon > 0 {
		if tag := ref[colon+1:]; tag != "" && !strings.Contains(tag, "/") {
			return dockerBase{ref[:colon], tag}
		}
	}
	return dockerBase{ref, "latest"}
}

func referenceChars(s string) bool {
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == ':', c == '/', c == '@', c == '-':
		default:
			return false
		}
	}
	return true
}

// imageSbom submits one image's SBOM: the file its build exported when it
// names one (img.Path, read from the release worktree wt) and it is a
// CycloneDX document, else the Dockerfile's. The store keeps the first
// document at a coordinate, so one already there is never overwritten: a
// 200 says it holds one and keeps it. A failure is logged and is not the
// release's: the image is pushed whatever its SBOM does.
func (r registry) imageSbom(img ImageSbom, version string, wt *os.Root, log io.Writer) {
	doc, from := img.Sbom, "its Dockerfile's"
	if img.Path != "" {
		if exported, why := exportedSbom(wt, img.Path); why != "" {
			fmt.Fprintf(log, "qits-release: the exported SBOM %s of the image %s %s is not used (%s); its Dockerfile's is submitted\n", img.Path, img.Name, version, why)
		} else {
			doc, from = exported, "the exported "+img.Path
		}
	}
	url := r.base + "/artifacts/sboms/docker/" + img.Name + "/-/" + version
	// Once: it fails nothing, and the next release's backfill heals it.
	a, err := r.once(r.context(), http.MethodPut, url, doc, "application/vnd.cyclonedx+json", nil)
	switch {
	case err != nil:
		fmt.Fprintf(log, "qits-release: warning: the SBOM of the image %s %s is not submitted: %s\n", img.Name, version, redact(err.Error()))
	case a.status == http.StatusCreated:
		fmt.Fprintf(log, "qits-release: submitted the SBOM of the image %s %s (%s)\n", img.Name, version, from)
	case a.status == http.StatusOK:
		fmt.Fprintf(log, "qits-release: the store already holds an SBOM for the image %s %s; it is kept\n", img.Name, version)
	default:
		fmt.Fprintf(log, "qits-release: warning: the SBOM of the image %s %s is not submitted: PUT %s answered %d: %s\n", img.Name, version, url, a.status, excerpt(a.body))
	}
}

// exportedSbom reads the SBOM an image build exported into the release
// worktree; why says why it is not used.
func exportedSbom(wt *os.Root, p string) ([]byte, string) {
	if wt == nil {
		return nil, "the release worktree cannot be opened"
	}
	b, err := readRegular(wt, p, capOf(".sbom.json"))
	if err != nil {
		return nil, err.Error()
	}
	var head struct {
		BomFormat string `json:"bomFormat"`
	}
	if strict.JSON(b) != nil || json.Unmarshal(b, &head) != nil || head.BomFormat != "CycloneDX" {
		return nil, "it is no CycloneDX JSON document"
	}
	return b, ""
}
