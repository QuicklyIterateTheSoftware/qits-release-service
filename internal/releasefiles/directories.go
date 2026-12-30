package releasefiles

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/pglock"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

const (
	// storeUnused is the age at which the pnpm store of a repository without requests
	// goes.
	storeUnused = 24 * time.Hour
	// linkWithin bounds the linking of a pnpm store: a request's first step waits for it,
	// and a download of everything takes about as long.
	linkWithin = 30 * time.Second
	// goGrace is how long the Go cache of a day outlives it: longer than any step runs.
	goGrace = 3 * time.Hour
	// goUnused is the age at which a compiled result goes. Go renews the date of one it
	// uses, at most once an hour: nothing that still runs has used this one.
	goUnused = 3 * time.Hour
	// sweepEvery is how often the caches of a node are cleaned.
	sweepEvery = time.Hour
	// forgottenAfter is the age at which a directory goes whose request is not on the node.
	forgottenAfter = 10 * time.Minute
)

var requestKey = regexp.MustCompile(`^rel-([a-z0-9]+)-rr-[0-9]+$`)

// storeOf names the pnpm store of a request's repository: the prefix of its requests. ""
// for a key of anything else, which gets and leaves none.
func storeOf(workKey string) string {
	if m := requestKey.FindStringSubmatch(workKey); m != nil {
		return m[1]
	}
	return ""
}

func directoryEnv(d store.ReleaseNodeDirectory) map[string]string {
	return map[string]string{"QITS_FILES_ROOT": WorkRoot, "QITS_FILES_KEY": d.WorkKey, "QITS_FILES_ID": d.ID,
		"QITS_FILES_STORE": storeOf(d.WorkKey), "QITS_FILES_USER": User + ":" + User,
		"QITS_FILES_LINK_SECONDS": strconv.Itoa(int(linkWithin.Seconds()))}
}

// standing is a standing container that takes commands now.
func (s *Service) standing(ctx context.Context, nodeID, kind string) (store.ReleaseNodeStanding, error) {
	r, err := s.q().GetNodeStanding(ctx, store.GetNodeStandingParams{NodeID: nodeID, Kind: kind})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return r, err
	}
	if why := s.away(r, err == nil); why != "" {
		return r, &NotReady{Why: why}
	}
	return r, nil
}

// Prepare makes the directory of a request before a container of it, and looks what that
// container can mount. What is in a directory that is there stays. It answers within a
// second or so, NotReady while it is not done.
func (s *Service) Prepare(ctx context.Context, a Ask) error {
	err := s.prepare(ctx, a)
	if ctx.Err() == nil {
		s.waited(a, err)
	}
	return err
}

func (s *Service) prepare(ctx context.Context, a Ask) error {
	if !workKeyRule.MatchString(a.WorkKey) {
		return fmt.Errorf("%q is no work key", a.WorkKey)
	}
	keeper, err := s.standing(ctx, a.NodeID, Keeper)
	if err != nil {
		return err
	}
	m, err := s.mirrorOf(ctx, a.NodeID)
	if err != nil {
		return err
	}
	q := s.q()
	key := store.GetNodeDirectoryParams{NodeID: a.NodeID, WorkKey: a.WorkKey}
	d, err := q.GetNodeDirectory(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := q.AddNodeDirectory(ctx, store.AddNodeDirectoryParams{ID: uuid.NewString(), NodeID: a.NodeID, WorkKey: a.WorkKey, CreatedAt: s.now()}); err != nil {
			return err
		}
		d, err = q.GetNodeDirectory(ctx, key)
	}
	if err != nil {
		return err
	}
	from := ""
	if objects(m, a.Spec.ProjectID, a.Spec.Repository) != "" {
		from = dsl.NodeGitObjects(a.Spec.ProjectID, a.Spec.Repository)
	}
	// The two are side by side: each is a round trip to the node.
	var wg sync.WaitGroup
	var made, looked error
	there := false
	wg.Go(func() { made = s.make(ctx, keeper.ContainerID, d) })
	if from != "" {
		wg.Go(func() { there, looked = s.hasObjects(ctx, a.NodeID, d.ID, from) })
	}
	wg.Wait()
	if why := s.keepsFailing(a, errors.Join(made, looked)); why != nil {
		return why
	}
	if made != nil {
		return notYet("the directory of the request is being made", made)
	}
	if looked != nil {
		return notYet("the preparer is asked for the repository's objects", looked)
	}
	return q.SeeNodeDirectory(ctx, store.SeeNodeDirectoryParams{ID: d.ID, GitObjects: there,
		Socket: s.Builder != nil && s.Builder.HasSocket(ctx, a.NodeID)})
}

// notYet is err as the caller gets it: everything between here and the node passes.
func notYet(what string, err error) error {
	if n, ok := errors.AsType[*NotReady](err); ok {
		return n
	}
	return &NotReady{Why: what + ": " + err.Error()}
}

