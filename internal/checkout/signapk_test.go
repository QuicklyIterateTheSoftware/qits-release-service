package checkout_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/release"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// fakeKeys is the platform's signing keys as the sign and publish steps read them.
type fakeKeys struct {
	keystore       []byte
	password       string
	fingerprint    string
	none           bool
	unsealed       int
	daemonKey      ed25519.PrivateKey
	daemonErr      error
	daemonUnsealed int
}

func (k *fakeKeys) Get(context.Context) (signingkeys.Key, error) {
	if k.none {
		return signingkeys.Key{}, signingkeys.ErrNoKey
	}
	return signingkeys.Key{Kind: apigen.SigningKeyDtoKindAndroid, CertificateSha256: k.fingerprint}, nil
}

func (k *fakeKeys) Unseal(context.Context) ([]byte, string, string, error) {
	if k.none {
		return nil, "", "", signingkeys.ErrNoKey
	}
	k.unsealed++
	return k.keystore, k.password, k.fingerprint, nil
}

func (k *fakeKeys) UnsealDaemonKey(context.Context) (ed25519.PrivateKey, string, error) {
	if k.daemonErr != nil {
		return nil, "", k.daemonErr
	}
	if len(k.daemonKey) == 0 {
		return nil, "", signingkeys.ErrNoKey
	}
	k.daemonUnsealed++
	return k.daemonKey, signingkeys.DaemonFingerprint(k.daemonKey.Public().(ed25519.PublicKey)), nil
}

const (
	androidRelease = "archetype: android-app\nartifacts:\n" +
		"  - { type: apk, name: qits-x-kotlinapp, path: app/build/outputs/apk/release/app-release.apk }\n"
	keyFingerprint = "AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89:AB:CD:EF:01:23:45:67:89"
)

// stepOfLease is the phase/step a lease runs, from its rendered prologue.
func stepOfLease(l system.StepLease) string {
	_, rest, ok := strings.Cut(l.Env["QITS_RELEASE_STEP"], "# --- qits-release prologue: ")
	if !ok {
		return ""
	}
	name, _, _ := strings.Cut(rest, " ---")
	return name
}

// androidReleaseUntil folds an android-app with an apk artifact, releases
// it and drives the release worktree's steps (each lease exits 0) until
// done holds; it answers the request and the release.
func androidReleaseUntil(t *testing.T, f *fixture, what string, done func(requests.PublishOutcome) bool) {
	t.Helper()
	f.s.Releases = tagReads{gitGithost: f.gh}
	r := f.open(requests.Pending)
	sha := f.fold(r, requests.Released, map[string]string{".config/qits/release.yml": androidRelease})
	rel := f.released(r, sha, true)
	seen := map[string]bool{}
	f.until(what, func() bool {
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil {
			t.Fatal(err)
		}
		if done(out) {
			return true
		}
		for _, s := range f.steps(r.ID) {
			if s.LeaseID == nil || seen[*s.LeaseID] || s.State.String() != apigen.ReleaseStepStateLeased.String() && s.State.String() != apigen.ReleaseStepStateStarting.String() && s.State.String() != apigen.ReleaseStepStateRunning.String() {
				continue
			}
			if s.Phase == string(dsl.Publish) && s.Step == dsl.StageArtifactsStep {
				continue // the test ends at the sign step
			}
			seen[*s.LeaseID] = true
			f.sys.set(*s.LeaseID, system.Exited, code(0), false)
		}
		return false
	})
}

