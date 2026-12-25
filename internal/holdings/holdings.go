// Package holdings asks qits-artifacts whether it holds one released
// version of an artifact (qits-5285): what the publish step's exit code
// alone does not prove. It reads what the publish step itself reads before
// an upload (the content hashes, a docs site's versions), an image's
// manifest as imagepins does, and the version lists of the other kinds.
package holdings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
	"qits.wohlben.eu/qits-release-service/internal/imagepins"
	"qits.wohlben.eu/qits-release-service/internal/publish"
)

// TypeImage is an Item that is a docker image; the other types are
// internal/publish's.
const TypeImage = "docker"

// maxAnswer bounds one answer: a docs site lists each of its versions.
const maxAnswer = 32 << 20

// Item is one version of one artifact.
type Item struct {
	// Type is TypeImage or one of internal/publish's types.
	Type string
	// Name is the package, a Go artifact's module path, the docs site, the
	// daemon, the APK or the image. With Sbom it is the name the SBOM is
	// filed under: a Go artifact's short name.
	Name    string
	Version string
	// Sbom asks for the SBOM filed under Type and Name, not the artifact.
	Sbom bool
}

func (i Item) String() string {
	what := i.Type
	if i.Sbom {
		what = "the SBOM of " + i.Type
	}
	return what + " " + i.Name + " " + i.Version
}

// Registry asks the platform's registry.
type Registry struct {
	// Origin is the registry's origin, https://registry.qits.<domain>.
	Origin string
	HTTP   *http.Client
}

// New is a Registry at origin that sends the bearer of tokens.
func New(origin string, tokens httpx.TokenSource) *Registry {
	origin = strings.TrimRight(origin, "/")
	t := &httpx.Transport{Tokens: tokens, AllowedHosts: []string{origin}}
	return &Registry{Origin: origin, HTTP: &http.Client{Transport: t, Timeout: 15 * time.Second}}
}

// Holds says whether the registry holds it. digest is an image's, "" for
// any other. An error means the registry did not say: neither held nor
// missing.
func (r *Registry) Holds(ctx context.Context, it Item) (held bool, digest string, err error) {
	if it.Name == "" || it.Version == "" || strings.Contains(it.Name, "..") || strings.ContainsAny(it.Name+it.Version, "?#% ") {
		return false, "", fmt.Errorf("holdings: %q names no artifact version", it)
	}
	if it.Sbom {
		held, err = r.listed(ctx, "/artifacts/sboms/"+it.Type+"/"+it.Name, it.Version)
		return held, "", err
	}
	switch it.Type {
	case TypeImage:
		ref, err := (&imagepins.Registry{Origin: r.Origin, HTTP: r.HTTP}).Pin(ctx, it.Name+":"+it.Version)
		if errors.Is(err, imagepins.ErrNoImage) {
			return false, "", nil
		}
		if err != nil {
			return false, "", err
		}
		_, digest, _ = strings.Cut(ref, "@")
		return true, digest, nil
	case publish.TypeMaven, publish.TypeNpm, publish.TypeGo:
		// Never "newest" by accident: that names another version.
		if it.Version == "newest" {
			return false, "", fmt.Errorf("holdings: %q names no artifact version", it)
		}
		held, _, err = r.get(ctx, "/artifacts/content-hashes/"+it.Type+"/"+it.Name+"/-/"+it.Version)
		return held, "", err
	case publish.TypeDocs:
		held, err = r.listed(ctx, "/artifacts/docs/docs/"+it.Name, it.Version)
	case publish.TypeDaemon:
		held, err = r.listed(ctx, "/artifacts/api/repositories/daemons/daemons/"+it.Name+"/versions", it.Version)
	case publish.TypeApk:
		held, err = r.listed(ctx, "/artifacts/api/repositories/apk/apks/"+it.Name+"/versions", it.Version)
	default:
		return false, "", fmt.Errorf("holdings: the type %q cannot be asked for", it.Type)
	}
	return held, "", err
}

// listed says whether the version list at p names version; a 404 is a
// package with none.
func (r *Registry) listed(ctx context.Context, p, version string) (bool, error) {
	found, body, err := r.get(ctx, p)
	if err != nil || !found {
		return false, err
	}
	var doc struct {
		Versions *[]struct {
			Version string `json:"version"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Versions == nil {
		return false, fmt.Errorf("holdings: GET %s answered no version list", p)
	}
	for _, v := range *doc.Versions {
		if v.Version == version {
			return true, nil
		}
	}
	return false, nil
}

// get reads p: its body on a 200, found false on a 404, and an error for
// everything else.
func (r *Registry) get(ctx context.Context, p string) (found bool, body []byte, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.Origin+p, nil)
	if err != nil {
		return false, nil, err
	}
	res, err := r.HTTP.Do(req)
	if err != nil {
		return false, nil, fmt.Errorf("holdings: GET %s: %w", p, err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return false, nil, nil
	default:
		return false, nil, fmt.Errorf("holdings: GET %s answered %d", p, res.StatusCode)
	}
	if body, err = io.ReadAll(io.LimitReader(res.Body, maxAnswer+1)); err != nil {
		return false, nil, fmt.Errorf("holdings: GET %s: %w", p, err)
	}
	if len(body) > maxAnswer {
		return false, nil, fmt.Errorf("holdings: GET %s answered more than %d bytes", p, maxAnswer)
	}
	return true, body, nil
}
