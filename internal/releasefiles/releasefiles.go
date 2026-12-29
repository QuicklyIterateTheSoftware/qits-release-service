// Package releasefiles gives the releases on the nodes of nodes-control what they have
// there beside their container (qits-5342): the container request itself, the directory
// of each request below Root, the caches, and two standing containers on each node, the
// preparer and the keeper.
//
// Which nodes these are, and where a request runs, says internal/nodehome (Nodes). While
// it names none, nothing here asks nodes-control for anything.
//
//	request.go      what the containers are
//	directories.go  the directories: made before a request's first container, deleted
//	                after its last one, whenever the node is there
//	standing.go     the preparer and the keeper, and their exchange for a newer image
//	scripts.go      what the keeper runs
package releasefiles

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

const (
	// Interval is how often every node is looked at.
	Interval = 15 * time.Second
	// answerWithin is how long Prepare waits for a command: it is asked in a pass over
	// all requests.
	answerWithin = 900 * time.Millisecond
	// deleteWithin bounds one deletion; what is left is deleted in the next.
	deleteWithin = 30 * time.Minute
	// maxText is the most that is read of a command's output.
	maxText = 64 << 10
)

// Containers is the part of nodes-control the service calls (nodescontrol.Client).
type Containers interface {
	Put(ctx context.Context, id string, r nodescontrol.Request) (nodescontrol.Container, error)
	Container(ctx context.Context, id string) (c nodescontrol.Container, found bool, err error)
	Start(ctx context.Context, id string) (nodescontrol.Container, error)
	GiveUp(ctx context.Context, id string) (found bool, err error)
	Mirrors(ctx context.Context) ([]nodescontrol.Mirror, error)
}

// Daemon runs commands in the standing containers, through their step daemons
// (daemontarget.Target).
type Daemon interface {
	BuilderEnv(ctx context.Context, containerID string) (env, secrets map[string]string, err error)
	// DaemonSpec is the mark that the connected daemon of a container names; false when
	// none is connected to this process.
	DaemonSpec(containerID string) (mark string, connected bool)
	Run(ctx context.Context, containerID string, e target.Exec) (target.ExecState, error)
	State(ctx context.Context, containerID, execID string) (target.ExecState, error)
	Log(ctx context.Context, containerID, execID, after string) (target.LogPage, error)
	Cancel(ctx context.Context, containerID, execID string) error
	ForgetCommand(ctx context.Context, containerID, key string)
	ForgetBuilder(ctx context.Context, containerID string) error
}

// Builder is the shared image builder of a node (imagebuilder.Service).
type Builder interface {
	// HasSocket says whether the builder of the node has a socket for containers.
	HasSocket(ctx context.Context, nodeID string) bool
}

// Service keeps the files of the nodes.
type Service struct {
	DB         *db.Pool
	Containers Containers
	Daemon     Daemon
	Nodes      Nodes
	// Builder may be nil: then every request builds its images itself.
	Builder Builder
	// Image is the tools image by its digest, and Login one for its pull; nil when the
	// pull needs none.
	Image func(ctx context.Context) (string, error)
	Login func(ctx context.Context, containerID string) (*nodescontrol.RegistryLogin, error)
	// DropLogin deletes the token of a login that nodes-control did not take; nil: it ends
	// by itself.
	DropLogin func(ctx context.Context, tokenID string)
	// Environment is what the preparer has beside the node's variables: the platform's
	// registries (checkout.Platform.Registries).
	Environment map[string]string
	// Registry is the platform's registry host.
	Registry string
	// Changed, if set, is called when a command ended that a Prepare did not wait for: the
	// request asks again then, not only at its next look.
	Changed func()
	Logger  *slog.Logger
	Now     func() time.Time

	once sync.Once
	kick chan struct{}

	mu       sync.Mutex
	mirror   answers
	cleaning map[string]bool
	watched  map[string]bool
	failures map[string]failure
}

func (s *Service) log() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) q() *store.Queries { return store.Open(s.DB) }

func (s *Service) init() { s.once.Do(func() { s.kick = make(chan struct{}, 1) }) }

