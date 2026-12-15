package publish

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
)

// The image SBOM backfill (qits-3949). The images a repository released
// before qits-release made their SBOMs (qits-3934), or while its publish
// step could not submit them (the bootstrap, qits-3941), have none in the
// store, and qits-maintenance keeps a ticket open per image until each
// listed version has one. The GC does not collect them for it: the
// versions are pinned (a Dockerfile or a CI step on main, a release on the
// ledger), so they stay, and stay without an SBOM.
//
// So the service also makes, for the publish step only, the SBOM of each
// image of the release at each of the repository's earlier released
// versions — the newest ImageBackfillVersions of them — from the
// Dockerfile at that version's tag and the build args that version's build
// got (Manifest.EarlierImages). The publish step, after the release's own
// uploads, lists the versions the store holds an SBOM for, once per image,
// and submits the rest.
//
// The rules are the contract backfill's (backfill.go): it never fails the
// release, a held SBOM is never overwritten (a version the listing names
// is not sent, and the store keeps the first document anyway), and the
// requests share a budget and stop at the first the store does not answer.
// What is not reached is left for the next release.

// ImageBackfillVersions bounds the earlier versions of a release's images
// the service makes SBOMs for: the newest this many released before it.
const ImageBackfillVersions = 40

// imageBackfillBudget bounds the whole image backfill of a release. A
// variable so tests can shrink it.
var imageBackfillBudget = 90 * time.Second

// EarlierImageSbom is the SBOM of one image of the release at one of the
// repository's earlier released versions.
type EarlierImageSbom struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Sbom    []byte `json:"sbom"`
}

// backfillImageSboms submits each of m.EarlierImages whose version the
// store holds no SBOM for: newest first, at most ImageBackfillVersions per
// image, never this release's own version.
func (r registry) backfillImageSboms(m Manifest, log io.Writer) {
	if len(m.EarlierImages) == 0 {
		return
	}
	b := &backfill{r: r, deadline: time.Now().Add(imageBackfillBudget), log: log}
	var names []string
	byName := map[string][]EarlierImageSbom{}
	for _, e := range m.EarlierImages {
		if e.Version == m.Version || !calverRule.MatchString(e.Version) {
			continue
		}
		if _, ok := byName[e.Name]; !ok {
			names = append(names, e.Name)
		}
		byName[e.Name] = append(byName[e.Name], e)
	}
	for _, name := range names {
		if b.stopped {
			return
		}
		b.image(name, byName[name])
	}
}

// image submits the SBOMs of the versions of one image the store holds
// none for.
func (b *backfill) image(name string, earlier []EarlierImageSbom) {
	log := b.log
	held, err := b.heldSbomVersions("docker", name)
	if errors.Is(err, errBackfillStopped) {
		return
	}
	if err != nil {
		fmt.Fprintf(log, "qits-release: sbom backfill: docker %s: the versions with an SBOM cannot be listed: %s; left\n", name, redact(err.Error()))
		return
	}
	slices.SortStableFunc(earlier, func(x, y EarlierImageSbom) int { return calverNewer(x.Version, y.Version) })
	earlier = slices.CompactFunc(earlier, func(x, y EarlierImageSbom) bool { return x.Version == y.Version })
	if len(earlier) > ImageBackfillVersions {
		earlier = earlier[:ImageBackfillVersions]
	}
	for _, e := range earlier {
		if held[e.Version] {
			continue
		}
		url := b.r.base + "/artifacts/sboms/docker/" + name + "/-/" + e.Version
		status, body, err := b.do(http.MethodPut, url, e.Sbom, "application/vnd.cyclonedx+json")
		switch {
		case errors.Is(err, errBackfillStopped):
			return
		case err != nil:
			fmt.Fprintf(log, "qits-release: sbom backfill: docker %s %s: %s; left\n", name, e.Version, redact(err.Error()))
		case status == http.StatusOK:
			fmt.Fprintf(log, "qits-release: sbom backfill: docker %s %s: the store already holds an SBOM; it is kept\n", name, e.Version)
		case status != http.StatusCreated:
			fmt.Fprintf(log, "qits-release: sbom backfill: docker %s %s: PUT %s answered %d: %s; left\n", name, e.Version, url, status, redact(excerpt(body)))
		default:
			fmt.Fprintf(log, "qits-release: sbom backfill: docker %s %s had no SBOM; submitted its Dockerfile's\n", name, e.Version)
		}
	}
}

// heldSbomVersions are the versions of a package the SBOM store holds a
// document for, from its listing; a package it holds none of answers 404.
func (b *backfill) heldSbomVersions(packageType, name string) (map[string]bool, error) {
	url := b.r.base + "/artifacts/sboms/" + packageType + "/" + name
	status, body, err := b.do(http.MethodGet, url, nil, "")
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound:
		return map[string]bool{}, nil
	case status != http.StatusOK:
		return nil, fmt.Errorf("GET %s answered %d", url, status)
	}
	var listing struct {
		Versions []struct {
			Version string `json:"version"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(body, &listing); err != nil {
		return nil, fmt.Errorf("GET %s answered no listing: %v", url, err)
	}
	held := make(map[string]bool, len(listing.Versions))
	for _, v := range listing.Versions {
		held[v.Version] = true
	}
	return held, nil
}
