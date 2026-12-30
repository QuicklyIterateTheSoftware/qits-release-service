package checkout

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/publish"
	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
	"qits.wohlben.eu/qits-release-service/internal/store"
)

// SigningKeys is the platform's signing keys, as the release's sign and
// publish steps need them (qits-4187, qits-6018). *signingkeys.Service is one.
type SigningKeys interface {
	// Get is the stored Android key's record, signingkeys.ErrNoKey without one.
	Get(ctx context.Context) (signingkeys.Key, error)
	// Unseal is the stored Android keystore, its password and its fingerprint.
	Unseal(ctx context.Context) (keystore []byte, password, fingerprint string, err error)
	// UnsealDaemonKey is the active Ed25519 daemon release-signing key and its fingerprint.
	UnsealDaemonKey(ctx context.Context) (key ed25519.PrivateKey, fingerprint string, err error)
}

// NoSigningKey is how a release of an Android app fails when the platform
// holds no signing key (qits-4187).
const NoSigningKey = "no Android signing key: an admin runs qits signing-keys generate " +
	"(or generates or imports one on the admin page /system/signing-keys), then the release is published again"

// NoDaemonSigningKey is how a release with signable Linux daemon binaries
// fails when the platform holds no active Ed25519 daemon signing key (qits-6018).
const NoDaemonSigningKey = "no daemon signing key: set QITS_RELEASE_SEALING_KEY on qits-release " +
	"(or rotate one via POST /release/api/signing-keys/daemon), then publish the release again"

// isSignApk says whether step is the release worktree's sign step.
func isSignApk(step dsl.PlanStep) bool {
	return step.Owner == dsl.OwnerPlatform && step.Phase == dsl.Publish && step.Name == dsl.SignApkStep && step.Builtin == ""
}

// isPublishArtifactsStep says whether step is the release worktree's publish-artifacts step.
// Checks Name as well as Builtin because s.runnable clears Builtin when turning the step into a script.
func isPublishArtifactsStep(step dsl.PlanStep) bool {
	return step.Owner == dsl.OwnerPlatform && step.Phase == dsl.Publish &&
		(step.Builtin == dsl.BuiltinPublishArtifacts || step.Name == dsl.PublishArtifactsStep)
}

// secretEnv names the variables a step may be handed that hold a secret
// other than its token: the sign step's (qits-4187) and publish-artifacts'
// daemon signing key (qits-6018), and only as files.
var secretEnv = []string{dsl.AndroidKeystoreEnv, dsl.AndroidKeystorePasswordEnv, dsl.DaemonSigningKeyEnv}

// declaresSecrets says whether a step is handed secrets of its own beside a
// token, which then reach it only as files (the runner's secret files,
// qits-3510): the sign step and publish-artifacts.
func declaresSecrets(step dsl.PlanStep) bool {
	return isSignApk(step) || isPublishArtifactsStep(step)
}

// fingerprintRule is a stored certificate fingerprint: uppercase hex
// pairs with colons, as signingkeys.Fingerprint writes it.
var fingerprintRule = regexp.MustCompile(`^[0-9A-F]{2}(:[0-9A-F]{2}){31}$`)