// qits-4187: the release worktree's sign step, and no other step, is handed
// the unsealed key, and only as secret files; it is told the stored
// fingerprint and the apk artifact's path, and it follows the repository's
// publish step.
func TestOnlyTheSignStepIsHandedTheKeyAsSecretFiles(t *testing.T) {
	f := newFixture(t)
	keys := &fakeKeys{keystore: []byte("\x30\x82pkcs12"), password: "pa55", fingerprint: keyFingerprint}
	f.s.SigningKeys = keys
	var sign system.StepLease
	androidReleaseUntil(t, f, "the sign step asks for its lease", func(requests.PublishOutcome) bool {
		for _, l := range f.sys.leaseList() {
			if stepOfLease(l) == "publish/"+dsl.SignApkStep {
				sign = l
				return true
			}
		}
		return false
	})
	if !sign.SecretFiles {
		t.Fatal("the sign step's secrets are not handed as files")
	}
	if got := sign.Env[dsl.AndroidKeystoreEnv]; got != base64.StdEncoding.EncodeToString(keys.keystore) {
		t.Errorf("the sign step is handed the keystore %q", got)
	}
	if sign.Env[dsl.AndroidKeystorePasswordEnv] != "pa55" || sign.Env[dsl.AndroidCertificateEnv] != keyFingerprint ||
		sign.Env[dsl.SignApkPathsEnv] != "app/build/outputs/apk/release/app-release.apk" {
		t.Errorf("the sign step is told %v", sign.Env)
	}
	if _, token := sign.Env["QITS_TOKEN"]; token {
		t.Error("the sign step holds a token")
	}
	var before []string
	for _, l := range f.sys.leaseList() {
		name := stepOfLease(l)
		if name == "publish/"+dsl.SignApkStep {
			break
		}
		before = append(before, name)
		for _, k := range []string{dsl.AndroidKeystoreEnv, dsl.AndroidKeystorePasswordEnv, dsl.AndroidCertificateEnv} {
			if _, ok := l.Env[k]; ok {
				t.Errorf("the step %s is told %s", name, k)
			}
		}
	}
	if len(before) == 0 || before[len(before)-1] != "publish/assemble release" {
		t.Errorf("the steps before the sign step: %v", before)
	}
	for _, l := range f.sys.leaseList() {
		if strings.Contains(stepOfLease(l), dsl.StageArtifactsStep) {
			t.Error("stage artifacts started before the sign step ended")
		}
	}
}

// With no key stored the release fails before the sign step asks for a
// lease, saying who makes one; the key is never unsealed.
func TestAReleaseWithNoSigningKeyFailsSayingWhoMakesOne(t *testing.T) {
	f := newFixture(t)
	keys := &fakeKeys{none: true}
	f.s.SigningKeys = keys
	var out requests.PublishOutcome
	androidReleaseUntil(t, f, "the publish phase fails", func(o requests.PublishOutcome) bool {
		out = o
		return o.State != requests.PhasePending
	})
	if out.State != requests.PhaseFailed || !strings.Contains(out.Detail, checkout.NoSigningKey) {
		t.Fatalf("the publish phase: %+v\n%s", out, f.describe())
	}
	if !strings.Contains(checkout.NoSigningKey, "qits signing-keys generate") || !strings.Contains(checkout.NoSigningKey, "/system/signing-keys") {
		t.Fatalf("the message names neither the command nor the admin page: %s", checkout.NoSigningKey)
	}
	for _, l := range f.sys.leaseList() {
		if strings.Contains(stepOfLease(l), dsl.SignApkStep) || strings.Contains(stepOfLease(l), dsl.StageArtifactsStep) {
			t.Fatalf("%s asked for a lease with no key", stepOfLease(l))
		}
	}
	if keys.unsealed != 0 {
		t.Fatal("a key was unsealed")
	}
}

