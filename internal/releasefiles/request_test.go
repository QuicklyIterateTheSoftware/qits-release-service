package releasefiles

import (
	"encoding/base64"
	"maps"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
)

// nodeEnvironment is registries as a container of the node has them.
func nodeEnvironment() map[string]string {
	r := "http://172.20.0.1:47380/artifacts/registry/artifacts"
	return map[string]string{"QITS_MAVEN_REPOSITORY_URL": r + "/maven/maven", "QITS_MAVEN_GOOGLE_URL": r + "/maven/google", "QITS_MAVEN_CENTRAL_URL": r + "/maven/central",
		"QITS_NPM_REGISTRY_URL": r + "/npm/npm/", "QITS_NPM_PROXY_URL": r + "/npm/npmjs/", "GOPROXY": r + "/go/go," + r + "/go/golang,off", "GONOSUMDB": "example.test/*",
		"QITS_NODE_GOPROXY": r + "/go/go," + r + "/go/golang,off", "QITS_NODE_GIT_URL": "http://172.20.0.1:47380/git/", "QITS_NODE_GO_CACHE": "/caches/go"}
}

// Every item that qits-system's runner gives a RELEASE lease (its
// internal/leases/slots), as a container of nodes-control gets it. Most would be missed
// only by slowness.
func TestRequestHasWhatALeaseHas(t *testing.T) {
	w := newWorld(t)
	w.exec(`insert into release_node_directory (id, node_id, work_key, created_at, made_at, git_objects) values ('d', $1, 'rel-a-rr-1', now(), now(), true)`, nodeID)
	a := ask()
	a.Spec.Requires = []string{"kvm"}
	// What only the node knows does not come from the caller.
	a.Spec.Env["QITS_NODE_GOPROXY"], a.Spec.Env["QITS_NODE_GIT_OBJECTS"], a.Spec.Env["QITS_NODE_GIT_MIRROR"] = "http://elsewhere", "/elsewhere", "/elsewhere"
	before := maps.Clone(a.Spec.Env)
	r, err := w.s.Request(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(a.Spec.Env, before) {
		t.Error("the caller's environment was changed")
	}
	is := func(what string, ok bool) {
		t.Helper()
		if !ok {
			t.Errorf("%s: %s", what, r)
		}
	}
	is("the image and the user", r.Image == image1 && r.User == "1001")
	is("a job, whose memory is counted by what it uses", r.Job)
	is("init", r.Init)
	is("no restart", r.Restart == nil)
	is("no capabilities, and new privileges only for its own image builder", r.DropCapabilities && r.ImageBuilds && !r.NoNewPrivileges)
	is("swap", r.SwapMB == 4096)
	is("shared memory for browsers", r.SharedMemoryMB == 1024)
	is("a directory in memory for go", slices.Equal(r.Tmpfs, []nodescontrol.Tmpfs{{Path: "/go-tmp", SizeMB: 2048}}))
	is("kvm", slices.Equal(r.Devices, []string{"/dev/kvm"}))
	is("the caller sets the memory, the node and the login", r.MemoryMB == 0 && r.Node == "" && r.RegistryLogin == nil)
	is("how it shows", r.Consumer == "qits-release" && r.Reference == "rel-a-rr-1-c1")
	is("the command", slices.Equal(r.Entrypoint, []string{"/bin/sh"}) && len(r.Command) == 2 && strings.HasPrefix(r.Command[1], "cd /workspace ") && strings.Contains(r.Command[1], `exec bash -c "$QITS_RELEASE_STEP"`))
	wantDirectories := []nodescontrol.Directory{
		{Source: "/srv/qits/qits-release/releases/rel-a-rr-1", Path: "/workspace"},
		{Source: "/srv/qits/qits-release/releases/rel-a-rr-1", Path: "/work/rel-a-rr-1"},
		{Name: "go-cache", Path: "/caches/go", Cache: true},
		{Source: "/srv/qits/qits-mirror/node-git", Path: "/run/qits-node-mirror", ReadOnly: true, Create: true, Cache: true},
		{Source: "/srv/qits/qits-release/releases/rel-a-rr-1/git", Path: "/workspace/git", ReadOnly: true},
		{Source: "/srv/qits/qits-release/releases/rel-a-rr-1/git", Path: "/work/rel-a-rr-1/git", ReadOnly: true},
		{Source: "/srv/qits/mirror/githost/project/repo.git/objects", Path: "/qits-node-git/project/repo.git/objects", ReadOnly: true},
	}
	if !slices.Equal(r.Directories, wantDirectories) {
		t.Errorf("the directories are\n%v, want\n%v", r.Directories, wantDirectories)
	}
	if len(r.Volumes) != 0 || len(r.SharedVolumes) != 0 {
		t.Errorf("the request must use no Docker volumes: volumes=%v shared=%v", r.Volumes, r.SharedVolumes)
	}
	tables, err := base64.StdEncoding.DecodeString(r.Environment["QITS_RELEASE_BUILDKIT_REGISTRY_CONFIG"])
	if err != nil || !strings.Contains(string(tables), `mirrors = ["172.21.0.1:47381/r/hub", "registry.example.test/hub"]`) {
		t.Errorf("its own image builder does not use the node's image cache: %v\n%s", err, tables)
	}
	want := nodeEnvironment()
	maps.Copy(want, map[string]string{"QITS_GO_TMP": "/go-tmp", "QITS_LEASE_ID": "c-1", "QITS_TARGET_ID": nodeID, "QITS_NODE_GIT_OBJECTS": "/qits-node-git/project/repo.git/objects",
		"QITS_RELEASE_STEP": "exec daemon", daemonproto.EnvURL: "wss://door", "QITS_RELEASE_IMAGE_BUILDER": "rootless-buildkit",
		"QITS_RELEASE_NO_RUNNER_BUILDER": "1", "QITS_RELEASE_BUILDKIT_REGISTRY_CONFIG": r.Environment["QITS_RELEASE_BUILDKIT_REGISTRY_CONFIG"]})
	if !maps.Equal(r.Environment, want) {
		t.Errorf("the environment is\n%v, want\n%v", r.Environment, want)
	}
	if !maps.Equal(r.Secrets, map[string]string{daemonproto.EnvToken: secret}) {
		t.Errorf("%d secrets, want the token of the step daemon alone", len(r.Secrets))
	}
}

func TestRequestWithoutWhatIsNotAskedFor(t *testing.T) {
	w := newWorld(t)
	w.exec(`insert into release_node_directory (id, node_id, work_key, created_at, made_at) values ('d', $1, 'rel-a-rr-1', now(), now())`, nodeID)
	a := ask()
	delete(a.Spec.Env, "QITS_RELEASE_IMAGE_BUILDER")
	a.ContainerID, a.Spec.GitReadOnly, a.Spec.User = "", false, "build"
	r, err := w.s.Request(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	if r.ImageBuilds || !r.NoNewPrivileges || len(r.Devices) != 0 || len(r.Directories) != 4 || len(r.Volumes) != 0 || len(r.SharedVolumes) != 0 || r.User != "1001" {
		t.Errorf("the request is %s", r)
	}
	for _, k := range []string{"QITS_LEASE_ID", "QITS_NODE_GIT_OBJECTS", "QITS_RELEASE_BUILDKIT_REGISTRY_CONFIG"} {
		if v, has := r.Environment[k]; has {
			t.Errorf("%s is set to %q", k, v)
		}
	}
	a.Spec.Requires = []string{"gpu"}
	if _, err := w.s.Request(t.Context(), a); err == nil {
		t.Error("a capability that nobody knows was taken")
	}
	a.WorkKey = "../x"
	if _, err := w.s.Request(t.Context(), a); err == nil {
		t.Error("a path was taken for a work key")
	}
	if err := w.s.Prepare(t.Context(), a); err == nil {
		t.Error("a path was made")
	}
}

func TestObjectsOfNamesThatAreNoPath(t *testing.T) {
	m := *mirror().Reported
	for _, c := range [][2]string{{"", "r"}, {"p", ""}, {"..", "r"}, {"p", "../r"}, {"p/q", "r"}, {".hidden", "r"}} {
		if at := objects(m, c[0], c[1]); at != "" {
			t.Errorf("%v is %s", c, at)
		}
	}
}
