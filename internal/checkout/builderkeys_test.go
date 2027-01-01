package checkout

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/target"
)

// runOnBuilder runs an image build whose shared builder is one of this service
// (qits-5760). buildctl is what buildctl does when it builds: on is "unix" or "tcp", and
// $GONE a file that is not there. calls is every call of it, a line each.
func runOnBuilder(t *testing.T, buildctl string, env ...string) (code int, log, calls, own string) {
	t.Helper()
	out := t.TempDir()
	r := newOwnBuildRun(t, OwnBuildScript, "", append([]string{"QITS_IMAGE_BUILD_BUILDKIT_HOST=tcp://nodes-1:1234", "OUT=" + out, "GONE=" + out + "/gone"}, env...)...)
	bin := strings.TrimPrefix(strings.SplitN(r.cmd.Env[0], ":", 2)[0], "PATH=")
	for name, body := range map[string]string{
		"buildkitd": `env > "$OUT/own"; ls -d /dev/shm/qits-build-tls.* >> "$OUT/own" 2>/dev/null; touch "$XDG_RUNTIME_DIR/buildkitd.sock"; exec sleep 300`,
		"buildctl": `echo "$*" >> "$OUT/calls"
on=${2%%:*}
for a in "$@"; do case "$a" in */ca.pem|*/cert.pem|*/key.pem) echo "${a##*/} $(stat -c %a "${a%/*}") $(cat "$a")" >> "$OUT/calls";; esac; done
for a in "$@"; do
  if [ "$a" = debug ]; then
    if [ "$2" = "unix://$XDG_RUNTIME_DIR/buildkitd.sock" ]; then [ -e "$XDG_RUNTIME_DIR/buildkitd.sock" ]; exit; fi
    exit 0
  fi
done
while [ "$1" != --metadata-file ]; do shift; done
printf '{"containerimage.digest": "` + timesDigest + `"}' > "$2"
` + buildctl,
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/bash\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	code, log = r.end(t)
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(out, name)); return string(b) }
	return code, log, read("calls"), read("own")
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

var builderKeys = []string{target.EnvSharedBuildCA + "=" + b64("the ca"), target.EnvSharedBuildCert + "=" + b64("the cert"),
	target.EnvSharedBuildKey + "=" + b64("the key"), target.EnvSharedBuildCaches + "=project-1"}

const cacheSpace = "build-arg:BUILDKIT_CACHE_MOUNT_NS="

func TestABuildShowsItsCertificateToTheBuilder(t *testing.T) {
	t.Parallel()
	code, log, calls, own := runOnBuilder(t, `echo "#1 on $on"`, append([]string{ownArgCount + "=1", ownArgPrefix + "0=BUILDKIT_CACHE_MOUNT_NS=project-2"}, builderKeys...)...)
	if code != 0 || !strings.Contains(log, "#1 on tcp\n") || own != "" {
		t.Fatalf("exit %d:\n%s", code, log)
	}
	for line := range strings.Lines(calls) {
		if strings.HasPrefix(line, "--addr") && !strings.HasPrefix(line, "--addr tcp://nodes-1:1234 --tlsservername qits-image-builder --tlscacert ") {
			t.Errorf("a call without the certificate: %s", line)
		}
	}
	if strings.Count(calls, "ca.pem 700 the ca\n") != 2 || strings.Count(calls, "cert.pem 700 the cert\n") != 2 || strings.Count(calls, "key.pem 700 the key\n") != 2 {
		t.Errorf("buildctl was given\n%s", calls)
	}
	// The name space of the caches is the project's, whatever the image's own arguments say.
	if i, j := strings.LastIndex(calls, cacheSpace+"project-1"), strings.LastIndex(calls, cacheSpace); i < 0 || i != j {
		t.Errorf("the caches of another project can be used:\n%s", calls)
	}
	for _, s := range []string{"the key", b64("the key")} {
		if strings.Contains(log, s) {
			t.Error("the key is in the log")
		}
	}
}

func TestABuildInItsOwnBuilderHasNoCertificate(t *testing.T) {
	t.Parallel()
	code, log, calls, own := runOnBuilder(t, `echo "#1 on $on"; [ "$on" = unix ] || { echo '#9 ERROR: process "/bin/sh -c x" did not complete successfully: exit code: 137'
echo 'error: failed to solve: process "/bin/sh -c x" did not complete successfully: exit code: 137' >&2; exit 1; }`, builderKeys...)
	_, last, _ := strings.Cut(calls, "--addr unix:")
	if code != 0 || !strings.Contains(log, "#1 on unix\n") || last == "" {
		t.Fatalf("exit %d:\n%s", code, log)
	}
	if strings.Contains(last, "tls") || strings.Contains(last, cacheSpace) {
		t.Errorf("its own builder is called with\n%s", last)
	}
	if own == "" || strings.Contains(own, "QITS_IMAGE_BUILD_TLS") {
		t.Errorf("the certificate is still there when its own builder starts:\n%s", own)
	}
	dir := strings.TrimSuffix(calls[strings.Index(calls, "--tlscacert ")+len("--tlscacert "):strings.Index(calls, " --tlscert")], "/ca.pem")
	if _, err := os.Stat(dir); !os.IsNotExist(err) || strings.Contains(own, dir) {
		t.Errorf("%s is still there (%v)", dir, err)
	}
}