// make runs also for a directory that was made: one that is gone would fail every
// container of the request. The pnpm store is linked the first time only.
func (s *Service) make(ctx context.Context, keeper string, d store.ReleaseNodeDirectory) error {
	q, env := s.q(), directoryEnv(d)
	if d.MadeAt != nil {
		delete(env, "QITS_FILES_STORE")
	}
	// One that ended has the same place until it is moved.
	old, err := q.ListEndedNodeDirectories(ctx, store.ListEndedNodeDirectoriesParams{NodeID: d.NodeID, WorkKey: &d.WorkKey})
	if err != nil {
		return err
	}
	for _, e := range old {
		if e.MovedAt == nil {
			if _, err := s.move(ctx, keeper, e, answerWithin); err != nil {
				return err
			}
		}
	}
	out, err := s.command(ctx, keeper, "files-make-"+d.ID, makeScript, env, answerWithin)
	if err != nil {
		if !errors.Is(err, errRuns) {
			_ = q.FailNodeDirectory(ctx, store.FailNodeDirectoryParams{ID: d.ID, Problem: clip(err.Error())})
		}
		return err
	}
	said := strings.Split(strings.TrimSpace(out), "\n")
	if !slices.Contains(said, "made") {
		return fmt.Errorf("%w did not make the directory: %s", errCommand, clip(out))
	}
	for _, line := range said {
		if strings.HasSuffix(line, "was not linked") {
			s.log().Warn("a release downloads its npm packages", "work_key", d.WorkKey, "why", clip(out))
		}
	}
	if _, err := q.GetNodeDirectoryByID(ctx, d.ID); errors.Is(err, pgx.ErrNoRows) {
		// It was deleted before it was made. No directory is without a row: this one is
		// deleted after forgottenAfter, unless the request is back.
		return errors.Join(errors.New("the request left the node meanwhile"),
			q.AddNodeDirectory(ctx, store.AddNodeDirectoryParams{ID: uuid.NewString(), NodeID: d.NodeID, WorkKey: d.WorkKey, CreatedAt: s.now()}))
	}
	if d.MadeAt != nil {
		return nil
	}
	return q.MadeNodeDirectory(ctx, store.MadeNodeDirectoryParams{ID: d.ID, MadeAt: s.now()})
}

// hasObjects asks the preparer, which has the whole mirror.
func (s *Service) hasObjects(ctx context.Context, nodeID, id, path string) (bool, error) {
	p, err := s.standing(ctx, nodeID, PreparerKind)
	if err != nil {
		return false, err
	}
	out, err := s.command(ctx, p.ContainerID, "files-objects-"+id, objectsScript, map[string]string{"QITS_FILES_OBJECTS": path}, answerWithin)
	return strings.TrimSpace(out) == "there", err
}

// Delete says that no container of a request is on a node any more, nor will be. The
// directory is deleted by itself (clean), also when the node comes back only in days.
func (s *Service) Delete(ctx context.Context, nodeID, workKey string) error {
	n, err := s.q().EndNodeDirectory(ctx, store.EndNodeDirectoryParams{NodeID: nodeID, WorkKey: workKey, EndedAt: s.now()})
	if err == nil && n > 0 {
		s.Kick()
	}
	return err
}

