package releasefiles

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-integrations-golib/workspacefill"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/room"
	"qits.wohlben.eu/qits-release-service/internal/stepdaemon"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target/daemontarget"
)

const (
	// Consumer is how the containers show in `qits nodes containers list`.
	Consumer        = "qits-release"
	platformProject = "qits"
	// Root is where a node has the directories of the requests, one for each work key.
	Root        = nodehome.Root
	releasesDir = "releases"
	// legacyReleasesPath is where the keeper mounts the pre-cutover releases directory
	// during Stage 2 so sweepScript drains old request directories (qits-5405).
	legacyReleasesPath = "/legacy-releases"
	// WorkRoot is where a container has them: the preparer all, a request's its own.
	WorkRoot = "/work"
	// User is the build user of the tools image, by number.
	User = "1001"

	goCacheDir  = "go-cache"
	goCachePath = "/caches/go"
	goTmpPath   = "/go-tmp"
	// mirrorStatusDir and statusPath are where the step daemon reads that steps wait for the mirror (qits-5518, qits-5999).
	mirrorStatusDir = "/srv/qits/qits-mirror/node-git"
	statusPath      = "/run/qits-node-mirror"
	// shmMB is for the browsers of tests, which stand still with Docker's 64 MB (qits-5317).
	shmMB = 1024
	// swapMB is the least swap of a container. A lease has as much swap as memory, which
	// changes with each step; at nodes-control the swap stays as it was asked for. So a
	// request's container has as much as the largest step of its repository, if that is
	// more: no step that fits a lease is ended here.
	swapMB = 4096
	// preparerMB is what a preparer begins with; its commands have more (internal/nodehome).
	preparerMB = 512
	keeperMB   = nodehome.KeeperMB

	kvm       = "kvm"
	kvmDevice = "/dev/kvm"
)

// The commands of the containers, as qits-system's runner has them. Without bash a step
// daemon would not run either.
const (
	requestCommand = "cd " + dsl.VolumeRoot + " || exit\nexec 2>&1\nexec bash -c \"$" + daemontarget.StepEnv + "\"\n"
	workCommand    = "cd " + WorkRoot + " || exit\nexec 2>&1\nexec bash -c \"$" + daemontarget.StepEnv + "\"\n"
	// keeperCommand creates workspacefill.Releases (0755 root:root with CACHEDIR.TAG) inside
	// workspacefill.Root so preparers (running as User) can traverse it, ensures go-cache is
	// owned by the build user even when the root keeper creates it first, and runs the step
	// daemon from workspacefill.Releases (qits-5405, qits-6048).
	keeperCommand = "mkdir -p " + workspacefill.Releases + "\n" +
		"chown 0:0 " + workspacefill.Releases + " 2>/dev/null || true\n" +
		"chmod 0755 " + workspacefill.Releases + " 2>/dev/null || true\n" +
		"if [ ! -e " + workspacefill.Releases + "/CACHEDIR.TAG ]; then printf 'Signature: 8a477f597d28d172789f06886806bc55\\n# This directory holds release request stores and caches recreated from the git mirror.\\n' > " + workspacefill.Releases + "/CACHEDIR.TAG; fi\n" +
		"chown " + User + ":" + User + " " + goCachePath + " 2>/dev/null || true\n" +
		"cd " + workspacefill.Releases + " || exit\nexec 2>&1\nexec bash -c \"$" + daemontarget.StepEnv + "\"\n"
)

var workKeyRule = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)

// Directory is a request's directory on its node.
func Directory(workKey string) string { return Root + "/" + workKey }

// mirrorOf is the node's mirror when it serves, else why it does not.
func (s *Service) mirrorOf(ctx context.Context, nodeID string) (nodescontrol.ReportedMirror, error) {
	all, err := s.mirrors(ctx)
	if err != nil {
		return nodescontrol.ReportedMirror{}, &NotReady{Why: "nodes-control does not say whether the node's mirror serves: " + err.Error()}
	}
	for _, m := range all {
		if m.Node.ID != nodeID {
			continue
		}
		r := m.Reported
		if r != nil && r.Manager != nodescontrol.ManagerAgent {
			// It would replace the mirror under running steps: it waits for its leases alone.
			return nodescontrol.ReportedMirror{}, &NotReady{Why: "the mirror of the node is run by " + managed(r.Manager) +
				", which does not wait for containers of nodes-control; hand it to the node's agent first (qits nodes mirrors switch)"}
		}
		if !m.Serves || r == nil || r.Addresses == nil || r.Addresses.Packages == "" || r.StatusVolume == "" || r.Directory == "" {
			break
		}
		return *r, nil
	}
	return nodescontrol.ReportedMirror{}, &NotReady{Why: "the mirror of the node does not serve now"}
}

