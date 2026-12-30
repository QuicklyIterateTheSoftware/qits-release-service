package imagebuilder

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// What stays in a builder's store (qits-5447, owner ruling): what is in use, plus
// the latest. No size and no age rule. The rules are those of the runner's builder
// (qits-system-runner-godaemon, internal/buildplane/keep.go), which goes once
// releases have left the leases (qits-5342). A layer stays when
//
//   - a pin names the base image it was pulled for,
//   - it was unpacked ahead of time for an image that builds were lately made from
//     (warm.go),
//   - it is of the newest release of an image that was pulled, and no pin
//     names a newer one,
//   - a build of an open release request used it,
//   - the latest build of a base image used it (or reused it: Reused); a
//     deployable image, on which nothing is built, keeps none (qits-5565), or
//   - a build that is running now may use it;
//
// and with it every layer below it. The rest is deleted.
//
// A cache mount (RUN --mount=type=cache) is no layer: every build of the node
// writes into the same one, and nothing says which of its files are still used.
// So it goes once it is cacheMountAge old, whoever uses it, and the next build
// starts a new one. Nothing unused outlives that.

// slack is how much earlier than a build a record may be dated, and later than its
// end, and still count as its own: the times of the records are of the node's clock,
// which Look compares with this service's only to a second or so. It only keeps more.
const slack = 20 * time.Second

// cacheMountAge is how old a cache mount gets (owner ruling).
const cacheMountAge = 24 * time.Hour

const cacheMountType = "exec.cachemount"

// Record is one record of `buildctl du --verbose --format '{{json .}}'`.
type Record struct {
	ID          string     `json:"id"`
	Type        string     `json:"recordType"`
	InUse       bool       `json:"inUse"`
	Size        int64      `json:"size"`
	CreatedAt   time.Time  `json:"createdAt"`
	LastUsedAt  *time.Time `json:"lastUsedAt"`
	Parents     []string   `json:"parents"`
	Description string     `json:"description"`
}

// expired says whether r is a cache mount that has to go. One a step holds
// right now stays until the next clean-up.
func (r Record) expired(now time.Time) bool {
	return r.Type == cacheMountType && !r.InUse && now.Sub(r.CreatedAt) >= cacheMountAge
}

func (r Record) used() time.Time {
	if r.LastUsedAt != nil && r.LastUsedAt.After(r.CreatedAt) {
		return *r.LastUsedAt
	}
	return r.CreatedAt
}

// recordID is how BuildKit spells a record's id; anything else is never put into a filter.
var recordID = regexp.MustCompile(`^[a-z0-9]{8,64}$`)

// ParseRecords reads the du output; an answer that is no list of records, or
// a record without a plain id, is an error: nothing is decided on it.
func ParseRecords(out string) ([]Record, error) {
	out = strings.TrimSpace(out)
	if out == "" || out == "null" {
		return nil, nil
	}
	var records []Record
	if err := json.Unmarshal([]byte(out), &records); err != nil {
		return nil, errors.New("the builder's records do not parse")
	}
	for _, r := range records {
		if !recordID.MatchString(r.ID) {
			return nil, fmt.Errorf("the builder has a record with the id %q", r.ID)
		}
	}
	return records, nil
}

// Build is one image build on the shared builder.
type Build struct {
	// Lease and ID name it: its container and the id daemontarget gave it.
	Lease, ID string
	// Open: its release request is open. Image is what it built:
	// repository|directory|Dockerfile|target, and for a build that publishes
	// also |image:version.
	Open    bool
	Image   string
	Started time.Time
	// Layers is what the build used; nil until it ended and was read.
	Layers []string
	// Reused is the steps of the build of Image before it that it reused, as
	// far as BuildKit does not say so (Reused).
	Reused []string
	Ended  bool
	// EndedAt bounds what the build made: BuildKit may list a layer only
	// after its client went, as when a build is cancelled.
	EndedAt time.Time
}

// UsedSince is the records used at or after at: what a build that started then
// used, and maybe layers of a build beside it, which only keeps more.
func UsedSince(records []Record, at time.Time) []string {
	out := []string{}
	for _, r := range records {
		if !r.used().Before(at.Add(-slack)) {
			out = append(out, r.ID)
		}
	}
	return out
}

