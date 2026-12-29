package imagebuilder_test

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
)

// The start script with programs that write down how they were called: buildkitd gets
// neither the token nor the door, the step daemon is started again when it ends, and
// the container ends with buildkitd.
func TestTheScriptRuns(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	for name, body := range map[string]string{
		"rootlesskit": `while [ "${1#--}" != "$1" ]; do shift; done; exec "$@"`,
		"buildkitd":   `echo "$*" > "$OUT/args"; env > "$OUT/env"; exec sleep 300`,
		"steps":       `if [ "$1" = builder-socket ]; then env > "$OUT/socketenv"; echo x >> "$OUT/socket"; [ "$(wc -l < "$OUT/socket")" -lt 2 ] || exec sleep 300; exit; fi; env > "$OUT/stepsenv"; echo "$1 $QITS_RELEASE_DAEMON_TOKEN" >> "$OUT/steps"; [ "$(wc -l < "$OUT/steps")" -lt 2 ] || exec sleep 300`,
	} {
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := imagebuilder.Spec{Registry: "registry.x", Network: "net", Socket: true, Env: map[string]string{"QITS_RELEASE_DAEMON_URL": "wss://door"},
		Secrets: map[string]string{"QITS_RELEASE_DAEMON_TOKEN": "s3cret-token", "QITS_BUILDER_TLS_CA": base64.StdEncoding.EncodeToString([]byte("the ca")),
			"QITS_BUILDER_TLS_CERT": base64.StdEncoding.EncodeToString([]byte("the cert")), "QITS_BUILDER_TLS_PRIVATE_KEY": base64.StdEncoding.EncodeToString([]byte("the key"))}}.Request()
	script := strings.NewReplacer("/tmp/", dir+"/", "/usr/local/bin/qits-release-service", filepath.Join(bin, "steps")).Replace(r.Command[0])
	cmd := exec.Command(r.Entrypoint[0], r.Entrypoint[1], script)
	cmd.Env = []string{"PATH=" + bin + ":" + os.Getenv("PATH"), "OUT=" + dir}
	for _, set := range []map[string]string{r.Environment, r.Secrets} {
		for k, v := range set {
			cmd.Env = append(cmd.Env, k+"="+strings.NewReplacer("/workspace", dir, "/tmp/", dir+"/").Replace(v))
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-done })
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }
	until := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(time.Minute); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("it never came: %s; args %q, steps %q", what, read("args"), read("steps"))
			}
		}
	}
	until("a second step daemon beside buildkitd", func() bool {
		return strings.Count(read("steps"), "\n") == 2 && strings.Contains(read("env"), "BUILDKIT_HOST=")
	})
	if want := "step-daemon s3cret-token\n"; !strings.HasSuffix(read("steps"), " s3cret-token\n") {
		t.Errorf("the step daemon got %q, want something as %q", read("steps"), want)
	}
	if env := read("env"); strings.Contains(env, "s3cret") || strings.Contains(env, "wss://door") {
		t.Error("buildkitd has the token or the door of the step daemon")
	}
	if strings.Contains(read("env")+read("stepsenv"), "QITS_BUILDER_TLS") {
		t.Error("the keys are in the environment of buildkitd or of the step daemon")
	}
	for name, want := range map[string]string{"ca": "the ca", "cert": "the cert", "key": "the key"} {
		file := "qits-buildkit/tls/" + name + ".pem"
		if fi, err := os.Stat(filepath.Join(dir, file)); err != nil || fi.Mode().Perm() != 0o600 || read(file) != want {
			t.Errorf("%s: %v %q %v", file, fi, read(file), err)
		}
	}
	until("a second socket after the first one ended", func() bool { return strings.Count(read("socket"), "\n") == 2 && read("socketenv") != "" })
	if env := read("socketenv"); strings.Contains(env, "s3cret") || strings.Contains(env, "QITS_BUILDER_TLS") || !strings.Contains(env, "QITS_BUILDER_LISTEN=tcp://0.0.0.0:1234") {
		t.Error("the socket has the token or the keys, or does not know the port")
	}
	args := read("args")
	if strings.Contains(args, "/builder/") {
		t.Errorf("buildkitd was started with %q: its own socket is open to all who see the volume", args)
	}
	for _, want := range []string{"--root " + dir + "/store ", "--addr unix://" + dir + "/qits-buildkit/buildkitd.sock", "--addr tcp://0.0.0.0:1234 --tlscacert " + dir + "/qits-buildkit/tls/ca.pem --tlscert " +
		dir + "/qits-buildkit/tls/cert.pem --tlskey " + dir + "/qits-buildkit/tls/key.pem"} {
		if !strings.Contains(args, want) {
			t.Errorf("buildkitd was started with %q, not %q", args, want)
		}
	}
	if toml := read("qits-buildkit/buildkitd.toml"); !strings.Contains(toml, "gc = false") || !strings.Contains(toml, `mirrors = ["registry.x/hub"]`) ||
		!strings.Contains(toml, "[frontend.\"gateway.v0\"]\n  allowedRepositories = [\"docker/dockerfile\"]\n") {
		t.Errorf("its config is\n%s", toml)
	}
	// Docker stops the container.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("it does not end with buildkitd")
	}
}