// apkPathRule is an APK path a sign step takes: relative, inside the
// worktree, of plain segments.
var apkPathRule = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*$`)

// apkPaths are the paths of the apk artifacts the release worktree's tag
// declares, each checked. ok is false when w is not run's release.
func (s *Service) apkPaths(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun) (paths []string, ok bool, err error) {
	if w.Kind != apigen.ReleaseWorktreeKindRelease.String() || s.Releases == nil {
		return nil, false, nil
	}
	rel, err := s.queries().GetLatestRelease(ctx, r.ID)
	if err != nil {
		return nil, false, err
	}
	if rel.Version != w.Name || text(rel.ReleaseSha) != run.Sha {
		return nil, false, nil
	}
	m, _, _, err := s.manifest(ctx, r, rel)
	if err != nil {
		return nil, false, err
	}
	for _, a := range m.Artifacts {
		if a.Type != publish.TypeApk {
			continue
		}
		if !apkPathRule.MatchString(a.Path) || strings.HasSuffix(a.Path, "/") {
			return nil, false, fmt.Errorf("the apk artifact %s names %q, not a path in the worktree", a.Name, a.Path)
		}
		paths = append(paths, a.Path)
	}
	return paths, true, nil
}

// signHold says why the sign step does not ask for its lease: skip is a
// reason to skip it (no apk artifact), failure one to fail it (no key).
func (s *Service) signHold(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun) (skip, failure string, err error) {
	paths, ok, err := s.apkPaths(ctx, r, w, run)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "the sign step runs only in the request's release worktree", nil
	}
	if len(paths) == 0 {
		return "Skipped: the tag declares no apk artifact to sign.", "", nil
	}
	if s.SigningKeys == nil {
		return "", NoSigningKey, nil
	}
	if _, err := s.SigningKeys.Get(ctx); errors.Is(err, signingkeys.ErrNoKey) {
		return "", NoSigningKey, nil
	} else if err != nil {
		return "", "", err
	}
	return "", "", nil
}

// signEnv is what the release worktree's sign step is told (qits-4187):
// the unsealed keystore and its password, which the lease hands it only as
// secret files (declaresSecrets), the stored fingerprint the signed APK
// must carry, and the APKs to sign. Every other step is told none of it.
func (s *Service) signEnv(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, step dsl.PlanStep) (map[string]string, error) {
	if !isSignApk(step) {
		return nil, nil
	}
	w, err := s.queries().GetWorktree(ctx, run.WorktreeID)
	if err != nil {
		return nil, err
	}
	paths, ok, err := s.apkPaths(ctx, r, w, run)
	if err != nil {
		return nil, err
	}
	if !ok || len(paths) == 0 {
		return nil, errors.New("the sign step has no APK of the request's release to sign")
	}
	if s.SigningKeys == nil {
		return nil, errors.New(NoSigningKey)
	}
	keystore, password, fingerprint, err := s.SigningKeys.Unseal(ctx)
	switch {
	case errors.Is(err, signingkeys.ErrNoKey):
		return nil, errors.New(NoSigningKey)
	case err != nil:
		return nil, fmt.Errorf("the Android signing key cannot be unsealed: %w", err)
	case len(keystore) == 0 || password == "" || strings.ContainsAny(password, "\r\n"):
		return nil, errors.New("the stored Android signing key is not a keystore and password a step can take")
	case !fingerprintRule.MatchString(fingerprint):
		return nil, fmt.Errorf("the stored Android signing key's fingerprint %q is not a certificate SHA-256", fingerprint)
	}
	return map[string]string{
		dsl.AndroidKeystoreEnv:         base64.StdEncoding.EncodeToString(keystore),
		dsl.AndroidKeystorePasswordEnv: password,
		dsl.AndroidCertificateEnv:      fingerprint,
		dsl.SignApkPathsEnv:            strings.Join(paths, "\n"),
	}, nil
}

// hasSignableDaemon reports whether the release worktree's tag manifest
// declares at least one signable Linux daemon artifact (*-linux-{amd64,arm64}).
func (s *Service) hasSignableDaemon(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun) (bool, error) {
	if w.Kind != apigen.ReleaseWorktreeKindRelease.String() || s.Releases == nil {
		return false, nil
	}
	rel, err := s.queries().GetLatestRelease(ctx, r.ID)
	if err != nil {
		return false, err
	}
	if rel.Version != w.Name || text(rel.ReleaseSha) != run.Sha {
		return false, nil
	}
	m, _, _, err := s.manifest(ctx, r, rel)
	if err != nil {
		return false, err
	}
	return publish.HasSignableDaemon(m), nil
}

// daemonSignHold fails publish-artifacts before leasing when the release
// declares a signable daemon artifact and no active daemon signing key is
// available (qits-6018).
func (s *Service) daemonSignHold(ctx context.Context, r store.ReleaseRequest, w store.ReleaseWorktree, run store.ReleaseStepRun) (failure string, err error) {
	need, err := s.hasSignableDaemon(ctx, r, w, run)
	if err != nil || !need {
		return "", err
	}
	if s.SigningKeys == nil {
		return NoDaemonSigningKey, nil
	}
	if _, _, err := s.SigningKeys.UnsealDaemonKey(ctx); errors.Is(err, signingkeys.ErrNoKey) || errors.Is(err, signingkeys.ErrSealingKeyMissing) {
		return NoDaemonSigningKey, nil
	} else if err != nil {
		return fmt.Sprintf("the daemon signing key cannot be unsealed: %v", err), nil
	}
	return "", nil
}

// daemonSignEnv hands publish-artifacts the active Ed25519 daemon signing seed
// (base64, as a 0400 secret file) only when the release manifest declares at
// least one signable *-linux-{amd64,arm64} daemon artifact (qits-6018).
func (s *Service) daemonSignEnv(ctx context.Context, r store.ReleaseRequest, run store.ReleaseStepRun, step dsl.PlanStep) (map[string]string, error) {
	if !isPublishArtifactsStep(step) {
		return nil, nil
	}
	w, err := s.queries().GetWorktree(ctx, run.WorktreeID)
	if err != nil {
		return nil, err
	}
	need, err := s.hasSignableDaemon(ctx, r, w, run)
	if err != nil || !need {
		return nil, err
	}
	if s.SigningKeys == nil {
		return nil, errors.New(NoDaemonSigningKey)
	}
	priv, _, err := s.SigningKeys.UnsealDaemonKey(ctx)
	switch {
	case errors.Is(err, signingkeys.ErrNoKey), errors.Is(err, signingkeys.ErrSealingKeyMissing):
		return nil, errors.New(NoDaemonSigningKey)
	case err != nil:
		return nil, fmt.Errorf("the daemon signing key cannot be unsealed: %w", err)
	case len(priv) != ed25519.PrivateKeySize:
		return nil, errors.New("the stored daemon signing key is not a valid Ed25519 private key")
	}
	return map[string]string{
		dsl.DaemonSigningKeyEnv: base64.StdEncoding.EncodeToString(priv.Seed()),
	}, nil
}
