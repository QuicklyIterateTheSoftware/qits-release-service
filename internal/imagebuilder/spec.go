package imagebuilder

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
)

const (
	// Consumer and Reference are how a builder shows in `qits nodes containers list`.
	PlatformProject = "qits"
	Consumer        = "qits-release"
	Reference       = "shared image builder"
	// User runs everything in a builder: the build user of the tools image, by
	// number. nodes-control refuses imageBuilds for user 0.
	User = "1001"
	// Port is where a builder listens on its network.
	Port = "1234"
	// StoreName is the legacy Docker volume name (kept for dropStore cleanup of pre-migration builders).
	// StoreDir and StorePath are the builder's managed cache directory under /srv/qits/qits-release.
	StoreName, StoreDir, StorePath = "store", "image-builder-store", "/workspace"
	// SocketDir and SocketPath are the managed cache directory in which a builder also makes
	// its socket, for containers of other networks (qits-5342, qits-5999).
	SocketDir, SocketPath = "image-builder-socket", "/builder"
	// Local is the builder's address in its own container.
	Local = "unix:///tmp/qits-buildkit/buildkitd.sock"
	// Shared is its address in a container that mounts SocketDir (socket.go).
	Shared = "unix://" + SocketPath + "/buildkitd.sock"
)

// The variables of Script.
const (
	envTables = "QITS_BUILDER_REGISTRIES"
	envListen = "QITS_BUILDER_LISTEN"
	envStore  = "QITS_BUILDER_STORE"
	envSocket = "QITS_BUILDER_SOCKET"
)

// Script is what the container runs, as User: buildkitd in its user namespace, and
// beside it the step daemon, through which this service looks into the store and
// cleans it. The container ends when buildkitd does, and Docker starts it again; the
// step daemon alone is started again here.
//
// buildkitd is not a child of the step daemon: the node's agent takes what runs
// below that for a step, and would wait for it before it replaces the mirror. Its
// processes get neither the token nor the door of the step daemon.
//
// buildkitd listens on the network with TLS alone, for clients with a certificate of its
// own authority (keys.go): the RUN steps of all builds are on that network. Its own socket
// has no TLS (BuildKit's cmd/buildkitd, getListener), and is inside the container, where no
// RUN step sees its file. The one in SocketVolume leads to the port with TLS (socket.go).
//
// A Dockerfile may name another frontend image only from docker/dockerfile: any other
// could use the cache mounts of other projects, as the name space of a build's cache
// mounts is a wish that the frontend carries out. No frontend image can run in this
// container today (checkout.OwnBuildScript); the rule is there for when one can.
//
// BuildKit's own clean-up is off (gc): it deletes by size and age. As many steps run
// at once as the node has processors, over all builds.
const Script = `set -u
export HOME=/tmp/home XDG_RUNTIME_DIR=/tmp/qits-buildkit DOCKER_CONFIG=/tmp/home
rm -rf /tmp/qits-buildkit
mkdir -p "$HOME" "$XDG_RUNTIME_DIR" "$QITS_BUILDER_STORE" || exit 1
echo '{}' > "$HOME/config.json"
dns=$(sed -n 's/^nameserver \([0-9.]*\)$/"\1"/p' /etc/resolv.conf | paste -sd,)
{
  printf '[frontend."gateway.v0"]\n  allowedRepositories = ["docker/dockerfile"]\n'
  printf '[worker.oci]\n  networkMode = "host"\n  gc = false\n  max-parallelism = %s\n[dns]\n  nameservers = [%s]\n' "$(nproc)" "$dns"
  printf '%s' "$QITS_BUILDER_REGISTRIES"
} > "$XDG_RUNTIME_DIR/buildkitd.toml"
listen=(--addr "$BUILDKIT_HOST")
if [ -n "${QITS_BUILDER_LISTEN:-}" ]; then
  tls="$XDG_RUNTIME_DIR/tls"
  (umask 077; mkdir "$tls"
  printf '%s' "${QITS_BUILDER_TLS_CA:-}" | base64 -d > "$tls/ca.pem"
  printf '%s' "${QITS_BUILDER_TLS_CERT:-}" | base64 -d > "$tls/cert.pem"
  printf '%s' "${QITS_BUILDER_TLS_PRIVATE_KEY:-}" | base64 -d > "$tls/key.pem")
  if [ ! -s "$tls/ca.pem" ] || [ ! -s "$tls/cert.pem" ] || [ ! -s "$tls/key.pem" ]; then
    echo 'qits-release: without its keys the builder would let everybody in'; exit 1
  fi
  listen+=(--addr "$QITS_BUILDER_LISTEN" --tlscacert "$tls/ca.pem" --tlscert "$tls/cert.pem" --tlskey "$tls/key.pem")
fi
unset QITS_BUILDER_TLS_CA QITS_BUILDER_TLS_CERT QITS_BUILDER_TLS_PRIVATE_KEY
env -u ` + daemonproto.EnvToken + ` -u ` + daemonproto.EnvURL + ` rootlesskit --state-dir="$XDG_RUNTIME_DIR/rk" --net=host --copy-up=/etc --copy-up=/run \
  buildkitd --config "$XDG_RUNTIME_DIR/buildkitd.toml" --root "$QITS_BUILDER_STORE" "${listen[@]}" &
buildkit=$!
trap 'kill "$buildkit" 2>/dev/null' TERM INT
( trap 'kill "$steps" 2>/dev/null; exit' TERM; while :; do /usr/local/bin/qits-release-service ` + daemonproto.Command + ` & steps=$!; wait "$steps"; sleep 2; done ) &
daemon=$!
socket=''
if [ -n "${QITS_BUILDER_SOCKET:-}" ] && ! grep -qa ` + SocketCommand + ` /usr/local/bin/qits-release-service; then
  # A command that it does not know would start the service itself.
  echo 'qits-release: the binary of this tools image makes no socket; containers of nodes-control build in their own builder'
elif [ -n "${QITS_BUILDER_SOCKET:-}" ]; then
  ( trap 'kill "$relay" 2>/dev/null; exit' TERM; while :; do env -u ` + daemonproto.EnvToken + ` -u ` + daemonproto.EnvURL + ` /usr/local/bin/qits-release-service ` + SocketCommand + ` & relay=$!; wait "$relay"; sleep 2; done ) &
  socket=$!
fi
while kill -0 "$buildkit" 2>/dev/null; do wait "$buildkit"; done
kill "$daemon" $socket 2>/dev/null
echo 'qits-release: buildkitd ended'
exit 1
`

