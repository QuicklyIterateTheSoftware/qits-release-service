package imagebuilder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

const (
	// cleanBatch is how many records one prune names.
	cleanBatch = 150
	// cleanRounds is how often one clean-up looks: a layer goes only once the layers
	// above it are gone.
	cleanRounds = 4
	// commandWait is for one look at the store or one prune.
	commandWait = 5 * time.Minute
	// cleanRetry is the wait after a clean-up that failed.
	cleanRetry = 5 * time.Minute
	// pinsAge is how often the pins are read.
	pinsAge = 15 * time.Minute
	// maxListing is the largest listing of a store that is read; the store of the
	// runner's builder on the workstation had one of 1.5 MB.
	maxListing = 64 << 20
)

// lookScript prints the time of the node, the size of the store's file system, the
// kills for want of memory since the container started, and the records of the store,
// each on a line of its own, the records last.
const lookScript = `set -euo pipefail
date +%s.%N
df -B1 --output=size "$QITS_BUILDER_STORE" | tail -n 1
{ grep '^oom_kill ' /sys/fs/cgroup/memory.events || echo 'oom_kill 0'; } | cut -d' ' -f2
buildctl du --verbose --format '{{json .}}' 2> /tmp/qits-look.err || { cat /tmp/qits-look.err; exit 1; }
`

// pruneScript deletes the records that QITS_BUILDER_RECORDS names. BuildKit itself
// deletes none that a build holds.
const pruneScript = `set -euo pipefail
filters=()
for id in $QITS_BUILDER_RECORDS; do filters+=(--filter "id==$id"); done
[ "${#filters[@]}" -gt 0 ]
buildctl prune --all "${filters[@]}" > /dev/null
`

// Pins says which images qits-maintenance found named: those the platform's
// repositories pin (DockerPins), and those pinned elsewhere (PinnedImages).
type Pins interface {
	DockerPins(ctx context.Context) ([]string, error)
	PinnedImages(ctx context.Context) ([]string, error)
}

// refreshPins reads the pins when they are pinsAge old. Each list by itself: one that
// cannot be read, or is empty, is no answer, and the last one stays.
func (s *Service) refreshPins(ctx context.Context) {
	if s.Pins == nil {
		return
	}
	now := s.now()
	s.mu.Lock()
	due := now.Sub(s.pinsRead) >= pinsAge
	if due {
		s.pinsRead = now
	}
	s.mu.Unlock()
	if !due {
		return
	}
	changed := false
	for _, source := range []struct {
		name string
		read func(context.Context) ([]string, error)
	}{{"repositories", s.Pins.DockerPins}, {"images", s.Pins.PinnedImages}} {
		pins, err := source.read(ctx)
		if err == nil && len(pins) == 0 {
			err = errors.New("the list is empty")
		}
		if err == nil {
			var c bool
			c, err = s.savePins(ctx, source.name, pins)
			changed = changed || c
		}
		if err != nil && ctx.Err() == nil {
			s.log().Warn("the pinned images could not be read; the image builders keep to the last ones", "source", source.name, "error", err)
		}
	}
	if changed {
		if err := s.q().AskImageClean(ctx, store.AskImageCleanParams{AskedAt: now}); err != nil && ctx.Err() == nil {
			s.log().Warn("the clean-up after new pins could not be asked for; the next build asks for one", "error", err)
		}
		s.init()
		poke(s.cleanKick)
	}
}

func (s *Service) savePins(ctx context.Context, source string, pins []string) (changed bool, err error) {
	pins = slices.Clone(pins)
	slices.Sort(pins)
	pins = slices.Compact(pins)
	before, err := s.storedPins(ctx)
	if err != nil {
		return false, err
	}
	raw, err := json.Marshal(pins)
	if err != nil {
		return false, err
	}
	return !slices.Equal(before[source], pins), s.q().SaveImagePins(ctx, store.SaveImagePinsParams{Source: source, Pins: raw, ReadAt: s.now()})
}

