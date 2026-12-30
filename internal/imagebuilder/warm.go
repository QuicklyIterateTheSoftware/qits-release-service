package imagebuilder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// A builder unpacks a base image once, and a large one takes minutes. So the images that
// builds were lately made from are unpacked ahead of time: in a builder whose store does
// not have them, and after a new version of one was published.
//
// Which ones is read off the logs of the builds, which name each image. The store
// does not say it: the base layers of a build that imports the layers of the image before
// (--import-cache) are named there by the steps in that image's history. The newest version of each is stored
// beside the pins, for all nodes together, so that a new builder knows them too.

const (
	// basesSource is the row of release_image_pins with the base images.
	basesSource = "bases"
	// baseAge is how long after its last use by a build an image is unpacked ahead of time.
	baseAge = 7 * 24 * time.Hour
	// warmWait is for one image.
	warmWait = 20 * time.Minute
	// warmRetry is the wait after one that failed.
	warmRetry = time.Hour
	// yieldPoll is how often a warm-up looks for a build that began.
	yieldPoll = 2 * time.Second
)

// warmScript has BuildKit pull and unpack QITS_BUILDER_IMAGE: a step on it needs its
// files. The name of that step says for which image it was, and Keep holds on to it
// (warmStep). What it did is on its output.
const warmScript = `set -uo pipefail
for i in $(seq 60); do buildctl debug workers > /dev/null 2>&1 && break; sleep 1; done
mkdir -p /tmp/qits-warm && cd /tmp/qits-warm || exit 1
printf 'FROM %s\nCOPY Dockerfile /.qits-warm/%s\n' "$QITS_BUILDER_IMAGE" "$QITS_BUILDER_IMAGE" > Dockerfile
exec buildctl build --progress plain --frontend dockerfile.v0 --local context=. --local dockerfile=. 2>&1
`

const warmStep = "COPY Dockerfile /.qits-warm/"

// baseLine is how the script of a build names a base image at the end of its log.
var baseLine = regexp.MustCompile(`(?m)^QITS_IMAGE_BASE=([A-Za-z0-9][A-Za-z0-9._:/-]*)$`)

var basesMu sync.Mutex

// Base is an image that builds are made from.
type Base struct {
	Image string    `json:"image"`
	Used  time.Time `json:"used"`
}

// MergeBases is known with the images of used: of releases of the same image only the
// newest stays, and nothing that no build used for baseAge. The last used is first.
func MergeBases(known, used []Base, now time.Time) []Base {
	out := []Base{}
	for _, b := range slices.Concat(known, used) {
		name, tag := splitTag(b.Image)
		i := slices.IndexFunc(out, func(o Base) bool {
			of, other := splitTag(o.Image)
			return of == name && (other == tag || calver(other) != nil && calver(tag) != nil)
		})
		if i < 0 {
			out = append(out, b)
			continue
		}
		if _, other := splitTag(out[i].Image); slices.Compare(calver(tag), calver(other)) > 0 {
			out[i].Image = b.Image
		}
		if b.Used.After(out[i].Used) {
			out[i].Used = b.Used
		}
	}
	out = slices.DeleteFunc(out, func(b Base) bool { return now.Sub(b.Used) > baseAge })
	slices.SortStableFunc(out, func(a, b Base) int { return b.Used.Compare(a.Used) })
	return out
}

// NoteBases stores the images that the build with this log was made from.
func NoteBases(ctx context.Context, q *store.Queries, log string, now time.Time) error {
	used := []Base{}
	for _, m := range baseLine.FindAllStringSubmatch(log, -1) {
		if _, tag := splitTag(m[1]); tag != "" {
			used = append(used, Base{Image: m[1], Used: now})
		}
	}
	if len(used) == 0 {
		return nil
	}
	return changeBases(ctx, q, now, func(known []Base) []Base { return MergeBases(known, used, now) })
}

// family is what of an image stays the same in all its releases.
func family(image string) string {
	if name, tag := splitTag(image); calver(tag) != nil {
		return name
	}
	return image
}