// The sign step starts only with no step of another worktree running, and
// no step of another worktree starts while it runs (qits-4187).
func TestTheSignStepRunsAlone(t *testing.T) {
	f := newFixture(t)
	r := f.open(requests.Pending)
	sha := f.repo.Commit(r.FoldBranch, "f", "1\n")
	at := time.Now().UTC()
	tree := func(kind, name string) store.ReleaseWorktree {
		w, err := f.q.InsertWorktree(f.ctx, store.InsertWorktreeParams{RequestID: r.ID, Kind: kind, Name: name, Path: "/workspace/" + name, Branch: r.FoldBranch, UpdatedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		if w, err = f.q.MoveWorktree(f.ctx, store.MoveWorktreeParams{ID: w.ID, WantedSha: &sha, UpdatedAt: at}); err != nil {
			t.Fatal(err)
		}
		return w
	}
	step := func(w store.ReleaseWorktree, pos int32, phase, name, owner, state string) store.ReleaseStepRun {
		run, err := f.q.InsertStepRun(f.ctx, store.InsertStepRunParams{RequestID: r.ID, WorktreeID: w.ID, Generation: w.Generation, Position: pos,
			Phase: phase, Step: name, Owner: owner, Sha: sha, Digest: "d", State: state, CreatedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	setState := func(run store.ReleaseStepRun, state string) {
		if _, err := f.s.DB.Exec(f.ctx, "update release_step_run set state = $1 where id = $2", state, run.ID); err != nil {
			t.Fatal(err)
		}
	}
	window := func(w store.ReleaseWorktree, run store.ReleaseStepRun) string {
		why, err := checkout.VolumeWindow(f.s, f.ctx, f.request(r.ID), w, run)
		if err != nil {
			t.Fatal(err)
		}
		return why
	}
	src, rel := tree(apigen.ReleaseWorktreeKindSource.String(), "src"), tree(apigen.ReleaseWorktreeKindRelease.String(), relVersion)
	deps := step(src, 1, "dependencies", "npm ci", "archetype", apigen.ReleaseStepStateRunning.String())
	sign := step(rel, 1, "publish", dsl.SignApkStep, "platform", apigen.ReleaseStepStateQueued.String())
	if got := window(rel, sign); got != checkout.SignWaitNote {
		t.Fatalf("the sign step beside a running step: %q", got)
	}
	setState(deps, apigen.ReleaseStepStateSucceeded.String())
	if got := window(rel, sign); got != "" {
		t.Fatalf("the sign step alone waits: %q", got)
	}
	setState(sign, apigen.ReleaseStepStateRunning.String())
	later := step(src, 2, "build", "build", "archetype", apigen.ReleaseStepStateQueued.String())
	if got := window(src, later); !strings.Contains(got, "to sign its APK") {
		t.Fatalf("a step beside the running sign step: %q", got)
	}
	setState(sign, apigen.ReleaseStepStateSucceeded.String())
	if got := window(src, later); got != "" {
		t.Fatalf("the window stayed held after the sign step: %q", got)
	}
}

const (
	signedDaemonRelease = "archetype: go-library\nartifacts:\n" +
		"  - { type: daemon, name: public-ingress-linux-amd64, path: amd64 }\n" +
		"  - { type: daemon, name: public-ingress-linux-arm64, path: arm64 }\n"
	unsignedDaemonRelease = "archetype: go-library\nartifacts:\n" +
		"  - { type: daemon, name: qits-demo-daemon }\n"
)

func daemonReleaseUntil(t *testing.T, f *fixture, releaseYML, what string, done func(requests.PublishOutcome) bool) {
	t.Helper()
	f.s.Releases = tagReads{gitGithost: f.gh}
	f.s.Builds = &fakeImages{state: checkout.ImageState{State: checkout.ImageBuilt, Digest: fakeDigest}}
	r := f.open(requests.Pending)
	sha := f.fold(r, requests.Released, map[string]string{".config/qits/release.yml": releaseYML})
	rel := f.released(r, sha, true)
	seen := map[string]bool{}
	f.until(what, func() bool {
		out, err := f.s.Publish(f.ctx, r, rel, release.Plan{})
		if err != nil {
			t.Fatal(err)
		}
		if done(out) {
			return true
		}
		for _, s := range f.steps(r.ID) {
			if s.LeaseID == nil || seen[*s.LeaseID] || s.State.String() != apigen.ReleaseStepStateLeased.String() && s.State.String() != apigen.ReleaseStepStateStarting.String() && s.State.String() != apigen.ReleaseStepStateRunning.String() {
				continue
			}
			if s.Phase == string(dsl.Publish) && s.Step == dsl.PublishArtifactsStep {
				continue
			}
			seen[*s.LeaseID] = true
			if s.Phase == string(dsl.Publish) && s.Step == dsl.StageArtifactsStep {
				f.sys.logs[*s.LeaseID] = f.sys.bind(*s.LeaseID, `qits-release-staged: {"files":{}}`+"\n")
			}
			f.sys.set(*s.LeaseID, system.Exited, code(0), false)
		}
		return false
	})
}

func TestDaemonSigningKeyOnlyForPublishArtifactsWithSignableDaemon(t *testing.T) {
	t.Run("signable daemon receives key as secret file on publish-artifacts only", func(t *testing.T) {
		f := newFixture(t)
		seed := make([]byte, ed25519.SeedSize)
		for i := range seed {
			seed[i] = byte(i + 1)
		}
		keys := &fakeKeys{daemonKey: ed25519.NewKeyFromSeed(seed)}
		f.s.SigningKeys = keys
		var pubLease system.StepLease
		daemonReleaseUntil(t, f, signedDaemonRelease, "publish-artifacts asks for its lease", func(requests.PublishOutcome) bool {
			for _, l := range f.sys.leaseList() {
				if stepOfLease(l) == "publish/"+dsl.PublishArtifactsStep {
					pubLease = l
					return true
				}
			}
			return false
		})
		if !pubLease.SecretFiles {
			t.Fatal("publish-artifacts must receive secrets as files")
		}
		if got, want := pubLease.Env[dsl.DaemonSigningKeyEnv], base64.StdEncoding.EncodeToString(seed); got != want {
			t.Fatalf("QITS_DAEMON_SIGNING_KEY = %q, want %q", got, want)
		}
		for _, l := range f.sys.leaseList() {
			if name := stepOfLease(l); name != "publish/"+dsl.PublishArtifactsStep {
				if _, ok := l.Env[dsl.DaemonSigningKeyEnv]; ok {
					t.Errorf("non-publish step %s received %s", name, dsl.DaemonSigningKeyEnv)
				}
			}
		}
	})

	t.Run("unsigned daemon does not receive signing key", func(t *testing.T) {
		f := newFixture(t)
		seed := make([]byte, ed25519.SeedSize)
		f.s.SigningKeys = &fakeKeys{daemonKey: ed25519.NewKeyFromSeed(seed)}
		var pubLease system.StepLease
		daemonReleaseUntil(t, f, unsignedDaemonRelease, "publish-artifacts asks for its lease", func(requests.PublishOutcome) bool {
			for _, l := range f.sys.leaseList() {
				if stepOfLease(l) == "publish/"+dsl.PublishArtifactsStep {
					pubLease = l
					return true
				}
			}
			return false
		})
		if _, ok := pubLease.Env[dsl.DaemonSigningKeyEnv]; ok {
			t.Fatalf("unrelated daemon release received %s", dsl.DaemonSigningKeyEnv)
		}
	})

	t.Run("fails closed before leasing publish-artifacts when no daemon key exists", func(t *testing.T) {
		f := newFixture(t)
		f.s.SigningKeys = &fakeKeys{daemonErr: signingkeys.ErrSealingKeyMissing}
		var out requests.PublishOutcome
		daemonReleaseUntil(t, f, signedDaemonRelease, "publish phase fails closed", func(o requests.PublishOutcome) bool {
			out = o
			return o.State != requests.PhasePending
		})
		if out.State != requests.PhaseFailed || !strings.Contains(out.Detail, checkout.NoDaemonSigningKey) {
			t.Fatalf("publish outcome = %+v\n%s", out, f.describe())
		}
		for _, l := range f.sys.leaseList() {
			if stepOfLease(l) == "publish/"+dsl.PublishArtifactsStep {
				t.Fatal("publish-artifacts was leased despite missing daemon signing key")
			}
		}
	})
}
