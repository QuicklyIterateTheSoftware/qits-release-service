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
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/stepdaemon"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/target/daemontarget"
)

const (
	// Consumer is how the containers show in `qits nodes containers list`.
	Consumer = "qits-release"
	// Root is where a node has the directories of the requests, one for each work key.
	Root = nodehome.Root
	// WorkRoot is where a container has them: the preparer all, a request's its own.
	WorkRoot = "/work"
	// User is the build user of the tools image, by number.
	User = "1001"

	goCachePath = "/caches/go"
	goTmpPath   = "/go-tmp"
	// goTmpMB bounds it; the largest build measured used 0.85 GB (qits-5474).
	goTmpMB = 2048
	// statusPath is where the step daemon reads that steps wait for the mirror (qits-5518).
	statusPath = "/run/qits-node-mirror"
	// shmMB is for the browsers of tests, which stand still with Docker's 64 MB (qits-5317).
	shmMB = 1024
	// swapMB is a fixed number here. A lease has as much swap as memory, which changes
	// with each step.
	swapMB = 4096
	// preparerMB is what a preparer begins with; its commands have more (internal/nodehome).
	preparerMB = 512
	keeperMB   = 128

	kvm       = "kvm"
	kvmDevice = "/dev/kvm"
)

// The commands of the containers, as qits-system's runner has them. Without bash a step
// daemon would not run either.
const (
	requestCommand = "cd " + dsl.VolumeRoot + " || exit\nexec 2>&1\nexec bash -c \"$" + daemontarget.StepEnv + "\"\n"
	workCommand    = "cd " + WorkRoot + " || exit\nexec 2>&1\nexec bash -c \"$" + daemontarget.StepEnv + "\"\n"
)

var workKeyRule = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)

// Directory is a request's directory on its node.
func Directory(workKey string) string { return Root + "/" + workKey }

func short(nodeID string) string { return nodeID[:min(len(nodeID), 8)] }

// goCacheVolume is the runner's, so a node keeps its cache when releases move over.
func goCacheVolume(nodeID string) string { return "qits-system-runner-go-" + short(nodeID) }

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
		if !m.Serves || r == nil || r.Addresses == nil || r.Addresses.Git == "" || r.Addresses.Packages == "" || r.StatusVolume == "" || r.Directory == "" {
			break
		}
		return *r, nil
	}
	return nodescontrol.ReportedMirror{}, &NotReady{Why: "the mirror of the node does not serve now"}
}

// mirrors is asked for at every pass and for every node, so an answer counts for a while.
func (s *Service) mirrors(ctx context.Context) ([]nodescontrol.Mirror, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.mirrorsAt.IsZero() && s.now().Sub(s.mirrorsAt) < 10*time.Second {
		return s.mirrorsNow, nil
	}
	c, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	all, err := s.Containers.Mirrors(c)
	if err != nil {
		if !s.mirrorsAt.IsZero() && s.now().Sub(s.mirrorsAt) < time.Minute {
			return s.mirrorsNow, nil
		}
		return nil, err
	}
	s.mirrorsNow, s.mirrorsAt = all, s.now()
	return all, nil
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
	for _, k := range []string{"QITS_NODE_GOPROXY", "QITS_NODE_GIT_URL", "QITS_NODE_GIT_OBJECTS", "QITS_NODE_GIT_MIRROR", dsl.NodeGoCacheEnv, checkout.RegistryConfigEnv} {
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
	out["QITS_NODE_GIT_URL"] = m.Addresses.Git
	out[dsl.NodeGoCacheEnv] = goCachePath
	return out
}

// shared are the volumes that every release container of a node mounts.
func shared(nodeID string, m nodescontrol.ReportedMirror) []nodescontrol.Mount {
	return []nodescontrol.Mount{
		{Name: goCacheVolume(nodeID), Path: goCachePath},
		{Name: m.StatusVolume, Path: statusPath, ReadOnly: true},
	}
}

// objects is where the node has the objects of a repository; "" for names that are no
// path.
func objects(m nodescontrol.ReportedMirror, projectID, repository string) string {
	for _, name := range []string{projectID, repository} {
		if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, "/\\") {
			return ""
		}
	}
	return m.Directory + "/" + projectID + "/" + repository + ".git/objects"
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
	return RequestOf(a, m, s.Registry, d.GitObjects, d.Socket)
}

