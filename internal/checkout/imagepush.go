package checkout

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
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
	pushUntil  = "QITS_IMAGE_PUSH_RETRY_UNTIL"
)

// imageLayouts is the directory under the volume's root that holds a
// release image's exported layout.
const imageLayouts = ".qits-images"

// imagePushTimeout bounds an image push in the preparer.
const imagePushTimeout = 1800

// imagePushRetryUntil is how many seconds after its start a push may still
// begin another try (qits-5117): a third of its time is left for that try,
// so the push ends with its error, not with its deadline.
const imagePushRetryUntil = imagePushTimeout * 2 / 3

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
	held, cred := buildRef, buildCred
	fail := func(detail string) (ImageState, error) {
		st := ImageState{State: ImageFailed, Detail: clip(detail)}
		if err := sb.finish(ctx, b, ownerRef, held, st); err != nil {
			return ImageState{}, err
		}
		sb.cleanup(ctx, held, ReasonExited, cred)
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
			pushUntil: strconv.Itoa(imagePushRetryUntil),
		},
		// The token reaches it as a file the runner writes (qits-3510), in
		// the preparer, never in a request's container (qits-4249).
		Place: apigen.ReleaseStepPlacePreparer.String(), SecretFiles: true, TimeoutSeconds: imagePushTimeout,
	}
	if sb.DB != nil {
		sources, err := store.Open(sb.DB).ListSources(ctx, b.RequestID)
		if err != nil {
			sb.Credentials.Delete(ctx, issued.TokenID)
			return ImageState{}, err
		}
		lease.Priority = requests.Rank(sources)
		lease.CredentialID = issued.TokenID
	}
	// Stored before its start (qits-4733), and before the build's command
	// ends: a restart in between follows the push with its token, never a
	// build that is gone, and never pushes beside a push that runs.
	if err := sb.hold(ctx, b, ownerRef, ref, issued.TokenID, digest); err != nil {
		sb.Credentials.Delete(ctx, issued.TokenID)
		return ImageState{}, err
	}
	sb.cleanup(ctx, buildRef, ReasonExited, buildCred)
	held, cred = ref, issued.TokenID
	if _, err := sb.System.StartStep(ctx, lease); err != nil {
		if errors.Is(err, errReplaced) {
			return sb.askedAnew(ctx, issued.TokenID), nil
		}
		if system.Permanent(err) {
			return fail("the push of the image " + b.Name + " was refused: " + err.Error())
		}
		// The next ask starts it, or finds it running, with its token.
		return ImageState{}, err
	}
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
// So it reads no layout through a link (qits-4249), and it pushes a
// snapshot of the layout the request's container cannot change, made
// without copying a byte of it (qits-4285): a multi-GB image took its size
// two or three times on a release machine while qits-4259's push copied it.
//
//   - It enters the layout by its physical path (cd -P) and refuses unless
//     it landed exactly at <root>/.qits-images/<owner ref>, as the kernel
//     says (the pwd program; bash makes $PWD from the path, before it goes
//     there, qits-4252): no directory on the way is a link. From there on it works from that directory, which
//     no rename moves out of the request's volume.
//   - It hard-links the layout into <root>/git/.qits-image-push, on the
//     same filesystem: no data is copied. The request's git store is
//     mounted read-only in the request's container (qits-3510), so nothing
//     there can rename, swap or add an entry of the snapshot while it is
//     checked and pushed: the check-then-act gap of a check on the layout
//     itself is closed.
//   - It refuses a snapshot that holds anything but directories and plain
//     files, and one with a file that is not, by device and inode, the file
//     at the same path in the request's own layout. The second check
//     catches a directory swapped for a link while the snapshot was made,
//     which cp would have followed into another request's directory.
//
// The container could still write into a linked file, as it could into its
// layout before; that changes what is pushed, never what is read, and the
// registry and the digest comparison refuse a blob or manifest that no
// longer matches.
//
// Pushed or not, the layout and the snapshot leave the volume when the push
// ends (qits-4285): nothing pushes from them again, as a rerun of the
// publish phase builds the image anew. The layout is removed from inside
// <root>/.qits-images entered without a link, by its own name, so never
// another request's files. A push that ran out of disk space fails naming
// the disk error, never "no digest".
//
// A copy that fails is tried again, five times in all, 5, 10, 20 and 40
// seconds apart (qits-5117), as long as a third of the push's time is left.
// The script does it, not skopeo's --retry-times: skopeo 1.9.3 repeats
// broken connections and timeouts, but no 5xx answer, and not "can't talk
// to a V1 container registry", which is what it makes of any failed first
// question to /v2/ when /v1/_ping answers 200 or 401. Another try is safe:
// it pushes the same snapshot, the registry keeps the blobs it has and
// takes the same manifest under the same tag again, and the digest is
// compared with the build's after it. Everything is tried again but what
// no later try can change: a refusal (401, 403, denied), a name, manifest,
// digest or size the registry does not take, a layout that cannot be read
// or whose content is not its digest's, a full disk, a killed skopeo, and
// a push that landed under another digest.
//
// It fails, naming why, where release-tools has no skopeo: a release image
// is then never pushed, and never recorded as pushed.
const ImagePushScript = `set -euo pipefail
exec 2>&1
refuse() { echo "qits-release: $1"; exit 2; }
nospace() { printf '%s\n' "$1" | grep -i -m 1 -E 'no space left on device|disk quota exceeded' || true; }
lasting() {
  grep -q -i -E \
    -e '(unauthorized|denied|name unknown|name invalid|manifest invalid|digest invalid|size invalid|unsupported): ' \
    -e 'invalid username/password|40[13] \((unauthorized|forbidden)\)|status(code)?: 40[13]([^0-9]|$)' \
    -e 'initializing source|determining manifest mime type|digest did not match' \
    -e 'no such file or directory|open .*: permission denied' <<< "$1"
}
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
  *..* | */ | *//* | .qits-images/*/* | *[!A-Za-z0-9._/-]*) refuse "the image layout $layout is no plain relative path" ;;
esac
case "$want" in
  sha256:*) ;;
  *) refuse "the build's digest $want is no sha256 digest" ;;
esac
owner=${layout#.qits-images/}
rootp=$(cd -P -- "$root" && /bin/pwd -P)
work='' snap=''
leave() {
  if [ -n "$snap" ]; then rm -rf -- "$snap" || true; fi
  if [ -n "$work" ]; then rm -rf -- "$work" || true; fi
  if cd -P -- "$rootp/.qits-images" 2>/dev/null && [ "$(/bin/pwd -P)" = "$rootp/.qits-images" ]; then
    rm -rf -- "./$owner" || echo "qits-release: the image layout $layout could not be removed"
  fi
}
trap leave EXIT
p=$rootp
rest=$layout
while [ -n "$rest" ]; do
  seg=${rest%%/*}
  if [ "$seg" = "$rest" ]; then rest=; else rest=${rest#*/}; fi
  p=$p/$seg
  [ ! -L "$p" ] || refuse "the image layout is reached through a link; a step that ran the repository's code may have planted it"
done
[ -d "$rootp/$layout" ] || refuse "the build exported no image layout at $layout"
work=$(mktemp -d /tmp/qits-image-push.XXXXXX)
cd -P -- "$rootp/git" 2>/dev/null || refuse "the request's git store is not on its volume, and the push snapshots the layout there; nothing was pushed"
[ "$(/bin/pwd -P)" = "$rootp/git" ] || refuse "the request's git store is reached through a link; nothing was pushed"
mkdir -p -- .qits-image-push
# One preparer command of a request runs at a time: a snapshot here is
# left by a push that never ended.
find .qits-image-push -mindepth 1 -maxdepth 1 -exec rm -rf -- {} +
snap=$(mktemp -d "$PWD/.qits-image-push/push.XXXXXX")
cd -P -- "$rootp/$layout" 2>/dev/null || refuse "the build exported no image layout at $layout"
[ "$(/bin/pwd -P)" = "$rootp/$layout" ] || refuse "the image layout is reached through a link; a step that ran the repository's code may have planted it"
if ! out=$(cp -al -- . "$snap/layout" 2>&1); then
  printf '%s\n' "$out"
  full=$(nospace "$out")
  [ -z "$full" ] || refuse "the image layout could not be snapshot, as the disk ran out of space: $full; nothing was pushed"
  refuse "the image layout could not be hard-linked into the push's snapshot on the same filesystem; nothing was pushed"
fi
odd=$(find "$snap/layout" ! -type f ! -type d -print -quit)
[ -z "$odd" ] || refuse "the image layout holds a link or a special file (${odd#"$snap/layout/"}); a step that ran the repository's code may have planted it"
odd=$(find "$snap/layout" -mindepth 1 -name '*[!A-Za-z0-9._-]*' -print -quit)
[ -z "$odd" ] || refuse "the image layout holds a name that is no plain file name; nothing was pushed"
(cd -- "$snap/layout" && find . -type f -printf '%D %i %p\n') | LC_ALL=C sort > "$work/snapshot"
find . -type f -printf '%D %i %p\n' | LC_ALL=C sort > "$work/layout"
stray=$(LC_ALL=C comm -23 "$work/snapshot" "$work/layout" | head -n 1)
[ -z "$stray" ] || refuse "the image layout changed while it was snapshot (${stray##* }); a step that ran the repository's code may have swapped a link into it; nothing was pushed"
cd /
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
pauses=(5 10 20 40)
tries=$((${#pauses[@]} + 1))
for name in "${names[@]}"; do
  for ((try = 1; ; try++)); do
    rm -f -- "$work/digest"
    code=0
    out=$(skopeo --insecure-policy copy --quiet --all --preserve-digests \
      --dest-authfile "$work/auth.json" --digestfile "$work/digest" "oci:$snap/layout" "docker://$name" 2>&1) || code=$?
    [ -z "$out" ] || printf '%s\n' "$out"
    full=$(nospace "$out")
    [ -z "$full" ] || refuse "$name could not be pushed, as a disk ran out of space: $full"
    [ "$code" -ne 0 ] || break
    pause=${pauses[try - 1]:-0}
    end=''
    if [ "$code" -gt 128 ]; then end="it was killed"
    elif lasting "$out"; then end="another try would not change that"
    elif [ "$try" -ge "$tries" ]; then end="that was the last try"
    elif [ "$((SECONDS + pause))" -ge "${QITS_IMAGE_PUSH_RETRY_UNTIL:?}" ]; then end="too little of the push's time is left for another"
    fi
    if [ -n "$end" ]; then
      echo "qits-release: $name could not be pushed: skopeo exited with $code on try $try of $tries; $end"
      exit "$code"
    fi
    echo "qits-release: try $try of $tries to push $name failed with the error above; trying again in $pause s"
    sleep "$pause"
  done
  got=$(cat -- "$work/digest" 2>/dev/null || true)
  [ "$got" = "$want" ] || refuse "$name was pushed as ${got:-no digest}, and the build made $want"
  echo "qits-release: pushed $name"
done
echo "QITS_IMAGE_DIGEST=$want"
`