// warmSteps is the records of the images that were unpacked ahead of time and are among
// bases, of each the newest that is there: its next release may not be yet.
func warmSteps(records []Record, bases []string) []string {
	wanted := map[string]bool{}
	for _, b := range bases {
		wanted[family(b)] = true
	}
	type step struct {
		release []int
		r       Record
	}
	newest := map[string]step{}
	for _, r := range records {
		_, image, ok := strings.Cut(r.Description, warmStep)
		if !ok || !wanted[family(image)] {
			continue
		}
		_, tag := splitTag(image)
		n := step{calver(tag), r}
		old, had := newest[family(image)]
		if by := slices.Compare(n.release, old.release); !had || by > 0 || by == 0 && r.CreatedAt.After(old.r.CreatedAt) {
			newest[family(image)] = n
		}
	}
	out := []string{}
	for _, s := range newest {
		out = append(out, s.r.ID)
	}
	return out
}

// bases is the stored ones. A pin is a text, and so is each of them there, as an older
// version of this service reads the same rows.
func readBases(ctx context.Context, q *store.Queries) ([]Base, error) {
	stored, err := readPins(ctx, q)
	if err != nil {
		return nil, err
	}
	return parseBases(stored[basesSource]), nil
}

func parseBases(stored []string) []Base {
	var out []Base
	for _, text := range stored {
		image, at, _ := strings.Cut(text, " ")
		if used, err := time.Parse(time.RFC3339, at); err == nil {
			out = append(out, Base{Image: image, Used: used})
		}
	}
	return out
}

func changeBases(ctx context.Context, q *store.Queries, now time.Time, change func(known []Base) []Base) error {
	// Another process may write between the two: then a build or a release is missing
	// until the next one.
	basesMu.Lock()
	defer basesMu.Unlock()
	known, err := readBases(ctx, q)
	if err != nil {
		return err
	}
	texts := []string{}
	for _, b := range MergeBases(change(known), nil, now) {
		texts = append(texts, b.Image+" "+b.Used.UTC().Format(time.RFC3339))
	}
	raw, err := json.Marshal(texts)
	if err != nil {
		return err
	}
	return q.SaveImagePins(ctx, store.SaveImagePinsParams{Source: basesSource, Pins: raw, ReadAt: now})
}

// Published says that a version of an image was published. Where builds were made from
// the image, it is unpacked ahead of time.
func (s *Service) Published(ctx context.Context, name, version string) {
	rows, err := s.q().ListImageBuilders(ctx)
	if err == nil && len(rows) == 0 {
		return
	}
	again := []string{}
	if err == nil {
		err = changeBases(ctx, s.q(), s.now(), func(known []Base) []Base {
			for i, b := range known {
				of, tag := splitTag(b.Image)
				if !sameImage(of, name) {
					continue
				}
				if calver(tag) != nil && slices.Compare(calver(version), calver(tag)) > 0 {
					known[i].Image = of + ":" + version
				}
				// A tag that moved names other layers now.
				again = append(again, known[i].Image)
			}
			return known
		})
	}
	if err != nil {
		s.log().Warn("a new version of an image is not unpacked ahead of time", "image", name, "version", version, "error", err)
		return
	}
	s.init()
	s.mu.Lock()
	for _, done := range s.warm {
		for _, image := range again {
			delete(done, image)
		}
	}
	s.mu.Unlock()
	poke(s.warmKick)
}

// WarmUp unpacks one image in each builder that lacks one and has nothing else to do.
func (s *Service) WarmUp(ctx context.Context) error {
	rows, err := s.q().ListImageBuilders(ctx)
	if err != nil || len(rows) == 0 {
		return err
	}
	bases, err := readBases(ctx, s.q())
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	for _, r := range rows {
		image, ok := s.lacks(r.ContainerID, bases)
		if !ok || !Usable(r) || r.Builds > 0 || !s.Daemon.DaemonConnected(r.ContainerID) {
			continue
		}
		wg.Go(func() {
			if err := s.warmUp(ctx, r.NodeID, r.ContainerID, image); err != nil && ctx.Err() == nil {
				s.log().Warn("a base image could not be unpacked ahead of time; the first build does it", "node", r.NodeName, "image", image, "error", err)
			}
		})
	}
	wg.Wait()
	return nil
}

// lacks is the first of bases that this process has not had unpacked in the builder.
// After a restart it asks for each once more, which takes a second for one that is there.
func (s *Service) lacks(containerID string, bases []Base) (string, bool) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	// One that no build used for baseAge went, and is unpacked again once one does.
	maps.DeleteFunc(s.warm[containerID], func(image string, _ time.Time) bool {
		return !slices.ContainsFunc(bases, func(b Base) bool { return b.Image == image && now.Sub(b.Used) <= baseAge })
	})
	for _, b := range bases {
		if until, had := s.warm[containerID][b.Image]; now.Sub(b.Used) <= baseAge && (!had || !until.IsZero() && !until.After(now)) {
			return b.Image, true
		}
	}
	return "", false
}

