// Package imagepins names the bytes a step image's tag names now: the
// digest the platform's registry answers for qits/build-images/<image>:<tag>.
//
// A step names its image by tag (qits/build-images/ci-slot:latest, the
// DSL's default), and a target's runner pulls an image only when the node
// does not have it. A tag that moves is therefore never pulled again: a
// node keeps running the image it pulled first (qits-3377: a laptop ran the
// old ci-slot for every request after the fix was published). The
// lease names the digest instead, so a new image is a new reference, and
// the runner pulls it. qits-ci pins its steps the same way
// (HttpImagePins): the tag stays in the recipe, and the run fixes it.
package imagepins

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// ManifestAccept is every manifest type a step image can be. An index
// comes first: a multi-arch image's index digest is the one a pull
// resolves.
var ManifestAccept = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// DigestHeader is the registry's answer: the digest the tag names now.
const DigestHeader = "Docker-Content-Digest"

var (
	digestRule = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	nameRule   = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*$`)
	tagRule    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
)

// ErrNoImage says the registry has no such tag: waiting does not make it
// appear, so the step that names it cannot run.
var ErrNoImage = errors.New("imagepins: the registry has no such image")

// Pinner answers ref with its tag replaced by the digest the registry
// names for it now. A ref that already names a digest is answered as it
// is. Any error means nothing was learned: the caller must not run the
// step with the tag.
type Pinner interface {
	Pin(ctx context.Context, ref string) (string, error)
}

// Registry asks the platform's registry.
type Registry struct {
	// Origin is the registry's origin, https://registry.qits.<domain>.
	Origin string
	HTTP   *http.Client
}

// New is a Registry at origin that sends the bearer of tokens: the
// registry answers 401 to a read without one.
func New(origin string, tokens httpx.TokenSource) *Registry {
	origin = strings.TrimRight(origin, "/")
	t := &httpx.Transport{Tokens: tokens, AllowedHosts: []string{origin}}
	return &Registry{Origin: origin, HTTP: &http.Client{Transport: t, Timeout: 15 * time.Second}}
}

// Pin implements Pinner with one HEAD of the tag's manifest.
func (r *Registry) Pin(ctx context.Context, ref string) (string, error) {
	if strings.Contains(ref, "@") {
		return ref, nil
	}
	name, tag, ok := split(ref)
	if !ok {
		return "", fmt.Errorf("imagepins: %q names no image with a tag", ref)
	}
	p := r.Origin + "/v2/" + name + "/manifests/" + url.PathEscape(tag)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, p, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", ManifestAccept)
	res, err := r.HTTP.Do(req)
	if err != nil {
		return "", fmt.Errorf("imagepins: HEAD %s: %w", p, err)
	}
	res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("%w: HEAD %s answered 404", ErrNoImage, p)
	}
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("imagepins: HEAD %s answered %d", p, res.StatusCode)
	}
	digest := strings.TrimSpace(res.Header.Get(DigestHeader))
	if !digestRule.MatchString(digest) {
		return "", fmt.Errorf("imagepins: HEAD %s answered no digest (%s %q)", p, DigestHeader, digest)
	}
	return name + "@" + digest, nil
}

// split is ref's repository and tag: qits/build-images/ci-slot and latest
// of qits/build-images/ci-slot:latest.
func split(ref string) (name, tag string, ok bool) {
	colon, slash := strings.LastIndex(ref, ":"), strings.LastIndex(ref, "/")
	if colon <= slash {
		return "", "", false
	}
	name, tag = ref[:colon], ref[colon+1:]
	return name, tag, nameRule.MatchString(name) && !strings.Contains(name, "..") && tagRule.MatchString(tag)
}
