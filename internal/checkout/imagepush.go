package checkout

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/dsl"
	"qits.wohlben.eu/qits-release-service/internal/idptokens"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// The preparer pushes a release image (qits-4259). Its build ran in the
// request's container with no credential and exported the image as an OCI
// image layout onto the request's volume (ownBuildLease, ImageLayout); this
// command, in the target's preparer, pushes that layout to each of the
// image's names with the build's push token, which it takes as a file, and
// answers the digest it pushed. The digest is the build's: skopeo keeps the
// manifest as it is (--preserve-digests), and a push that lands under
// another digest fails. The layers are the build's own, so nothing builds
// twice and no run waits at a shared gate.

// The variables of an image push. Each value is checked before it is set.
const (
	pushLayout = "QITS_IMAGE_PUSH_LAYOUT"
	pushNames  = "QITS_IMAGE_PUSH_NAMES"
	pushDigest = "QITS_IMAGE_PUSH_DIGEST"
)

// imageLayouts is the directory under the volume's root that holds a
// release image's exported layout.
const imageLayouts = ".qits-images"

// imagePushTimeout bounds an image push in the preparer.
const imagePushTimeout = 1800

// ImageLayout is where the own build of the release image ownerRef exports
// its OCI image layout, relative to the volume's root.
func ImageLayout(ownerRef string) string { return imageLayouts + "/" + ownerRef }

// imagePushRefRule is the command id of a release image's push: its owner
// ref's hash and a nonce, as no command id runs twice in the preparer, which
// outlives the request, and a push asked again (a rerun of the publish
// phase) is a new command.
var imagePushRefRule = regexp.MustCompile(`^imgp-([0-9a-f]{16})-([0-9a-f]{8})$`)

// imagePushRef is a new command id for the push of the release image
// ownerRef.
func imagePushRef(ownerRef string) string {
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	return "imgp-" + strings.TrimPrefix(ownerRef, "img-") + "-" + hex.EncodeToString(nonce[:])
}

// imagePushOf answers the owner ref of a push's command id.
func imagePushOf(ref string) (string, bool) {
	m := imagePushRefRule.FindStringSubmatch(ref)
	if m == nil {
		return "", false
	}
	return "img-" + m[1], true
}

// pushNamesOf are the names b's push lands under: <name>:<version>, then
// its further tags (:latest).
func pushNamesOf(host string, b ImageBuild) ([]string, error) {
	names := append([]string{host + "/" + b.Name + ":" + b.Version}, b.Tags...)
	for _, n := range names {
		if !ownImageRule.MatchString(n) || strings.Contains(n, ",") {
			return nil, fmt.Errorf("it pushes %q, which is no plain image reference", n)
		}
	}
	return names, nil
}

// toolsImage is the image the release's platform commands run in, pinned
// for its request.
func (sb *SystemImageBuilds) toolsImage(ctx context.Context, requestID string) (string, error) {
	img := sb.Image
	if img == "" {
		img = dsl.DefaultImage
	}
	if sb.Pin != nil {
		pinned, err := sb.Pin(ctx, requestID, img)
		if err != nil {
			return "", err
		}
		img = pinned
	}
	return sb.Platform.Image(img), nil
}

// startPush starts the preparer's push of the release image b, whose own
// build buildRef exported it to layout with digest. The push takes a token
// of its own; the build's, which only the shared builder would have used,
// is deleted with the build's command (buildCred). The stored build follows
// the push from then on, and is BUILT once it pushed.
func (sb *SystemImageBuilds) startPush(ctx context.Context, b ImageBuild, ownerRef, buildRef, layout, digest, buildCred string) (ImageState, error) {
	fail := func(detail string) (ImageState, error) {
		st := ImageState{State: ImageFailed, Detail: clip(detail)}
		if err := sb.finish(ctx, b, ownerRef, buildRef, st); err != nil {
			return ImageState{}, err
		}
		sb.cleanup(ctx, buildRef, ReasonExited, buildCred)
		sb.recordTerminal(ownerRef, st)
		return st, nil
	}
	if !digestRule.MatchString(digest) {
		return fail("the image " + b.Name + " was built, and its build answered no digest to push it by")
	}
	if layout != ImageLayout(ownerRef) {
		return fail(fmt.Sprintf("the image %s was exported to %q, not to its own layout %q", b.Name, layout, ImageLayout(ownerRef)))
	}
	host := "registry.qits." + sb.Platform.Domain
	names, err := pushNamesOf(host, b)
	if err != nil {
		return fail("the image " + b.Name + " cannot be pushed: " + err.Error())
	}
	img, err := sb.toolsImage(ctx, b.RequestID)
	if err != nil {
		return ImageState{}, err
	}
	claims := map[string]string{"project": b.ProjectID, "repository": b.Repository}
	issued, err := sb.Credentials.Commission(ctx, CredentialKind, ownerRef, claims, nil, min(imageBuildTokenLife, idptokens.MaxExpiresIn))
	if err != nil {
		return ImageState{}, err
	}
	auth, _ := json.Marshal(map[string]any{"auths": map[string]any{host: map[string]string{
		"auth": base64.StdEncoding.EncodeToString([]byte("token:" + issued.Token))}}})
	ref := imagePushRef(ownerRef)
	lease := system.StepLease{
		OwnerRef: ref, WorkKey: b.WorkKey, ProjectID: b.ProjectID, Image: img, User: dsl.DefaultUser,
		Env: map[string]string{
			"QITS_RELEASE_STEP": ImagePushScript, RegistryAuthEnv: string(auth),
			pushLayout: layout, pushNames: strings.Join(names, ","), pushDigest: digest,
		},
		// The token reaches it as a file the runner writes (qits-3510), in
		// the preparer, never in a request's container (qits-4249).
		Place: PlacePreparer, SecretFiles: true, TimeoutSeconds: imagePushTimeout,
	}
	if sb.DB != nil {
		sources, err := store.Open(sb.DB).ListSources(ctx, b.RequestID)
		if err != nil {
			sb.Credentials.Delete(ctx, issued.TokenID)
			return ImageState{}, err
		}
		lease.Priority = requests.Rank(sources)
	}
	if _, err := sb.System.StartStep(ctx, lease); err != nil {
		sb.Credentials.Delete(ctx, issued.TokenID)
		if system.Permanent(err) {
			return fail("the push of the image " + b.Name + " was refused: " + err.Error())
		}
		return ImageState{}, err
	}
	sb.mu.Lock()
	sb.runs[ownerRef] = &imageRun{leaseID: ref, credentialID: issued.TokenID}
	sb.mu.Unlock()
	// Stored before the build's command ends: a restart in between follows
	// the push, never a build that is gone.
	if err := sb.storeLease(ctx, b, ownerRef, ref, issued.TokenID, digest); err != nil {
		return ImageState{}, err
	}
	sb.cleanup(ctx, buildRef, ReasonExited, buildCred)
	if sb.Log != nil {
		sb.Log.Info("a release image was built in its request's container; the preparer pushes it",
			"image", b.Name, "version", b.Version, "build", buildRef, "push", ref, "digest", digest)
	}
	return ImageState{State: ImageBuilding, Detail: "the image is built (" + digest + "); the preparer pushes it: " + ref}, nil
}