// warmed notes that image is done, or with until that it is tried again then.
func (s *Service) warmed(containerID, image string, until time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.warm == nil {
		s.warm = map[string]map[string]time.Time{}
	}
	if s.warm[containerID] == nil {
		s.warm[containerID] = map[string]time.Time{}
	}
	s.warm[containerID][image] = until
}

// changing says whether the builder is to be exchanged. It is so for settleTime before the
// exchange, which would end what runs in it.
func changing(r store.ReleaseImageBuilder) bool {
	return r.Exchanging || r.RequestHash == nil || r.WantedHash != nil && *r.WantedHash != *r.RequestHash
}

// warmUp unpacks image. A build goes first, and so does an exchange of the builder: when
// one begins this ends, and goes on once the builder is free. What is unpacked by then stays, and what both need BuildKit does
// once, for the build.
func (s *Service) warmUp(ctx context.Context, node, containerID, image string) error {
	release, ok, err := pglock.For(s.DB).Try(ctx, "image-builder-warm:"+node)
	if err != nil || !ok {
		return err
	}
	defer release()
	r, err := s.q().GetImageBuilder(ctx, node)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	// After the clean-up, which reads what the last build used off the times.
	if r.ContainerID != containerID || !usable(r) || changing(r) || r.CleanAskedAt != nil || s.short(ctx, r) != "" {
		return nil
	}
	if open, err := s.q().CountOpenSharedBuilds(ctx, containerID); err != nil || open > 0 {
		return err
	}
	run, cancel := context.WithCancel(ctx)
	var yielded atomic.Pointer[string]
	yield := func(why string) { yielded.Store(&why); cancel() }
	exchanged := func(ctx context.Context) bool {
		now, err := s.q().GetImageBuilder(ctx, node)
		return err == nil && (now.ContainerID != containerID || changing(now) || *now.RequestHash != *r.RequestHash)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		tick := time.NewTicker(s.yieldPoll())
		defer tick.Stop()
		for {
			select {
			case <-run.Done():
				return
			case <-tick.C:
			}
			if open, err := s.q().CountOpenSharedBuilds(run, containerID); err == nil && open > 0 {
				yield("a build began")
				return
			}
			if exchanged(run) {
				yield("the builder is exchanged")
				return
			}
		}
	})
	began := s.now()
	out, _, err := s.commandFor(run, warmWait, containerID, "warm", warmScript, map[string]string{"QITS_BUILDER_IMAGE": image})
	cancel()
	wg.Wait()
	if err != nil && ctx.Err() == nil && yielded.Load() == nil && exchanged(ctx) {
		// It was quicker than the look above.
		yield("the builder is exchanged")
	}
	took := s.now().Sub(began).Round(100 * time.Millisecond)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil && yielded.Load() != nil:
		s.log().Info("a base image is unpacked later", "node", r.NodeName, "image", image, "after", took.String(), "why", *yielded.Load())
		return nil
	case err != nil:
		s.warmed(containerID, image, s.now().Add(warmRetry))
		return fmt.Errorf("after %s: %w", took, err)
	}
	s.warmed(containerID, image, time.Time{})
	layers := unpacked(out)
	s.log().Info("a base image was unpacked ahead of time", "node", r.NodeName, "image", image, "took", took.String(), "layers", layers)
	poke(s.warmKick)
	if layers == 0 {
		return nil
	}
	// The version before it goes now, and not only after the next build.
	if err := s.askClean(ctx, node); err != nil {
		s.log().Warn("the clean-up after a new base image could not be asked for; the next build asks for one", "node", r.NodeName, "error", err)
	}
	return nil
}

func (s *Service) yieldPoll() time.Duration {
	if s.Poll > 0 {
		return s.Poll
	}
	return yieldPoll
}

// unpacked is how many layers a build of BuildKit says it unpacked.
func unpacked(log string) int {
	n := 0
	for line := range strings.Lines(log) {
		if strings.Contains(line, " extracting sha256:") && strings.HasSuffix(strings.TrimSpace(line), " done") {
			n++
		}
	}
	return n
}