// The ages of an answer about the mirrors: until mirrorsFresh nobody is asked again, nor
// after a question that failed, and until mirrorsOld it counts when there is no newer one.
const (
	mirrorsFresh = 10 * time.Second
	mirrorsOld   = time.Minute
	mirrorsAsk   = 5 * time.Second
)

// answers is what nodes-control last said of the mirrors.
type answers struct {
	all      []nodescontrol.Mirror
	at       time.Time // of all
	err      error     // of the last question
	failedAt time.Time
	asking   chan struct{} // closed when the question that is out has ended
	waits    time.Time     // until then its callers wait for it
}

// mirrors is asked for at every pass and for every node. One question is out at a time,
// and all who need it wait for it together, no longer than answerWithin after its start:
// a nodes-control that does not answer holds up nobody for each node.
func (s *Service) mirrors(ctx context.Context) ([]nodescontrol.Mirror, error) {
	s.mu.Lock()
	m, now := &s.mirror, s.now()
	if !m.at.IsZero() && now.Sub(m.at) < mirrorsFresh {
		defer s.mu.Unlock()
		return m.all, nil
	}
	if m.asking == nil && (m.failedAt.IsZero() || now.Sub(m.failedAt) >= mirrorsFresh) {
		done := make(chan struct{})
		m.asking, m.waits = done, time.Now().Add(answerWithin)
		go s.askMirrors(context.WithoutCancel(ctx), done)
	}
	asking, left := m.asking, time.Until(m.waits)
	s.mu.Unlock()
	if asking != nil && left > 0 {
		select {
		case <-asking:
		case <-time.After(left):
		case <-ctx.Done():
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case !m.at.IsZero() && s.now().Sub(m.at) < mirrorsOld:
		return m.all, nil
	case m.asking != nil:
		return nil, errors.New("it has not answered yet")
	case m.err != nil:
		return nil, m.err
	}
	return m.all, nil
}

func (s *Service) askMirrors(ctx context.Context, done chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, mirrorsAsk)
	defer cancel()
	all, err := s.Containers.Mirrors(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mirror.err = err; err != nil {
		s.mirror.failedAt = s.now()
	} else {
		s.mirror.all, s.mirror.at, s.mirror.failedAt = all, s.now(), time.Time{}
	}
	s.mirror.asking = nil
	close(done)
}

func managed(by string) string {
	switch by {
	case "runner":
		return "the runner of qits-system"
	case "", "none":
		return "nobody"
	}
	return by
}

// statusVolume is where the node's steps are told to wait for the mirror; "" when it has
// no mirror. Unlike mirrorOf it asks for none that serves: directories are deleted without.
func (s *Service) statusVolume(ctx context.Context, nodeID string) (string, error) {
	all, err := s.mirrors(ctx)
	if err != nil {
		return "", &NotReady{Why: "nodes-control does not say which mirror the node has: " + err.Error()}
	}
	for _, m := range all {
		if m.Node.ID == nodeID && m.Reported != nil {
			return m.Reported.StatusVolume, nil
		}
	}
	return "", nil
}

// packages are the artifact variables with the node's mirror as their registry.
func packages(m nodescontrol.ReportedMirror) map[string]string {
	r := strings.TrimSuffix(m.Addresses.Packages, "/")
	return map[string]string{
		"QITS_MAVEN_REPOSITORY_URL": r + "/artifacts/maven/maven",
		"QITS_MAVEN_CENTRAL_URL":    r + "/artifacts/maven/central",
		"QITS_MAVEN_GOOGLE_URL":     r + "/artifacts/maven/google",
		"QITS_NPM_REGISTRY_URL":     r + "/artifacts/npm/npm/",
		"QITS_NPM_PROXY_URL":        r + "/artifacts/npm/npmjs/",
		"GOPROXY":                   r + "/artifacts/go/go," + r + "/artifacts/go/golang,off",
	}
}

// environment is env as a container on the node has it: the registries are the node's
// mirror, and what only the node knows is not taken from env.
func environment(env map[string]string, m nodescontrol.ReportedMirror) map[string]string {
	out := maps.Clone(env)
	if out == nil {
		out = map[string]string{}
	}
	for _, k := range []string{"QITS_NODE_GOPROXY", "QITS_NODE_GIT_OBJECTS", "QITS_NODE_GIT_MIRROR", dsl.NodeGoCacheEnv, checkout.RegistryConfigEnv} {
		delete(out, k)
	}
	for k, v := range packages(m) {
		if _, has := out[k]; has {
			out[k] = v
		}
	}
	if v, has := out["GOPROXY"]; has {
		out["QITS_NODE_GOPROXY"] = v // go-origins.sh lets plain http in only for this one
	}
	out[dsl.NodeGoCacheEnv] = goCachePath
	return out
}

// sharedDirectories are the node directories that every release container of a node mounts.
func sharedDirectories() []nodescontrol.Directory {
	return []nodescontrol.Directory{
		{Name: goCacheDir, Path: goCachePath, Cache: true},
		{Source: mirrorStatusDir, Path: statusPath, ReadOnly: true, Create: true, Cache: true},
	}
}

// apart takes the secrets out of env: nodes-control stores and shows an environment.
func apart(env map[string]string) (secrets map[string]string) {
	secrets = map[string]string{}
	for k, v := range env {
		if k == daemonproto.EnvToken || stepdaemon.IsSecret(k) {
			secrets[k] = v
			delete(env, k)
		}
	}
	return secrets
}

// Request is the container of a release request, but for its node, its memory and the
// login for the pull. It gives what a RELEASE lease of qits-system's runner has
// (internal/leases/slots there). It only reads: what depends on the node's files was
// looked at by Prepare.
func (s *Service) Request(ctx context.Context, a Ask) (nodescontrol.Request, error) {
	if !workKeyRule.MatchString(a.WorkKey) {
		return nodescontrol.Request{}, fmt.Errorf("%q is no work key", a.WorkKey)
	}
	d, err := s.q().GetNodeDirectory(ctx, store.GetNodeDirectoryParams{NodeID: a.NodeID, WorkKey: a.WorkKey})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && d.MadeAt == nil {
		return nodescontrol.Request{}, &NotReady{Why: "the directory of the request is not made yet"}
	}
	if err != nil {
		return nodescontrol.Request{}, err
	}
	m, err := s.mirrorOf(ctx, a.NodeID)
	if err != nil {
		return nodescontrol.Request{}, err
	}
	largest, err := s.q().LargestStepMemory(ctx, a.WorkKey)
	if err != nil {
		return nodescontrol.Request{}, err
	}
	return RequestOf(a, m, s.Registry, d.Socket, int(largest))
}

// RequestOf is Request from what is known of the node: its mirror, and whether the
// node's image builder has a socket. largestMB is the most memory that a step of the
// repository asked for lately.
func RequestOf(a Ask, m nodescontrol.ReportedMirror, registry string, socket bool, largestMB int) (nodescontrol.Request, error) {
	for _, c := range a.Spec.Requires {
		if c != kvm {
			return nodescontrol.Request{}, fmt.Errorf("the capability %s is not known", c)
		}
	}
	user := a.Spec.User
	if user == "" || user == dsl.DefaultUser {
		user = User
	}
	env := environment(a.Spec.Env, m)
	ownBuilder := env[checkout.ImageBuilderEnv] == checkout.ImageBuilderRootless
	if ownBuilder {
		env[checkout.RegistryConfigEnv] = base64.StdEncoding.EncodeToString([]byte(imagebuilder.RegistryTables(registry, m.Addresses.Images)))
	}
	// qits-system takes no image build of a request that is not on one of its nodes.
	env[checkout.NoRunnerBuilderEnv] = "1"
	env["QITS_GO_TMP"] = goTmpPath
	env[daemonproto.EnvTargetID] = a.NodeID
	if a.ContainerID != "" {
		env[daemonproto.EnvLeaseID] = a.ContainerID
	}
	work := WorkRoot + "/" + a.WorkKey
	r := nodescontrol.Request{
		Consumer: Consumer, Project: platformProject, Component: Consumer, Reference: a.OwnerRef, Image: a.Spec.Image, User: user,
		Entrypoint: []string{"/bin/sh"}, Command: []string{"-c", requestCommand}, Environment: env,
		Init: true, DropCapabilities: true, ImageBuilds: ownBuilder, NoNewPrivileges: !ownBuilder,
		Job: true, SwapMB: max(swapMB, largestMB), SharedMemoryMB: shmMB,
		Tmpfs: []nodescontrol.Tmpfs{{Path: goTmpPath, SizeMB: room.BeginMB}},
		Directories: append([]nodescontrol.Directory{
			{Source: Directory(a.WorkKey), Path: dsl.VolumeRoot},
			{Source: Directory(a.WorkKey), Path: work},
		}, sharedDirectories()...),
	}
	if a.Spec.GitReadOnly {
		git := Directory(a.WorkKey) + "/git"
		r.Directories = append(r.Directories,
			nodescontrol.Directory{Source: git, Path: dsl.GitDir, ReadOnly: true},
			nodescontrol.Directory{Source: git, Path: work + "/git", ReadOnly: true})
	}
	if socket {
		r.Directories = append(r.Directories, nodescontrol.Directory{Name: imagebuilder.SocketDir, Path: imagebuilder.SocketPath, ReadOnly: true, Cache: true})
	}
	if slices.Contains(a.Spec.Requires, kvm) {
		r.Devices = []string{kvmDevice} // the agent adds the device's group
	}
	r.Secrets = apart(env)
	return r, nil
}

// PreparerOf is the standing preparer of a node: it has the directories of all
// requests, and the whole git mirror, from which checkouts and submodules fetch
// (qits-5405, qits-6037).
func PreparerOf(nodeID, containerID, image string, registries map[string]string, m nodescontrol.ReportedMirror) nodescontrol.Request {
	env := environment(registries, m)
	env["QITS_NODE_GIT_MIRROR"] = dsl.NodeGitDir
	env[daemonproto.EnvTargetID], env[daemonproto.EnvLeaseID] = nodeID, containerID
	return nodescontrol.Request{
		Consumer: Consumer, Project: platformProject, Component: Consumer, Reference: "preparer", Node: nodeID, MemoryMB: preparerMB, SwapMB: swapMB, Image: image, User: User,
		Entrypoint: []string{"/bin/sh"}, Command: []string{"-c", workCommand}, Environment: env,
		Restart: &nodescontrol.Restart{Policy: "unless-stopped"}, Init: true, DropCapabilities: true, NoNewPrivileges: true, Job: true,
		Directories: append([]nodescontrol.Directory{
			{Source: Root, Path: WorkRoot},
			{Source: m.Directory, Path: dsl.NodeGitDir, ReadOnly: true},
		}, sharedDirectories()...),
	}
}

// KeeperOf is the container that makes and deletes the directories. It is root, as
// nodes-agent makes workspacefill.Root for root and a request's own BuildKit leaves files
// of other users. It mounts workspacefill.Root as a single bind mount so git clone --local
// hardlinks from mirror/githost into releases without EXDEV (qits-5405). It stays: on
// ws-proof the end of a short container can take a minute (qits-5028). With the mirror
// status directory it starts no deletion while steps wait for the node's mirror.
func KeeperOf(nodeID, image, statusVolume string) nodescontrol.Request {
	r := nodescontrol.Request{
		Consumer: Consumer, Project: platformProject, Component: Consumer, Reference: "keeper of the release directories", Node: nodeID, MemoryMB: keeperMB, SwapMB: keeperMB, Image: image, User: "0",
		Entrypoint: []string{"/bin/sh"}, Command: []string{"-c", keeperCommand}, Environment: map[string]string{},
		Restart: &nodescontrol.Restart{Policy: "unless-stopped"}, Init: true, NoNewPrivileges: true,
		Directories: []nodescontrol.Directory{
			{Source: workspacefill.Root, Path: workspacefill.Root},
			{Name: goCacheDir, Path: goCachePath, Cache: true},
			{Name: releasesDir, Path: legacyReleasesPath, Cache: true},
		},
	}
	if statusVolume != "" {
		r.Directories = append(r.Directories, nodescontrol.Directory{Source: mirrorStatusDir, Path: statusPath, ReadOnly: true, Create: true, Cache: true})
	}
	return r
}