// The tools image may have a binary from before SocketCommand, which would start the whole
// service for a command it does not know.
func TestTheScriptWithAnOlderBinary(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"rootlesskit": "sleep 1", "service": `echo "$1" >> ` + dir + `/ran; sleep 1`} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	r := imagebuilder.Spec{Registry: "registry.x", Socket: true}.Request()
	cmd := exec.Command(r.Entrypoint[0], r.Entrypoint[1], strings.NewReplacer("/tmp/", dir+"/", "/usr/local/bin/qits-release-service", dir+"/service").Replace(r.Command[0]))
	cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "QITS_BUILDER_STORE=" + dir + "/store", "BUILDKIT_HOST=unix://" + dir + "/sock", "QITS_BUILDER_REGISTRIES=",
		"QITS_BUILDER_SOCKET=1"}
	out, _ := cmd.CombinedOutput()
	ran, _ := os.ReadFile(filepath.Join(dir, "ran"))
	if !strings.Contains(string(out), "makes no socket") || strings.Trim(string(ran), "step-daemon\n") != "" || len(ran) == 0 {
		t.Errorf("it ran %q and said:\n%s", ran, out)
	}
}

// Without a network of its own the port is there for the socket alone, with TLS as well.
func TestABuilderWithASocketListensWithKeys(t *testing.T) {
	r := imagebuilder.Spec{Registry: "registry.x", Socket: true}.Request()
	if got := r.Environment["QITS_BUILDER_LISTEN"]; got != "tcp://127.0.0.1:1234" {
		t.Errorf("it listens at %q", got)
	}
	if without := (imagebuilder.Spec{Registry: "registry.x"}).Request().Environment; without["QITS_BUILDER_LISTEN"] != "" || without["QITS_BUILDER_SOCKET"] != "" {
		t.Errorf("without a socket: %v", without)
	}
}

// Without its keys it does not start: buildkitd would let everybody in.
func TestTheScriptDoesNotListenWithoutKeys(t *testing.T) {
	dir := t.TempDir()
	r := imagebuilder.Spec{Registry: "registry.x", Network: "net"}.Request()
	cmd := exec.Command(r.Entrypoint[0], r.Entrypoint[1], strings.ReplaceAll(r.Command[0], "/tmp/", dir+"/"))
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "QITS_BUILDER_STORE=" + dir, "BUILDKIT_HOST=unix://" + dir + "/sock", "QITS_BUILDER_REGISTRIES=",
		"QITS_BUILDER_LISTEN=" + r.Environment["QITS_BUILDER_LISTEN"]}
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "without its keys") || strings.Contains(string(out), "buildkitd ended") {
		t.Errorf("%v:\n%s", err, out)
	}
}