func (s *Service) storedPins(ctx context.Context) (map[string][]string, error) {
	rows, err := s.q().ListImagePins(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, r := range rows {
		var pins []string
		if err := json.Unmarshal(r.Pins, &pins); err != nil {
			return nil, fmt.Errorf("the stored pins of %s do not parse: %w", r.Source, err)
		}
		out[r.Source] = pins
	}
	return out, nil
}

// CleanOwed cleans every store that a clean-up is owed for and whose step daemon is
// connected to this process, side by side.
func (s *Service) CleanOwed(ctx context.Context) error {
	rows, err := s.q().ListImageBuilders(ctx)
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	for _, r := range rows {
		if !s.owed(r.CleanAskedAt, r.CleanRetryAt) || !s.Daemon.DaemonConnected(r.ContainerID) {
			continue
		}
		wg.Go(func() {
			if err := s.clean(ctx, r.NodeID); err != nil && ctx.Err() == nil {
				s.log().Warn("the store of an image builder could not be cleaned; it is tried again", "node", r.NodeName, "error", err)
			}
		})
	}
	wg.Wait()
	return nil
}

func (s *Service) owed(asked, retry *time.Time) bool {
	return asked != nil && (retry == nil || !retry.After(s.now()))
}

// clean is one clean-up of a node's store. One process at a time does it, and it holds
// nothing that a build waits for.
func (s *Service) clean(ctx context.Context, node string) error {
	release, ok, err := pglock.For(s.DB).Try(ctx, "image-builder-clean:"+node)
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
	if !usable(r) || !s.owed(r.CleanAskedAt, r.CleanRetryAt) {
		return nil
	}
	did, err := s.cleanStore(ctx, r)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if ferr := s.q().FailImageClean(ctx, store.FailImageCleanParams{NodeID: node, ContainerID: r.ContainerID, RetryAt: s.now().Add(cleanRetry),
			CleanResult: clip("it failed: " + err.Error())}); ferr != nil {
			return ferr
		}
		return err
	}
	s.log().Info("the store of an image builder was cleaned", "node", r.NodeName, "result", did)
	return s.q().DoneImageClean(ctx, store.DoneImageCleanParams{NodeID: node, ContainerID: r.ContainerID, AskedAt: *r.CleanAskedAt, CleanedAt: s.now(), CleanResult: clip(did)})
}

func (s *Service) cleanStore(ctx context.Context, r store.ReleaseImageBuilder) (string, error) {
	kept, deleted := 0, map[string]int64{}
	for range cleanRounds {
		// The builds before the look: what a build used that began or ended since is not
		// in the records.
		_, before, _, err := s.keep(ctx, r.ContainerID, nil, false)
		if err != nil {
			return "", err
		}
		asked := s.now()
		records, err := s.look(ctx, r)
		if err != nil {
			return "", err
		}
		if err := s.note(ctx, r.ContainerID, records, asked); err != nil {
			return "", err
		}
		keep, builds, why, err := s.keep(ctx, r.ContainerID, records, true)
		if err != nil {
			return "", err
		}
		if why != "" {
			return "nothing deleted: " + why, nil
		}
		doomed := Doomed(records, keep)
		kept = len(records) - len(doomed)
		if len(doomed) == 0 {
			break
		}
		if !slices.Equal(before, builds) {
			continue
		}
		size := map[string]int64{}
		for _, rec := range records {
			size[rec.ID] = rec.Size
		}
		for batch := range slices.Chunk(doomed, cleanBatch) {
			// Asked again right before each one.
			now, since, why, err := s.keep(ctx, r.ContainerID, records, false)
			if err != nil {
				return "", err
			}
			if why != "" || !slices.Equal(since, before) {
				break
			}
			batch = slices.DeleteFunc(slices.Clone(batch), func(id string) bool { return now[id] })
			if len(batch) == 0 {
				continue
			}
			if _, _, err := s.command(ctx, r.ContainerID, "prune", pruneScript, map[string]string{"QITS_BUILDER_RECORDS": strings.Join(batch, " ")}); err != nil {
				return "", err
			}
			for _, id := range batch {
				deleted[id] = size[id]
			}
		}
	}
	bytes := int64(0)
	for _, b := range deleted {
		bytes += b
	}
	return fmt.Sprintf("kept %d layers, deleted %d (%.1f GiB)", kept, len(deleted), float64(bytes)/(1<<30)), nil
}