// RequestOf is Request from what is known of the node: its mirror, and whether that has
// the objects of the repository and the node's image builder a socket.
func RequestOf(a Ask, m nodescontrol.ReportedMirror, registry string, gitObjects, socket bool) (nodescontrol.Request, error) {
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
	env["QITS_GO_TMP"] = goTmpPath
	env[daemonproto.EnvTargetID] = a.NodeID
	if a.ContainerID != "" {
		env[daemonproto.EnvLeaseID] = a.ContainerID
	}
	work := WorkRoot + "/" + a.WorkKey
	r := nodescontrol.Request{
		Consumer: Consumer, Reference: a.OwnerRef, Image: a.Spec.Image, User: user,
		Entrypoint: []string{"/bin/sh"}, Command: []string{"-c", requestCommand}, Environment: env,
		Init: true, DropCapabilities: true, ImageBuilds: ownBuilder, NoNewPrivileges: !ownBuilder,
		Job: true, SwapMB: swapMB, SharedMemoryMB: shmMB,
		Tmpfs:         []nodescontrol.Tmpfs{{Path: goTmpPath, SizeMB: goTmpMB}},
		SharedVolumes: shared(a.NodeID, m),
		Directories:   []nodescontrol.Directory{{Source: Directory(a.WorkKey), Path: dsl.VolumeRoot}, {Source: Directory(a.WorkKey), Path: work}},
	}
	if a.Spec.GitReadOnly {
		git := Directory(a.WorkKey) + "/git"
		r.Directories = append(r.Directories,
			nodescontrol.Directory{Source: git, Path: dsl.GitDir, ReadOnly: true},
			nodescontrol.Directory{Source: git, Path: work + "/git", ReadOnly: true})
	}
	if from := objects(m, a.Spec.ProjectID, a.Spec.Repository); gitObjects && from != "" {
		at := dsl.NodeGitObjects(a.Spec.ProjectID, a.Spec.Repository)
		r.Directories = append(r.Directories, nodescontrol.Directory{Source: from, Path: at, ReadOnly: true})
		env["QITS_NODE_GIT_OBJECTS"] = at
	}
	if socket {
		r.SharedVolumes = append(r.SharedVolumes, nodescontrol.Mount{Name: imagebuilder.SocketVolume, Path: imagebuilder.SocketPath, ReadOnly: true})
	}
	if slices.Contains(a.Spec.Requires, kvm) {
		r.Devices = []string{kvmDevice} // the agent adds the device's group
	}
	r.Secrets = apart(env)
	return r, nil
}

// PreparerOf is the standing preparer of a node: it has the directories of all
// requests, and the whole git mirror, from which a checkout borrows (qits-3545).
func PreparerOf(nodeID, containerID, image string, registries map[string]string, m nodescontrol.ReportedMirror) nodescontrol.Request {
	env := environment(registries, m)
	env["QITS_NODE_GIT_MIRROR"] = dsl.NodeGitDir
	env[daemonproto.EnvTargetID], env[daemonproto.EnvLeaseID] = nodeID, containerID
	return nodescontrol.Request{
		Consumer: Consumer, Reference: "preparer", Node: nodeID, MemoryMB: preparerMB, SwapMB: swapMB, Image: image, User: User,
		Entrypoint: []string{"/bin/sh"}, Command: []string{"-c", workCommand}, Environment: env,
		Restart: &nodescontrol.Restart{Policy: "unless-stopped"}, Init: true, DropCapabilities: true, NoNewPrivileges: true, Job: true,
		SharedVolumes: shared(nodeID, m),
		Directories:   []nodescontrol.Directory{{Source: Root, Path: WorkRoot}, {Source: m.Directory, Path: dsl.NodeGitDir, ReadOnly: true}},
	}
}

// KeeperOf is the container that makes and deletes the directories. It is root, as
// Docker makes Root for root and a request's own BuildKit leaves files of other users. It
// stays: on ws-proof the end of a short container can take a minute (qits-5028).
func KeeperOf(nodeID, image string) nodescontrol.Request {
	return nodescontrol.Request{
		Consumer: Consumer, Reference: "keeper of the release directories", Node: nodeID, MemoryMB: keeperMB, Image: image, User: "0",
		Entrypoint: []string{"/bin/sh"}, Command: []string{"-c", workCommand}, Environment: map[string]string{},
		Restart: &nodescontrol.Restart{Policy: "unless-stopped"}, Init: true, NoNewPrivileges: true,
		SharedVolumes: []nodescontrol.Mount{{Name: goCacheVolume(nodeID), Path: goCachePath}},
		Directories:   []nodescontrol.Directory{{Source: Root, Path: WorkRoot, Create: true}},
	}
}
