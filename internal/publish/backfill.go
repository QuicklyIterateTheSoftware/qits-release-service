package publish

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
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
//
// Nor may it hold the release up: each request has backfillRequestTimeout
// rather than the publish path's five minutes, the whole backfill has
// backfillBudget (less when the step's own time ends before), nothing is
// sent twice, and the first request the store does not answer at all
// (a transport error or a timeout, not an answered status) stops it, since
// a store that does not answer one will not answer the next. What is not
// reached is left for the next release.

// backfillNewest bounds the backfill to the newest versions of a package.
// The GC keeps the newest two of each, so five covers what is left.
const backfillNewest = 5

// backfillRequestTimeout bounds each backfill request, backfillBudget the
// whole backfill of a release. Variables so tests can shrink them.
var (
	backfillRequestTimeout = 10 * time.Second
	backfillBudget         = 60 * time.Second
)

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

// ReleasedBefore says whether v and current are release versions and v is
// the older (qits-3949).
func ReleasedBefore(v, current string) bool {
	return calverRule.MatchString(v) && calverRule.MatchString(current) && calverNewer(v, current) > 0
}

// storedVersion is one version of a package in the store: the release
// version the SBOM is keyed by, and the Go module version for a Go module.
type storedVersion struct{ version, goVersion string }

// backfill is one release's run of the SBOM backfill: the store, the
// deadline of its budget and whether it has stopped.
type backfill struct {
	r        registry
	deadline time.Time
	log      io.Writer
	stopped  bool
}

// backfillSboms runs the backfill for every contract package of m.
func (r registry) backfillSboms(m Manifest, log io.Writer) {
	b := &backfill{r: r, deadline: r.within(backfillBudget), log: log}
	for _, a := range m.Artifacts {
		if b.stopped {
			return
		}
		if a.hasGeneratedSbom() {
			b.sbom(a, m.Version)
		}
	}
}

// errBackfillStopped answers every request once the backfill has stopped.
var errBackfillStopped = errors.New("the sbom backfill has stopped")

// do sends one request bounded by backfillRequestTimeout and the budget.
// It answers errBackfillStopped, having logged once and stopped the
// backfill, when the budget is spent or the store did not answer; an
// answered status, a 5xx included, is the caller's to judge.
func (b *backfill) do(method, url string, body []byte, ctype string) (int, []byte, error) {
	if b.stopped {
		return 0, nil, errBackfillStopped
	}
	if !time.Now().Before(b.deadline) {
		b.stop(nil)
		return 0, nil, errBackfillStopped
	}
	ctx, cancel := context.WithTimeout(context.Background(), backfillRequestTimeout)
	defer cancel()
	ctx, cancelBudget := context.WithDeadline(ctx, b.deadline)
	defer cancelBudget()
	a, err := b.r.once(ctx, method, url, body, ctype, nil)
	var se storeError
	if a.status == 0 && errors.As(err, &se) {
		if !time.Now().Before(b.deadline) {
			b.stop(nil)
		} else {
			b.stop(err)
		}
		return 0, nil, errBackfillStopped
	}
	return a.status, a.body, err
}

// stop ends the backfill, saying why: the store's failure, or with nil
// that the budget is spent.
func (b *backfill) stop(err error) {
	b.stopped = true
	if err == nil {
		fmt.Fprintf(b.log, "qits-release: sbom backfill: out of time; the rest is left for the next release\n")
		return
	}
	fmt.Fprintf(b.log, "qits-release: sbom backfill: %s; the rest is left for the next release\n", redact(err.Error()))
}

// sbom submits the generated SBOM for each of a's newest stored versions
// (other than this release's) the store holds none for.
func (b *backfill) sbom(a Artifact, current string) {
	log := b.log
	versions, err := b.storedVersions(a)
	if errors.Is(err, errBackfillStopped) {
		return
	}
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
		url := b.r.base + "/artifacts/sboms/" + a.Type + "/" + a.Name + "/-/" + v.version
		status, _, err := b.do(http.MethodGet, url, nil, "")
		switch {
		case errors.Is(err, errBackfillStopped):
			return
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
		status, body, err := b.do(http.MethodPut, url, doc, "application/vnd.cyclonedx+json")
		switch {
		case errors.Is(err, errBackfillStopped):
			return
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
func (b *backfill) storedVersions(a Artifact) ([]storedVersion, error) {
	r := b.r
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
	status, body, err := b.do(http.MethodGet, url, nil, "")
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
