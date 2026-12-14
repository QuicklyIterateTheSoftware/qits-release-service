package publish

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The self-healing SBOM backfill (qits-3927). Contract packages (pacts and
// golden masters) published before qits-release generated their SBOM have
// none in the store, and since they change rarely their newest versions
// stay without one for weeks. So every publish step, after the release's
// own uploads, looks at each contract package the release declares —
// including one skipped as unchanged — lists the versions the store holds
// and submits the generated SBOM for each of the newest few that has none.
//
// It never fails the release: anything but a 404 on the SBOM read, and any
// failure of a listing or a submission, is logged in the step's output and
// left. A held SBOM is never overwritten: only a 404 leads to a PUT.

// backfillNewest bounds the backfill to the newest versions of a package.
// The GC keeps the newest two of each, so five covers what is left.
const backfillNewest = 5

// calverRule is a release version: YYYY.MDD.HMMSS.
var calverRule = regexp.MustCompile(`^[1-9][0-9]{3}\.[1-9][0-9]{2,3}\.(?:0|[1-9][0-9]{0,5})$`)

// goReleaseRule is a release's Go module version: v0.YYYYMMDD.HMMSS.
var goReleaseRule = regexp.MustCompile(`^v0\.([0-9]{4})([0-9]{2})([0-9]{2})\.(0|[1-9][0-9]{0,5})$`)

// calverOfGo is the release version a Go module version was made from, the
// inverse of GoVersion; false when it was made from none.
func calverOfGo(v string) (string, bool) {
	m := goReleaseRule.FindStringSubmatch(v)
	if m == nil {
		return "", false
	}
	month, _ := strconv.Atoi(m[2])
	day, _ := strconv.Atoi(m[3])
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return "", false
	}
	return fmt.Sprintf("%s.%d.%s", m[1], month*100+day, m[4]), true
}

// calverNewer orders release versions newest first.
func calverNewer(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range 3 {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return y - x
		}
	}
	return 0
}

// storedVersion is one version of a package in the store: the release
// version the SBOM is keyed by, and the Go module version for a Go module.
type storedVersion struct{ version, goVersion string }

// backfillSboms runs the backfill for every contract package of m.
func (r registry) backfillSboms(m Manifest, log io.Writer) {
	for _, a := range m.Artifacts {
		if a.hasGeneratedSbom() {
			r.backfillSbom(a, m.Version, log)
		}
	}
}

// backfillSbom submits the generated SBOM for each of a's newest stored
// versions (other than this release's) the store holds none for.
func (r registry) backfillSbom(a Artifact, current string, log io.Writer) {
	versions, err := r.storedVersions(a)
	if err != nil {
		fmt.Fprintf(log, "qits-release: sbom backfill: %s %s: the versions cannot be listed: %s; left\n", a.Type, a.Name, redact(err.Error()))
		return
	}
	versions = slices.DeleteFunc(versions, func(v storedVersion) bool { return v.version == current })
	slices.SortFunc(versions, func(x, y storedVersion) int { return calverNewer(x.version, y.version) })
	versions = slices.CompactFunc(versions, func(x, y storedVersion) bool { return x.version == y.version })
	if len(versions) > backfillNewest {
		versions = versions[:backfillNewest]
	}
	for _, v := range versions {
		url := r.base + "/artifacts/sboms/" + a.Type + "/" + a.Name + "/-/" + v.version
		status, _, err := r.do(http.MethodGet, url, nil, "", nil)
		switch {
		case err != nil:
			fmt.Fprintf(log, "qits-release: sbom backfill: %s %s %s: %s; left\n", a.Type, a.Name, v.version, redact(err.Error()))
			continue
		case status == http.StatusOK:
			continue
		case status != http.StatusNotFound:
			fmt.Fprintf(log, "qits-release: sbom backfill: %s %s %s: GET %s answered %d; left\n", a.Type, a.Name, v.version, url, status)
			continue
		}
		doc, err := contractSbom(a, Manifest{Version: v.version, GoVersion: v.goVersion})
		if err != nil {
			fmt.Fprintf(log, "qits-release: sbom backfill: %s %s %s: %v; left\n", a.Type, a.Name, v.version, err)
			continue
		}
		status, body, err := r.do(http.MethodPut, url, doc, "application/vnd.cyclonedx+json", nil)
		switch {
		case err != nil:
			fmt.Fprintf(log, "qits-release: sbom backfill: %s %s %s: %s; left\n", a.Type, a.Name, v.version, redact(err.Error()))
		case status != http.StatusOK && status != http.StatusCreated:
			fmt.Fprintf(log, "qits-release: sbom backfill: %s %s %s: PUT %s answered %d: %s; left\n", a.Type, a.Name, v.version, url, status, redact(excerpt(body)))
		default:
			fmt.Fprintf(log, "qits-release: sbom backfill: %s %s %s had no SBOM; submitted\n", a.Type, a.Name, v.version)
		}
	}
}

// storedVersions lists the versions the store holds of a, from the
// ecosystem's own listing: maven-metadata.xml, the npm packument, the Go
// module's @v/list. A package the store does not hold has none.
func (r registry) storedVersions(a Artifact) ([]storedVersion, error) {
	var url string
	switch a.Type {
	case TypeMaven:
		group, artifact, _ := strings.Cut(a.Name, ":")
		url = r.base + "/artifacts/maven/maven/" + strings.ReplaceAll(group, ".", "/") + "/" + artifact + "/maven-metadata.xml"
	case TypeNpm:
		url = r.base + "/artifacts/npm/npm/" + strings.Replace(a.Name, "/", "%2f", 1)
	case TypeGo:
		url = r.base + "/artifacts/go/go/" + caseEscape(a.Module) + "/@v/list"
	default:
		return nil, fmt.Errorf("the type %q has no version listing", a.Type)
	}
	status, body, err := r.do(http.MethodGet, url, nil, "", nil)
	switch {
	case err != nil:
		return nil, err
	case status == http.StatusNotFound:
		return nil, nil
	case status != http.StatusOK:
		return nil, fmt.Errorf("GET %s answered %d", url, status)
	}
	var out []storedVersion
	switch a.Type {
	case TypeMaven:
		var meta struct {
			Versions []string `xml:"versioning>versions>version"`
		}
		if err := xml.Unmarshal(body, &meta); err != nil {
			return nil, fmt.Errorf("GET %s answered no maven metadata: %v", url, err)
		}
		for _, v := range meta.Versions {
			if v = strings.TrimSpace(v); calverRule.MatchString(v) {
				out = append(out, storedVersion{version: v})
			}
		}
	case TypeNpm:
		var packument struct {
			Versions map[string]any `json:"versions"`
		}
		if err := json.Unmarshal(body, &packument); err != nil {
			return nil, fmt.Errorf("GET %s answered no packument: %v", url, err)
		}
		for v := range packument.Versions {
			if calverRule.MatchString(v) {
				out = append(out, storedVersion{version: v})
			}
		}
	case TypeGo:
		for _, line := range strings.Split(string(body), "\n") {
			gv := strings.TrimSpace(line)
			if v, ok := calverOfGo(gv); ok {
				out = append(out, storedVersion{version: v, goVersion: gv})
			}
		}
	}
	return out, nil
}