// Reused is the layers of before, the build of the same image before b, that b
// reused without BuildKit noting it: a step that comes from the cache is marked
// as used only when a later step or the export reads it, so the steps of an
// earlier stage (a module download, an npm ci) are not. A layer counts as
// reused unless b made the same step anew, or a step below it.
func Reused(records []Record, before, b Build) []string {
	byID := make(map[string]Record, len(records))
	for _, r := range records {
		byID[r.ID] = r
	}
	used, anew := map[string]bool{}, map[string]bool{}
	for _, id := range b.Layers {
		used[id] = true
		if r := byID[id]; !r.CreatedAt.Before(b.Started) {
			anew[r.Description] = true
		}
	}
	memo := map[string]bool{}
	var stale func(id string) bool
	stale = func(id string) bool {
		if s, ok := memo[id]; ok {
			return s
		}
		memo[id] = false
		r := byID[id]
		s := !used[id] && anew[r.Description] || slices.ContainsFunc(r.Parents, stale)
		memo[id] = s
		return s
	}
	out := []string{}
	for _, id := range slices.Concat(before.Layers, before.Reused) {
		r, ok := byID[id]
		if _, _, base := pulled(r.Description); ok && !base && !used[id] && !stale(id) && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// step is what b built, the same in every release.
func (b Build) step() string {
	if fields := strings.Split(b.Image, "|"); len(fields) > 4 {
		return strings.Join(fields[:4], "|")
	}
	return b.Image
}

// published is the repository of b and the image it published; ok is false for
// one that published none, or did not say so.
func (b Build) published() (repository, name, version string, ok bool) {
	fields := strings.Split(b.Image, "|")
	if len(fields) != 5 {
		return "", "", "", false
	}
	name, version = splitTag(fields[4])
	return fields[0], name, version, name != "" && version != ""
}

// CurrentBuilds is the builds that still keep layers: every one that runs or is of
// an open request, and the latest one of each base image (qits-5565). The images of a
// repository are base images when a pin names one of them: something is built
// on it. They are released together, so a newer pin of one says that this
// node's builds of all of them are not the latest: another node made that one.
func CurrentBuilds(builds []Build, pins []string) []Build {
	latest := map[string]int{}
	pinned := map[string][]string{} // by repository, the pins of its images
	for i, b := range builds {
		repository, name, _, ok := b.published()
		if !ok || !b.Ended {
			continue
		}
		if j, had := latest[b.step()]; !had || !b.Started.Before(builds[j].Started) {
			latest[b.step()] = i
		}
		for _, pin := range pins {
			if of, _ := splitTag(strings.TrimSpace(pin)); sameImage(name, of) {
				pinned[repository] = append(pinned[repository], pin)
			}
		}
	}
	base := func(i int, b Build) bool {
		repository, _, version, ok := b.published()
		if j, had := latest[b.step()]; !ok || !had || i != j || len(pinned[repository]) == 0 {
			return false
		}
		return !slices.ContainsFunc(pinned[repository], func(pin string) bool {
			_, release := splitTag(strings.TrimSpace(pin))
			return calver(release) != nil && slices.Compare(calver(release), calver(version)) > 0
		})
	}
	out := []Build{}
	for i, b := range builds {
		if b.Open || !b.Ended || base(i, b) {
			out = append(out, b)
		}
	}
	return out
}

// Keep is the ids of the records that stay at now. bases are the images that
// builds were lately made from: what was unpacked of them ahead of time stays.
func Keep(records []Record, pins []string, builds []Build, now time.Time, bases ...string) map[string]bool {
	byID := make(map[string]Record, len(records))
	for _, r := range records {
		byID[r.ID] = r
	}
	keep := map[string]bool{}
	var add func(id string)
	add = func(id string) {
		r, ok := byID[id]
		if !ok || keep[id] || r.expired(now) {
			return
		}
		keep[id] = true
		for _, p := range r.Parents {
			add(p)
		}
	}
	current := currentBases(records, pins)
	for _, r := range records {
		if image, digest, ok := pulled(r.Description); r.InUse || ok && current[image+"@"+digest] {
			add(r.ID)
		}
	}
	for _, id := range warmSteps(records, bases) {
		add(id)
	}
	// A reused step stays only on a base image that is current itself, so what
	// a Dockerfile no longer has goes with the next version of its base.
	onCurrentBase := func(id string) bool {
		for r, ok := byID[id]; ok; {
			if image, digest, base := pulled(r.Description); base {
				return current[image+"@"+digest]
			}
			if len(r.Parents) == 0 {
				return false
			}
			r, ok = byID[r.Parents[0]]
		}
		return false
	}
	for _, b := range builds {
		for _, id := range b.Layers {
			add(id)
		}
		for _, id := range b.Reused {
			if onCurrentBase(id) {
				add(id)
			}
		}
		for _, r := range records {
			if b.Ended && !r.CreatedAt.Before(b.Started.Add(-slack)) && !r.CreatedAt.After(b.EndedAt.Add(slack)) {
				add(r.ID)
			}
		}
		if b.Layers == nil {
			for _, id := range UsedSince(records, b.Started) {
				add(id)
			}
		}
	}
	return keep
}

// currentBases is the pulled images that stay, as name:tag@digest: those a pin
// names, and the newest release of each unless a pin names a newer one: then it
// is neither in use nor the latest. A tag that moved keeps its latest digest.
func currentBases(records []Record, pins []string) map[string]bool {
	type base struct {
		digest string
		used   time.Time
	}
	seen := map[string]base{}
	for _, r := range records {
		image, digest, ok := pulled(r.Description)
		if b, had := seen[image]; ok && (!had || r.used().After(b.used)) {
			seen[image] = base{digest, r.used()}
		}
	}
	newest := map[string]string{}
	for image := range seen {
		name, tag := splitTag(image)
		if calver(tag) != nil && slices.Compare(calver(tag), calver(newest[name])) > 0 {
			newest[name] = tag
		}
	}
	out := map[string]bool{}
	for image, b := range seen {
		name, tag := splitTag(image)
		if newest[name] == tag && tag != "" && !slices.ContainsFunc(pins, func(pin string) bool { return newerRelease(name, tag, pin) }) ||
			slices.ContainsFunc(pins, func(pin string) bool { return sameImage(image, pin) }) {
			out[image+"@"+b.digest] = true
		}
	}
	return out
}

// newerRelease says whether pin names a newer release of the image name than tag.
func newerRelease(name, tag, pin string) bool {
	pin, _, _ = strings.Cut(strings.TrimSpace(pin), "@")
	pinned, release := splitTag(pin)
	return calver(release) != nil && slices.Compare(calver(release), calver(tag)) > 0 && sameImage(name, pinned)
}

const pulledFrom = "pulled from "

// pulled is the image and digest of a base image's layer.
func pulled(description string) (image, digest string, ok bool) {
	rest, ok := strings.CutPrefix(description, pulledFrom)
	if !ok {
		return "", "", false
	}
	image, digest, ok = strings.Cut(strings.TrimSpace(rest), "@")
	return image, digest, ok && image != ""
}

func splitTag(image string) (name, tag string) {
	i := strings.LastIndexByte(image, ':')
	if i <= strings.LastIndexByte(image, '/') {
		return image, ""
	}
	return image[:i], image[i+1:]
}

var calverRule = regexp.MustCompile(`^(\d{4})\.(\d{1,4})\.(\d{1,6})$`)

func calver(tag string) []int {
	m := calverRule.FindStringSubmatch(tag)
	if m == nil {
		return nil
	}
	out := make([]int, 3)
	for i := range out {
		out[i], _ = strconv.Atoi(m[i+1])
	}
	return out
}

// sameImage says whether a pin names a pulled image. A pin leaves out the
// registry's host, and may leave out the mirror (hub/) and Docker Hub's
// library/: a name that ends in the other, at a slash, is the same. That can
// only keep more.
func sameImage(image, pin string) bool {
	image, pin = strings.TrimPrefix(strings.TrimSpace(image), "docker.io/library/"), strings.TrimSpace(pin)
	pin, _, _ = strings.Cut(pin, "@")
	pin = strings.TrimPrefix(pin, "docker.io/library/")
	return pin != "" && (image == pin || strings.HasSuffix(image, "/"+pin) || strings.HasSuffix(pin, "/"+image))
}

// Doomed is the records to delete, a layer before the layers below it.
func Doomed(records []Record, keep map[string]bool) []string {
	depth := map[string]int{}
	byID := make(map[string]Record, len(records))
	for _, r := range records {
		byID[r.ID] = r
	}
	var of func(id string) int
	of = func(id string) int {
		if d, ok := depth[id]; ok {
			return d
		}
		depth[id] = 0
		d := 0
		for _, p := range byID[id].Parents {
			d = max(d, of(p)+1)
		}
		depth[id] = d
		return d
	}
	out := []string{}
	for _, r := range records {
		if !keep[r.ID] && !r.InUse {
			out = append(out, r.ID)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return of(b) - of(a) })
	return out
}
