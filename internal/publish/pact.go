package publish

import (
	"encoding/json"
	"io"
	"strings"
	"time"
)

// The registry's calls, one request each, for this service's consumer pact
// with qits-artifacts-goservice (internal/contracts, qits-4217): each runs
// the publish step's own registry code against base with a fixed bearer.
// They are not for production use.

const pactID = "pact"

func pactRegistry(base string) registry {
	return registry{base: strings.TrimRight(base, "/"), token: "pact-token"}
}

// PactHashOf reads the store's content hash of eco name at which (a
// version, or newest); found is false when the store holds none.
func PactHashOf(base, eco, name, which string) (version, contentHash string, found bool, err error) {
	s, err := pactRegistry(base).hashOf(eco, name, which)
	if err != nil || s == nil {
		return "", "", false, err
	}
	if s.ContentHash != nil {
		contentHash = *s.ContentHash
	}
	return s.Version, contentHash, true, nil
}

// PactForeign is why eco name@newest is not repo's to skip onto, or "" when
// it is: the release-origin read.
func PactForeign(base, eco, name, newest, repo string) (string, error) {
	return pactRegistry(base).foreign(eco, name, newest, repo, io.Discard)
}

// PactPut uploads body to path under base as one file of an upload is
// sent, refusing an answer other than 200 or 201.
func PactPut(base, path string, body []byte, ctype string) error {
	r := pactRegistry(base)
	return r.put(r.base+path, body, ctype, nil)
}

// PactSbom submits doc as the SBOM of eco name at version.
func PactSbom(base, eco, name, version string, doc []byte) error {
	return pactRegistry(base).sbom(Artifact{ID: pactID, Type: eco, Name: name}, version, map[string][]byte{pactID + ".sbom.json": doc})
}

// PactPublishDaemon publishes bin as the daemon name at version, with no
// SBOM, and answers the outcome.
func PactPublishDaemon(base, name, version string, bin []byte) (string, error) {
	p, err := pactRegistry(base).publishDaemon(Artifact{ID: pactID, Type: TypeDaemon, Name: name}, Manifest{Version: version},
		map[string][]byte{pactID + ".bin": bin}, "", io.Discard)
	return p.Outcome, err
}

// PactPublishDocs publishes tgz as the docs site at version and answers the
// outcome.
func PactPublishDocs(base, repo, project, site, version string, tgz []byte) (string, error) {
	p, err := pactRegistry(base).publishDocs(Artifact{ID: pactID, Type: TypeDocs, Name: site},
		Manifest{Version: version, Repository: repo, ProjectSlug: project},
		map[string][]byte{pactID + ".tgz": tgz}, "", io.Discard)
	return p.Outcome, err
}

// PactPublishStoredDocs publishes the docs site at version from one file that
// ci-baselines holds, and answers the outcome.
func PactPublishStoredDocs(base, repo, project, site, version, path, sha256 string, size int64) (string, error) {
	list, err := json.Marshal(docsFiles{Files: []docsFile{{Path: path, Sha256: sha256, Size: size}}})
	if err != nil {
		return "", err
	}
	p, err := pactRegistry(base).publishDocs(Artifact{ID: pactID, Type: TypeDocs, Name: site},
		Manifest{Version: version, Repository: repo, ProjectSlug: project},
		map[string][]byte{pactID + refsFile: list}, "", io.Discard)
	return p.Outcome, err
}

// PactNewestDocs reads the newest version of a docs site and its content
// hash; found is false when the store holds none.
func PactNewestDocs(base, site string) (version, contentHash string, found bool, err error) {
	return pactRegistry(base).newestDocs(site)
}

// PactImageTags reads the tags the store holds of an image, as the image
// SBOM backfill asks for them.
func PactImageTags(base, name string) (map[string]bool, error) {
	r := pactRegistry(base)
	b := &backfill{r: r, deadline: time.Now().Add(imageBackfillBudget), log: io.Discard}
	return b.imageTags(name)
}