// keep is the ids of records that stay for the builds and pins of now, and those
// builds, by name and whether they ended; why nothing may be deleted at all otherwise. forget:
// the builds that keep nothing any more go off the record.
func (s *Service) keep(ctx context.Context, containerID string, records []Record, forget bool) (keep map[string]bool, names []string, why string, err error) {
	stored, err := s.storedPins(ctx)
	if err != nil {
		return nil, nil, "", err
	}
	if len(stored["repositories"]) == 0 || len(stored["images"]) == 0 {
		return nil, nil, "the pins of qits-maintenance were not read yet", nil
	}
	pins := slices.Concat(stored["repositories"], stored["images"])
	builds, err := s.builds(ctx, containerID)
	if err != nil {
		return nil, nil, "", err
	}
	current := CurrentBuilds(builds, pins)
	stays := map[[2]string]bool{}
	for _, b := range current {
		stays[[2]string{b.Lease, b.ID}] = true
		names = append(names, fmt.Sprint(b.Lease, " ", b.ID, " ", b.Ended))
	}
	for _, b := range builds {
		if forget && !stays[[2]string{b.Lease, b.ID}] {
			if err := s.q().DeleteSharedBuild(ctx, store.DeleteSharedBuildParams{LeaseID: b.Lease, BuildID: b.ID}); err != nil {
				return nil, nil, "", err
			}
		}
	}
	bases := []string{}
	for _, b := range MergeBases(parseBases(stored[basesSource]), nil, s.now()) {
		bases = append(bases, b.Image)
	}
	return Keep(records, pins, current, s.now(), bases...), names, "", nil
}

func (s *Service) builds(ctx context.Context, containerID string) ([]Build, error) {
	rows, err := s.q().ListSharedBuilds(ctx, containerID)
	if err != nil {
		return nil, err
	}
	out := make([]Build, 0, len(rows))
	for _, r := range rows {
		b := Build{Lease: r.LeaseID, ID: r.BuildID, Open: r.Open, Image: r.Image, Started: r.StartedAt, Ended: r.EndedAt != nil}
		if b.Ended {
			b.EndedAt = *r.EndedAt
		}
		for _, list := range []struct {
			raw []byte
			to  *[]string
		}{{r.Layers, &b.Layers}, {r.Reused, &b.Reused}} {
			if list.raw != nil {
				if err := json.Unmarshal(list.raw, list.to); err != nil {
					return nil, fmt.Errorf("the layers of the build %s in %s do not parse: %w", r.BuildID, r.LeaseID, err)
				}
			}
		}
		out = append(out, b)
	}
	return out, nil
}

// note writes down the layers of the builds that ended before records were asked for,
// so that none keeps all that was used since it started.
func (s *Service) note(ctx context.Context, containerID string, records []Record, asked time.Time) error {
	builds, err := s.builds(ctx, containerID)
	if err != nil {
		return err
	}
	bases := []Base{}
	for i := range builds {
		b := &builds[i]
		if !b.Ended || b.Layers != nil || b.EndedAt.After(asked) {
			continue
		}
		b.Layers = UsedSince(records, b.Started)
		bases = append(bases, basesOf(records, b.Layers, b.Started)...)
		// Oldest first: the last one before it with layers.
		for j := i - 1; j >= 0; j-- {
			if before := builds[j]; before.step() == b.step() && before.Layers != nil && before.Started.Before(b.Started) {
				b.Reused = Reused(records, before, *b)
				break
			}
		}
		layers, err := json.Marshal(b.Layers)
		if err != nil {
			return err
		}
		var reused []byte
		if len(b.Reused) > 0 {
			if reused, err = json.Marshal(b.Reused); err != nil {
				return err
			}
		}
		if err := s.q().NoteSharedBuild(ctx, store.NoteSharedBuildParams{LeaseID: b.Lease, BuildID: b.ID, Layers: layers, Reused: reused}); err != nil {
			return err
		}
	}
	if len(bases) == 0 {
		return nil
	}
	return s.changeBases(ctx, func(known []Base) []Base { return MergeBases(known, bases, s.now()) })
}

