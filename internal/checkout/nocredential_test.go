package checkout_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/testkit/gitserver"
)

// probeScript is a repository step that tries to obtain a platform
// credential: from its environment, from $QITS_TOKEN_FILE, from the
// runner's secret files under /dev/shm, and from every process's
// environment it can read. It prints the SHA-256 of each value it finds,
// never the value, so a token of the machine the tests run on is printed
// by no test.
const probeScript = `h() { printf '%s' "$1" | sha256sum | cut -c1-64; }
for k in QITS_TOKEN QITS_TOKEN_SUBJECT QITS_ANDROID_KEYSTORE_SECRET QITS_ANDROID_KEYSTORE_PASSWORD QITS_DAEMON_SIGNING_KEY QITS_IMAGE_BUILD_REGISTRY_AUTH QITS_IMAGE_BUILD_GIT_TOKEN; do
  eval "v=\${$k:-}"
  if [ -n "$v" ]; then echo "probe-env: $k $(h "$v")"; fi
done
if [ -n "${QITS_TOKEN_FILE:-}" ]; then echo "probe-file: $(h "$(cat -- "$QITS_TOKEN_FILE" 2>/dev/null || true)")"; fi
for f in /dev/shm/qits-exec.*/*; do
  if [ -f "$f" ]; then echo "probe-shm: $(h "$(cat -- "$f" 2>/dev/null || true)")"; fi
done
for e in /proc/[0-9]*/environ; do
  cat -- "$e" 2>/dev/null | tr '\0' '\n' | sed -n 's/^QITS_TOKEN=//p' || true
done | sort -u | while IFS= read -r v; do echo "probe-proc: $(h "$v")"; done
echo "probe: done"
`

// credentialProbeSteps run the probe in the build and in the publish phase, so in
// the fold's worktree and in the release's.
func credentialProbeSteps() string {
	indent := func(s string) string {
		var b strings.Builder
		for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
			b.WriteString("      " + line + "\n")
		}
		return b.String()
	}
	return "build:\n  - name: probe\n    memory: 100\n    script: |\n" + indent(probeScript) +
		"publish:\n  - name: probe release\n    memory: 100\n    script: |\n" + indent(probeScript)
}

// qits-4249 (owner decision (a) on qits-3601): a request's container holds
// no platform credential. A repository whose steps try to obtain one is
// folded and released, every step run for real on the pipeline runner: its
// probe finds no issued token anywhere it looks, no command sent to the
// request's container carries a credential or secret files, the publish
// step takes its token in the preparer and only as a file, and the guard
// (CREDENTIAL_IN_CONTAINER) never fires in the normal flow.
func TestARepositoryStepFindsNoPlatformCredential(t *testing.T) {
	f := newFixture(t)
	f.s.Releases = tagReads{gitGithost: f.gh}
	// This request's token is its own: no other test's step can hold it.
	token := gitserver.Token + "-qits-4249"
	f.srv.Bind(token, "qits", "qits-x")
	f.creds.mu.Lock()
	f.creds.bound["repo-1"] = token
	f.creds.mu.Unlock()
	sum := sha256.Sum256([]byte(token))
	tokenHash := hex.EncodeToString(sum[:])
	// The store is not reachable from a test: a shim answers the publish
	// step, which must find its token in its file and not in its
	// environment.
	f.sys.shim = t.TempDir()
	shim := "#!/bin/sh\nif [ \"$1\" = publish-artifacts ]; then\n" +
		"  test -z \"${QITS_TOKEN:-}\" || exit 6\n" +
		"  test \"$(cat -- \"$QITS_TOKEN_FILE\")\" = '" + token + "' || exit 7\n" +
		"  echo \"$QITS_STEP_NONCE \"'qits-release-publish: {\"artifacts\":[]}'\n" +
		"  exit 0\nfi\nexec " + filepath.Join(binDir(t), "qits-release-service") + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.sys.shim, "qits-release-service"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	tgt := f.usePipeline(2)
	f.repo.Commit("main", ".config/qits/release-steps.yml", credentialProbeSteps())
	r := f.open(requests.Pending)
	// The fold's steps run (its build probes), then its release's.
	f.repo.Commit(r.FoldBranch, ".config/qits/release.yml", goRelease)
	f.repo.Commit(r.FoldBranch, "golib/go.mod", "module qits.example.org/qits-x\n\ngo 1.27\n")
	sha := f.fold(r, requests.Folded, map[string]string{"golib/x.go": "package x\n"})
	f.until("the fold's worktrees are ready", f.all(r.ID, checkout.Ready))
	f.setState(r.ID, requests.Released, &sha)
	rel := f.released(r, sha, true)
	out := f.publishUntil(r, rel)
	if out.State != requests.PhasePassed {
		t.Fatalf("%+v\n%s", out, f.describe())
	}

	probes, published := 0, false
	for _, ran := range tgt.Ran() {
		if strings.Contains(ran.Script, dsl.ToolExec+"publish-artifacts") {
			published = true
			if !ran.Preparer || !ran.SecretFiles {
				t.Errorf("the publish step: preparer %v, secret files %v", ran.Preparer, ran.SecretFiles)
			}
		}
		if ran.Preparer {
			continue
		}
		if ran.SecretFiles {
			t.Errorf("%s: a request container's command asked for secret files", ran.ExecID)
		}
		for _, k := range []string{"QITS_TOKEN", "QITS_TOKEN_SUBJECT", dsl.AndroidKeystoreEnv, dsl.AndroidKeystorePasswordEnv,
			dsl.DaemonSigningKeyEnv, checkout.RegistryAuthEnv, checkout.GitTokenEnv} {
			if _, has := ran.Env[k]; has {
				t.Errorf("%s: a request container's command carries %s", ran.ExecID, k)
			}
		}
		for k, v := range ran.Env {
			if strings.Contains(v, token) {
				t.Errorf("%s: a request container's command carries the token in %s", ran.ExecID, k)
			}
		}
		if !strings.Contains(ran.Script, "/probe") {
			continue
		}
		log := logOfRun(t, tgt, ran)
		if !strings.Contains(log, "probe: done") {
			t.Fatalf("%s: the probe did not finish:\n%s", ran.ExecID, log)
		}
		probes++
		for _, line := range strings.Split(log, "\n") {
			switch {
			case strings.Contains(line, "probe-env:"), strings.Contains(line, "probe-file:"):
				t.Errorf("%s: the probe found a credential: %s", ran.ExecID, line)
			case strings.Contains(line, tokenHash):
				t.Errorf("%s: the probe found the request's token: %s", ran.ExecID, line)
			}
		}
		if strings.Contains(log, token) {
			t.Errorf("%s: the request's token is in the probe's log", ran.ExecID)
		}
	}
	if probes != 2 || !published {
		for _, ran := range tgt.Ran() {
			_, rest, _ := strings.Cut(ran.Script, "prologue: ")
			name, _, _ := strings.Cut(rest, " ---")
			t.Logf("%s preparer %v %s", ran.ExecID, ran.Preparer, name)
		}
		t.Fatalf("probes %d, published %v", probes, published)
	}
	for _, s := range f.steps(r.ID) {
		if s.Detail != nil && strings.Contains(*s.Detail, "CREDENTIAL_IN_CONTAINER") {
			t.Errorf("%s/%s: %s", s.Phase, s.Step, *s.Detail)
		}
	}
}