// Spec is what a builder is made from.
type Spec struct {
	Node     string
	MemoryMB int
	// Image is the tools image by its digest: it has rootless BuildKit and the step
	// daemon.
	Image string
	// Registry is the platform's registry host, Cache the address of the image cache
	// of the node's mirror; "" without one.
	Registry, Cache string
	// Network is a Docker network of the node on which the builder also listens at
	// Port; "" for the default one, where nothing reaches it.
	Network string
	// Socket has the builder make a socket in SocketVolume too. Only with an image that
	// has SocketPath and gives it to User: Docker gives a new volume the owner of that
	// directory, and without it root's (qits-5342). Its binary has to know SocketCommand:
	// without that there is no socket, and builds of such containers use their own builder.
	Socket bool
	// Env and Secrets are the step daemon's, and Secrets the builder's keys (keyEnv) too.
	Env, Secrets map[string]string
}

// Request is the container of s. It is permanent: it has no `job`, so its whole
// memory counts for this service on the node for as long as it is there.
func (s Spec) Request() nodescontrol.Request {
	env := map[string]string{"BUILDKIT_HOST": Local, envStore: StorePath + "/store", envTables: RegistryTables(s.Registry, s.Cache)}
	for k, v := range s.Env {
		env[k] = v
	}
	r := nodescontrol.Request{
		Consumer: Consumer, Project: PlatformProject, Component: Consumer, Reference: Reference, MemoryMB: s.MemoryMB, Node: s.Node, Image: s.Image,
		Entrypoint: []string{"/bin/bash", "-c"}, Command: []string{Script}, User: User,
		Environment: env, Secrets: s.Secrets, Network: s.Network,
		Restart: &nodescontrol.Restart{Policy: "unless-stopped"}, Init: true, StopTimeoutSeconds: 30,
		DropCapabilities: true, ImageBuilds: true, ProcessSandbox: true,
		Directories: []nodescontrol.Directory{{Name: StoreDir, Path: StorePath, Cache: true}},
	}
	if s.Network != "" {
		env[envListen] = "tcp://0.0.0.0:" + Port
	}
	if s.Socket {
		r.Directories = append(r.Directories, nodescontrol.Directory{Name: SocketDir, Path: SocketPath, Cache: true})
		env[envSocket] = "1"
		if s.Network == "" {
			env[envListen] = "tcp://127.0.0.1:" + Port
		}
	}
	return r
}

// HasSocketMount reports whether r mounts the shared image builder socket directory.
func HasSocketMount(r nodescontrol.Request) bool {
	return slices.ContainsFunc(r.Directories, func(d nodescontrol.Directory) bool { return d.Path == SocketPath })
}

// hash names a request without what changes nothing in the container: its memory,
// which has a call of its own, and the login for the pull.
func hash(r nodescontrol.Request) string {
	r.MemoryMB, r.RegistryLogin = 0, nil
	b, _ := json.Marshal(r)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// mirrored are the registries whose images the platform's registry has under a path
// of its own, as qits-system tells its runners.
var mirrored = []struct{ host, path string }{
	{"docker.io", "hub"}, {"quay.io", "quay"}, {"registry.access.redhat.com", "redhat"},
}

var hostRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}(:[0-9]{1,5})?$`)

// RegistryTables are the registry tables of a buildkitd.toml: the image cache of the
// node's mirror first, then the platform's registry; without a cache the registry
// alone. A request's own builder reads the same ones, in base64, from
// checkout.RegistryConfigEnv: the runner sets that for a lease, and who requests the
// container has to after qits-5342.
func RegistryTables(registry, cache string) string {
	cache = strings.TrimSuffix(strings.TrimPrefix(cache, "http://"), "/")
	if !hostRule.MatchString(cache) {
		cache = ""
	}
	var b strings.Builder
	table := func(host string, mirrors ...string) {
		b.WriteString(`[registry."` + host + "\"]\n  mirrors = [\"" + strings.Join(mirrors, `", "`) + "\"]\n")
	}
	for _, m := range mirrored {
		if cache != "" {
			table(m.host, cache+"/r/"+m.path, registry+"/"+m.path)
		} else {
			table(m.host, registry+"/"+m.path)
		}
	}
	if cache != "" {
		table(registry, cache+"/r")
		b.WriteString(`[registry."` + cache + "\"]\n  http = true\n")
	}
	return b.String()
}

// LeaseNetwork is a network of the runner of qits-system, which joined leases to it for a
// build. Nothing uses it any more: it is in the request until the next change of it, as
// every change exchanges each builder once (qits-6002).
func LeaseNetwork(nodeID string) string {
	id := strings.ReplaceAll(nodeID, "-", "")
	return "qits-system-runner-shared-" + id[:min(len(id), 8)]
}