// move takes an ended directory away; there is false when it is deleted already. Clean and
// Prepare both do it, in any replica, and d may be old: once it was moved, what has its
// name is the directory of the request that came back. So one at a time looks at the row
// again and moves it.
func (s *Service) move(ctx context.Context, keeper string, d store.ReleaseNodeDirectory, within time.Duration) (there bool, err error) {
	release, ok, err := pglock.For(s.DB).Try(ctx, "release-files-move:"+d.ID)
	if err != nil {
		return true, err
	}
	if !ok {
		return true, &NotReady{Why: "the directory of an ended request is being moved away"}
	}
	defer release()
	now, err := s.q().GetNodeDirectoryByID(ctx, d.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || now.MovedAt != nil || now.EndedAt == nil {
		return true, err
	}
	if _, err := s.command(ctx, keeper, "files-move-"+d.ID, moveScript, directoryEnv(d), within); err != nil {
		return true, fmt.Errorf("the directory of an ended request could not be moved away: %w", err)
	}
	return true, s.q().MovedNodeDirectory(ctx, store.MovedNodeDirectoryParams{ID: d.ID, MovedAt: s.now()})
}

// startCleaning cleans every node that has a keeper, each by itself.
func (s *Service) startCleaning(ctx context.Context) error {
	rows, err := s.q().ListNodeStandings(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r.Kind != Keeper || s.away(r, true) != "" {
			continue
		}
		s.mu.Lock()
		busy := s.cleaning[r.NodeID]
		if s.cleaning == nil {
			s.cleaning = map[string]bool{}
		}
		s.cleaning[r.NodeID] = true
		s.mu.Unlock()
		if busy {
			continue
		}
		go func() {
			defer func() {
				s.mu.Lock()
				delete(s.cleaning, r.NodeID)
				s.mu.Unlock()
			}()
			if err := s.Clean(ctx, r.NodeID); err != nil && ctx.Err() == nil {
				s.log().Warn("the files of ended releases on a node could not all be deleted; it is tried again", "node", r.NodeName, "error", err)
			}
		}()
	}
	return nil
}

// Clean deletes the directories of ended requests on a node, one after the other, and
// once an hour what is unused in its caches.
func (s *Service) Clean(ctx context.Context, nodeID string) error {
	release, ok, err := pglock.For(s.DB).Try(ctx, "release-files:"+nodeID)
	if err != nil || !ok {
		return err
	}
	defer release()
	keeper, err := s.standing(ctx, nodeID, Keeper)
	if err != nil {
		return err
	}
	q := s.q()
	n, err := q.EndForgottenNodeDirectories(ctx, store.EndForgottenNodeDirectoriesParams{NodeID: nodeID, Now: s.now(), Before: s.now().Add(-forgottenAfter)})
	if err != nil {
		return err
	}
	if n > 0 {
		s.log().Info("directories on a node whose requests are not there any more are deleted", "node", nodeID, "directories", n)
	}
	ended, err := q.ListEndedNodeDirectories(ctx, store.ListEndedNodeDirectoriesParams{NodeID: nodeID})
	if err != nil {
		return err
	}
	var failed []error
	for _, d := range ended {
		if s.pauses(d.ID) {
			continue
		}
		err := s.delete(ctx, keeper.ContainerID, d)
		if s.tried(d.ID, err); err != nil {
			// The next one may go: a single directory holds up no other.
			failed = append(failed, fmt.Errorf("%s: %w", d.WorkKey, err))
			if err := q.FailNodeDirectory(ctx, store.FailNodeDirectoryParams{ID: d.ID, Problem: clip(err.Error())}); err != nil {
				return err
			}
			if _, there := s.Daemon.DaemonSpec(keeper.ContainerID); !there || ctx.Err() != nil {
				break
			}
		}
	}
	if (keeper.SweptAt == nil || s.now().Sub(*keeper.SweptAt) >= sweepEvery) && !s.pauses("sweep:"+nodeID) {
		err := errors.Join(s.sweep(ctx, keeper.ContainerID), s.dropRuns(ctx, nodeID))
		if s.tried("sweep:"+nodeID, err); err != nil {
			failed = append(failed, fmt.Errorf("the caches: %w", err))
		}
	}
	return errors.Join(failed...)
}

func (s *Service) delete(ctx context.Context, keeper string, d store.ReleaseNodeDirectory) error {
	if d.MovedAt == nil {
		if there, err := s.move(ctx, keeper, d, time.Minute); err != nil || !there {
			return err
		}
	}
	out, err := s.command(ctx, keeper, "files-delete-"+d.ID, deleteScript, directoryEnv(d), deleteWithin)
	if err != nil {
		return err
	}
	if strings.Contains(out, "was not handed on") {
		s.log().Warn("the next release of a repository downloads its npm packages", "work_key", d.WorkKey, "why", clip(out))
	}
	return s.q().DeleteNodeDirectory(ctx, d.ID)
}

func (s *Service) sweep(ctx context.Context, keeper string) error {
	minutes := func(d time.Duration) string { return strconv.Itoa(int(d.Minutes())) }
	out, err := s.command(ctx, keeper, "files-sweep", sweepScript, map[string]string{"QITS_FILES_ROOT": WorkRoot, "QITS_FILES_GO": goCachePath,
		"QITS_FILES_DAY": s.now().Add(-goGrace).Format("20060102"), "QITS_FILES_GO_MINUTES": minutes(goUnused), "QITS_FILES_STORE_MINUTES": minutes(storeUnused)}, deleteWithin)
	if err != nil {
		return err
	}
	if out = strings.TrimSpace(out); out != "" {
		s.log().Info("caches of a node that nothing uses were deleted", "deleted", strings.ReplaceAll(out, "\n", ", "))
	}
	return s.q().SweptNodeCaches(ctx, store.SweptNodeCachesParams{ContainerID: keeper, SweptAt: s.now()})
}

// dropRuns forgets the runs on a node that nobody came back for.
func (s *Service) dropRuns(ctx context.Context, nodeID string) error {
	for _, kind := range []string{Keeper, PreparerKind} {
		r, err := s.q().GetNodeStanding(ctx, store.GetNodeStandingParams{NodeID: nodeID, Kind: kind})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		left, err := s.q().DropNodeCommands(ctx, store.DropNodeCommandsParams{ContainerID: r.ContainerID, Before: s.now().Add(-forgottenRun)})
		if err != nil {
			return err
		}
		for _, c := range left {
			s.Daemon.ForgetCommand(ctx, r.ContainerID, runKey(c.Command, c.Run))
		}
	}
	return nil
}
