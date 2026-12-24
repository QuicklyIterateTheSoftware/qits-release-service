package checkout

import (
	"context"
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

// SigningKeys is the platform's Android signing key, as the release's sign
// step needs it (qits-4187). *signingkeys.Service is one.
type SigningKeys interface {
	// Get is the stored key's record, signingkeys.ErrNoKey without one.
	Get(ctx context.Context) (signingkeys.Key, error)
	// Unseal is the stored keystore, its password and its fingerprint.
	Unseal(ctx context.Context) (keystore []byte, password, fingerprint string, err error)
}

// NoSigningKey is how a release of an Android app fails when the platform
// holds no signing key (qits-4187).
const NoSigningKey = "no Android signing key: an admin runs qits signing-keys generate " +
	"(or generates or imports one on the admin page /system/signing-keys), then the release is published again"

// isSignApk says whether step is the release worktree's sign step.
func isSignApk(step dsl.PlanStep) bool {
	return step.Owner == dsl.OwnerPlatform && step.Phase == dsl.Publish && step.Name == dsl.SignApkStep && step.Builtin == ""
}

// secretEnv names the variables a step may be handed that hold a secret
// other than its token: only the sign step's (qits-4187), and only as
// files.
var secretEnv = []string{dsl.AndroidKeystoreEnv, dsl.AndroidKeystorePasswordEnv}

// declaresSecrets says whether a step is handed secrets of its own beside a
// token, which then reach it only as files (the runner's secret files,
// qits-3510): the sign step.
func declaresSecrets(step dsl.PlanStep) bool { return isSignApk(step) }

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