// look reads the store of r. The times of its records are of the node's clock, and are
// answered in this service's.
func (s *Service) look(ctx context.Context, r store.ReleaseImageBuilder) ([]Record, error) {
	out, at, err := s.command(ctx, r.ContainerID, "look", lookScript, nil)
	if err != nil {
		return nil, err
	}
	fields := strings.SplitN(out, "\n", 4)
	if len(fields) != 4 {
		return nil, errors.New("the builder's answer about its store is not complete")
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(fields[0]), 64)
	if err != nil {
		return nil, errors.New("the builder's answer about its store has no time")
	}
	size, err1 := strconv.ParseInt(strings.TrimSpace(fields[1]), 10, 64)
	kills, err2 := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64)
	if err := errors.Join(err1, err2); err != nil {
		return nil, fmt.Errorf("the builder's answer about its store cannot be read: %w", err)
	}
	records, err := ParseRecords(fields[3])
	if err != nil {
		return nil, err
	}
	ahead := time.UnixMicro(int64(seconds * 1e6)).Sub(at)
	for i := range records {
		rec := &records[i]
		rec.CreatedAt = rec.CreatedAt.Add(-ahead)
		if rec.LastUsedAt != nil {
			used := rec.LastUsedAt.Add(-ahead)
			rec.LastUsedAt = &used
		}
	}
	if kills > r.OomKills {
		// The count starts at 0 with each start of the container.
		s.log().Warn("build steps were killed for want of memory in the image builder of a node; raise it with qits release-request image-builders set",
			"node", r.NodeName, "memory_mb", r.MemoryMb, "kills", kills, "before", r.OomKills)
	}
	return records, s.q().LookedAtImageStore(ctx, store.LookedAtImageStoreParams{NodeID: r.NodeID, ContainerID: r.ContainerID, DiskBytes: size, OomKills: kills})
}

// command runs script in the builder and answers what it printed, and when it started
// in this service's time, to a few seconds. Nothing of it stays there.
func (s *Service) command(ctx context.Context, containerID, what, script string, env map[string]string) (string, time.Time, error) {
	return s.commandFor(ctx, commandWait, containerID, what, script, env)
}

func (s *Service) commandFor(ctx context.Context, wait time.Duration, containerID, what, script string, env map[string]string) (string, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	key := "image-builder-" + what + "-" + uuid.NewString()
	before := s.now()
	st, err := s.Daemon.Run(ctx, containerID, target.Exec{ID: key, Script: script, Env: env})
	started := before.Add(s.now().Sub(before) / 2)
	defer func() {
		// Also when ctx ended, and never waited for long.
		c, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err != nil || st.State == target.ExecRunning {
			if cerr := s.Daemon.Cancel(c, containerID, key); cerr != nil {
				return
			}
		}
		s.Daemon.ForgetCommand(c, containerID, key)
	}()
	if err != nil {
		return "", started, fmt.Errorf("the builder did not take a command: %w", err)
	}
	poll := s.Poll
	if poll <= 0 {
		poll = time.Second
	}
	for st.State == target.ExecRunning {
		select {
		case <-ctx.Done():
			err = fmt.Errorf("a command in the builder did not end in time: %w", ctx.Err())
			return "", started, err
		case <-time.After(poll):
		}
		var got target.ExecState
		if got, err = s.Daemon.State(ctx, containerID, key); err != nil {
			return "", started, err
		}
		st = got
	}
	var out strings.Builder
	for after := ""; ; {
		var page target.LogPage
		if page, err = s.Daemon.Log(ctx, containerID, key, after); err != nil {
			return "", started, err
		}
		out.WriteString(page.Text)
		if page.Next == "" {
			break
		}
		if out.Len() > maxListing {
			err = errors.New("the builder answered more than is read")
			return "", started, err
		}
		after = page.Next
	}
	if st.State != target.ExecExited || st.ExitCode == nil || *st.ExitCode != 0 {
		text := strings.TrimSpace(out.String())
		if len(text) > 500 {
			text = text[len(text)-500:]
		}
		code := "none"
		if st.ExitCode != nil {
			code = strconv.Itoa(*st.ExitCode)
		}
		return "", started, fmt.Errorf("the command %s in the builder ended %s with exit code %s: %s", what, st.State, code, strings.ToValidUTF8(text, "?"))
	}
	return out.String(), started, nil
}