// ImagePushScript is the command of an image push, run by bash in the
// target's preparer with the variables above, the volume's root
// (QITS_RELEASE_ROOT) and the push auth as a file
// (QITS_IMAGE_BUILD_REGISTRY_AUTH_FILE). It never splices a value into its
// text.
//
// The preparer shows every request's directory and holds other requests'
// secret files, and the layout was written where the repository's code ran.
// So it reads no layout through a link (qits-4249): no directory from the
// volume's root down to the layout may be one, and it pushes a copy of its
// own made without following any (cp -P), which must hold nothing but
// directories and plain files. The request's container cannot change that
// copy while it is pushed.
//
// It fails, naming why, where release-tools has no skopeo: a release image
// is then never pushed, and never recorded as pushed.
const ImagePushScript = `set -euo pipefail
exec 2>&1
refuse() { echo "qits-release: $1"; exit 2; }
command -v skopeo >/dev/null 2>&1 ||
  refuse "skopeo is not in this preparer's image (release-tools, from ci-slot), and a release image is pushed with it; nothing was pushed"
root=${QITS_RELEASE_ROOT:?}
layout=${QITS_IMAGE_PUSH_LAYOUT:?}
want=${QITS_IMAGE_PUSH_DIGEST:?}
case "$layout" in
  .qits-images/img-*) ;;
  *) refuse "the image layout $layout is not a release image's" ;;
esac
case "$layout" in
  *..* | */ | *//* | *[!A-Za-z0-9._/-]*) refuse "the image layout $layout is no plain relative path" ;;
esac
case "$want" in
  sha256:*) ;;
  *) refuse "the build's digest $want is no sha256 digest" ;;
esac
p=$root
rest=$layout
while [ -n "$rest" ]; do
  seg=${rest%%/*}
  if [ "$seg" = "$rest" ]; then rest=; else rest=${rest#*/}; fi
  p=$p/$seg
  [ ! -L "$p" ] || refuse "the image layout is reached through a link; a step that ran the repository's code may have planted it"
done
[ -d "$root/$layout" ] || refuse "the build exported no image layout at $layout"
work=$(mktemp -d /tmp/qits-image-push.XXXXXX)
trap 'rm -rf -- "$work"' EXIT
cp -RP -- "$root/$layout" "$work/layout"
odd=$(find "$work/layout" ! -type f ! -type d -print -quit)
[ -z "$odd" ] || refuse "the image layout holds a link or a special file (${odd#"$work/"}); a step that ran the repository's code may have planted it"
(
  umask 077
  if [ -n "${QITS_IMAGE_BUILD_REGISTRY_AUTH_FILE:-}" ]; then
    cat -- "$QITS_IMAGE_BUILD_REGISTRY_AUTH_FILE"
  else
    printf '%s' "${QITS_IMAGE_BUILD_REGISTRY_AUTH:-}"
  fi > "$work/auth.json"
)
unset QITS_IMAGE_BUILD_REGISTRY_AUTH QITS_IMAGE_BUILD_REGISTRY_AUTH_FILE
[ -s "$work/auth.json" ] || refuse "this push was given no registry auth"
IFS=, read -r -a names <<< "${QITS_IMAGE_PUSH_NAMES:?}"
for name in "${names[@]}"; do
  rm -f -- "$work/digest"
  skopeo --insecure-policy copy --quiet --all --preserve-digests --retry-times 3 \
    --dest-authfile "$work/auth.json" --digestfile "$work/digest" "oci:$work/layout" "docker://$name"
  got=$(cat -- "$work/digest" 2>/dev/null || true)
  [ "$got" = "$want" ] || refuse "$name was pushed as ${got:-no digest}, and the build made $want"
  echo "qits-release: pushed $name"
done
echo "QITS_IMAGE_DIGEST=$want"
`