// The runner's builder knows neither, and a build there is called as before.
func TestTheRunnersBuilderIsCalledAsBefore(t *testing.T) {
	t.Parallel()
	code, log, calls, _ := runOnBuilder(t, `echo "#1 on $on"`, "QITS_IMAGE_BUILD_BUILDKIT_HOST=tcp://qits-system-runner-buildkitd-1:1234")
	if code != 0 || strings.Contains(calls, "tls") || strings.Contains(calls, cacheSpace) ||
		!strings.HasPrefix(calls, "--addr tcp://qits-system-runner-buildkitd-1:1234 debug workers\n--addr tcp://qits-system-runner-buildkitd-1:1234 build --progress plain ") {
		t.Fatalf("exit %d:\n%s\n%s", code, log, calls)
	}
}

// What BuildKit prints of a step that failed (util/progress/progressui), and whether the
// build is made once more in the request's own builder.
func TestABuildIsRepeatedOnlyWhenItsFailedStepWasKilled(t *testing.T) {
	t.Parallel()
	const failed = `#9 ERROR: process "/bin/sh -c go build ./..." did not complete successfully: exit code: 1`
	const failedError = `error: failed to solve: process "/bin/sh -c go build ./..." did not complete successfully: exit code: 1`
	for name, c := range map[string]struct {
		lines string
		again bool
	}{
		"go's compiler":                 {"#9 41.23 crypto/tls: /usr/local/go/pkg/tool/linux_amd64/compile: signal: killed\n" + failed + "\n" + failedError, true},
		"make":                          {"#9 7.120 make: *** [Makefile:2: all] Killed\n" + strings.ReplaceAll(failed, "code: 1", "code: 2") + "\n" + strings.ReplaceAll(failedError, "code: 1", "code: 2"), true},
		"a shell":                       {"#9 120.4 /bin/bash: line 1:    12 Killed                  ./build\n" + failed + "\n" + failedError, true},
		"a C++ compiler":                {"#9 9.001 c++: fatal error: Killed signal terminated program cc1plus\n" + failed + "\n" + failedError, true},
		"node":                          {"#9 9.001 npm error signal SIGKILL\n" + failed + "\n" + failedError, true},
		"the step itself":               {strings.ReplaceAll(failed, "code: 1", "code: 137") + "\n" + strings.ReplaceAll(failedError, "code: 1", "code: 137"), true},
		"far above the end":             {"#9 1.100 compile: signal: killed\n" + strings.Repeat("#9 2.200 more\n", 50) + failed + "\n" + failedError, true},
		"a real failure":                {"#9 41.23 ./x.go:3: undefined: y\n" + failed + "\n" + failedError, false},
		"a step that went on":           {"#7 3.100 the test server ended: signal: killed\n#7 DONE 3.2s\n#9 41.23 ./x.go:3: undefined: y\n" + failed + "\n" + failedError, false},
		"a step that was cancelled":     {"#19 3.100 compile: signal: killed\n#19 CANCELED\n#9 41.23 ./x.go:3: undefined: y\n" + failed + "\n" + failedError, false},
		"words like it":                 {"#9 1.100 --- FAIL: TestKilled (0.1s)\n#9 1.200 Killed 3 of 4 mutants\n" + failed + "\n" + failedError, false},
		"the command says so":           {"#9 [build 5/5] RUN echo 'signal: killed'; go build\n#9 41.23 ./x.go:3: undefined: y\n" + failed + "\n" + failedError, false},
		"no memory left for the client": {"#14 [stage-1 4/4] COPY /out/x /x\n#14 ERROR: no active session for ufs033ymjw8yckxz6t11no3gd: context deadline exceeded\nerror: failed to solve: DeadlineExceeded: no active session for ufs033ymjw8yckxz6t11no3gd: context deadline exceeded", true},
		"a step that prints it":         {"#9 1.100 error: no active session for x: context deadline exceeded\n" + failed + "\n" + failedError, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			text := filepath.Join(t.TempDir(), "text")
			if err := os.WriteFile(text, []byte(c.lines+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, second := range []string{"0", "1"} {
				code, log, calls, _ := runOnBuilder(t, `[ "$on" != unix ] || { echo "#1 again"; exit `+second+`; }; cat "$TEXT"; exit 1`, append([]string{"TEXT=" + text}, builderKeys...)...)
				want, builds := 1, 1
				if c.again {
					builds = 2
					if second == "0" {
						want = 0
					}
				}
				if n := strings.Count(calls, " build --progress"); code != want || n != builds || strings.Contains(log, "#1 again") != c.again {
					t.Errorf("exit %d after %d builds, want %d after %d:\n%s", code, n, want, builds, log)
				}
				// What failed first stays in the log.
				if !strings.Contains(log, "ERROR: ") {
					t.Errorf("the first failure is not in the log:\n%s", log)
				}
			}
		})
	}
}