// Kick has every node looked at now.
func (s *Service) Kick() {
	s.init()
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Run keeps the containers and deletes what is owed, until ctx ends. A deletion may take
// minutes and holds up nothing else.
func (s *Service) Run(ctx context.Context) {
	s.init()
	tick := time.NewTicker(Interval)
	defer tick.Stop()
	for {
		if err := s.Converge(ctx, nil); err != nil && ctx.Err() == nil {
			s.log().Warn("the standing containers of the releases' nodes could not be looked at; it is tried again", "error", err)
		}
		if err := s.startCleaning(ctx); err != nil && ctx.Err() == nil {
			s.log().Warn("the directories of ended releases could not be looked at; it is tried again", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.kick:
		}
	}
}

// errRuns: a command has not ended in the time it was given.
var errRuns = errors.New("it still runs")

// errCommand: a command ran and failed. Other errors say that it did not run.
var errCommand = errors.New("the command")

// failure is what failed n times in a row and is not tried before until.
type failure struct {
	n     int
	until time.Time
}

// maxPause is the longest wait after a failure; the first one is a minute.
const maxPause = time.Hour

func (s *Service) pauses(what string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now().Before(s.failures[what].until)
}

// tried has what failed tried again later each time. Only a command that ran counts: a
// node that is away, or whose steps wait for its mirror, goes on at the next look.
func (s *Service) tried(what string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.failures, what)
		return
	}
	if !errors.Is(err, errCommand) && !errors.Is(err, errRuns) {
		return
	}
	if s.failures == nil {
		s.failures = map[string]failure{}
	}
	n := s.failures[what].n
	s.failures[what] = failure{n + 1, s.now().Add(min(time.Minute<<min(n, 10), maxPause))}
}

// watch calls Changed when a command has ended.
func (s *Service) watch(ctx context.Context, containerID, key string) {
	if s.Changed == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watched[key] {
		return
	}
	if s.watched == nil {
		s.watched = map[string]bool{}
	}
	s.watched[key] = true
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deleteWithin)
		defer cancel()
		for wait := 50 * time.Millisecond; ; wait = min(2*wait, 500*time.Millisecond) {
			time.Sleep(wait)
			if st, err := s.Daemon.State(ctx, containerID, key); err != nil || st.State != target.ExecRunning {
				break
			}
		}
		s.mu.Lock()
		delete(s.watched, key)
		s.mu.Unlock()
		s.Changed()
	}()
}

// command runs script in a standing container and answers its output. The same key again
// joins the one that runs. Its end is read once: then it is forgotten, and the key starts
// a new one.
func (s *Service) command(ctx context.Context, containerID, key, script string, env map[string]string, within time.Duration) (string, error) {
	deadline := time.Now().Add(within)
	st, err := s.Daemon.Run(ctx, containerID, target.Exec{ID: key, Script: script, Env: env, Workdir: "/"})
	if err != nil {
		return "", err
	}
	for wait := 10 * time.Millisecond; st.State == target.ExecRunning; wait = min(2*wait, time.Second) {
		left := time.Until(deadline)
		if left <= 0 {
			if within <= answerWithin {
				s.watch(ctx, containerID, key)
			}
			return "", errRuns
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(min(wait, left)):
		}
		if st, err = s.Daemon.State(ctx, containerID, key); err != nil {
			return "", err
		}
	}
	var out strings.Builder
	for after := ""; ; {
		page, err := s.Daemon.Log(ctx, containerID, key, after)
		if err != nil {
			// With its log lost it says nothing: each script can run again.
			s.Daemon.ForgetCommand(ctx, containerID, key)
			return "", err
		}
		out.WriteString(page.Text)
		if page.Next == "" || out.Len() > maxText {
			break
		}
		after = page.Next
	}
	s.Daemon.ForgetCommand(ctx, containerID, key)
	if st.State != target.ExecExited || st.ExitCode == nil || *st.ExitCode != 0 {
		code := "none"
		if st.ExitCode != nil {
			code = fmt.Sprint(*st.ExitCode)
		}
		text := strings.TrimSpace(out.String())
		return "", fmt.Errorf("%w %s ended %s with exit code %s: %s", errCommand, key, st.State, code, clip(text[max(0, len(text)-500):]))
	}
	return out.String(), nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// clip is text as a column of 2000 characters takes it.
func clip(text string) string {
	text = strings.ToValidUTF8(strings.ReplaceAll(text, "\x00", ""), "?")
	if r := []rune(text); len(r) > 1900 {
		return string(r[:1900]) + "…"
	}
	return text
}
