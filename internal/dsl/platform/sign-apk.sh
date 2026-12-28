# qits-release: the release's APKs, signed with the platform's Android key (qits-4187, epic
# qits-2397). Only a release worktree of an android-app runs this step, after every step that ran
# the repository's code, and qits-release starts it only when no other step of the request runs.
# It runs in the target's preparer (qits-4249), never in the request's container: the key is in no
# container that ran the repository's code. The preparer shows every request's directory, so the
# worktree and every APK path, each of their directories included, must be no link: one the
# repository's code planted would lead this step to read or write another request's files.
#
# The key reaches this step only as two secret files (the runner's, qits-3510, on a tmpfs, mode
# 0400): QITS_ANDROID_KEYSTORE_SECRET_FILE (the PKCS#12 keystore, base64) and
# QITS_ANDROID_KEYSTORE_PASSWORD_FILE (its password, also the key's). The keystore is decoded
# beside them, never into the worktree, and all three are removed when this step ends, whatever
# its outcome; the runner removes their directory too.
#
# For each APK QITS_SIGN_APK_PATHS names (the release.yml's apk artifacts, one per line):
#   zipalign -p -f 4, then apksigner sign (APK Signature Scheme v2 and v3, alias qits-release),
#   then apksigner verify --print-certs, which must print the stored certificate
#   (QITS_ANDROID_CERTIFICATE_SHA256). Only then does the signed APK replace the unsigned one.
qits_refuse() {
  echo "qits-release: $1" >&2
  exit 2
}
# qits_no_link BASE REL: whether BASE/REL and every directory between them is no link.
qits_no_link() {
  qits_nl_path=$1
  qits_nl_rest=$2
  while [ -n "$qits_nl_rest" ]; do
    qits_nl_seg=${qits_nl_rest%%/*}
    if [ "$qits_nl_seg" = "$qits_nl_rest" ]; then qits_nl_rest=; else qits_nl_rest=${qits_nl_rest#*/}; fi
    [ -n "$qits_nl_seg" ] || continue
    qits_nl_path=$qits_nl_path/$qits_nl_seg
    [ ! -L "$qits_nl_path" ] || return 1
  done
  return 0
}
qits_sign_ks=${QITS_ANDROID_KEYSTORE_SECRET_FILE:-}
qits_sign_pw=${QITS_ANDROID_KEYSTORE_PASSWORD_FILE:-}
qits_sign_dir=
qits_sign_out=
qits_sign_cleanup() {
  [ -n "$qits_sign_dir" ] && rm -rf -- "$qits_sign_dir"
  [ -n "$qits_sign_ks" ] && rm -f -- "$qits_sign_ks"
  [ -n "$qits_sign_pw" ] && rm -f -- "$qits_sign_pw"
  [ -n "$qits_sign_out" ] && rm -rf -- "$qits_sign_out"
  [ -n "${QITS_STEP_TMP:-}" ] && rm -rf -- "$QITS_STEP_TMP"
  return 0
}
trap qits_sign_cleanup EXIT
# The value itself is never read from the environment: a key handed as a plain variable would be in
# every child's environment, and is refused.
if [ -n "${QITS_ANDROID_KEYSTORE_SECRET:-}" ] || [ -n "${QITS_ANDROID_KEYSTORE_PASSWORD:-}" ]; then
  unset QITS_ANDROID_KEYSTORE_SECRET QITS_ANDROID_KEYSTORE_PASSWORD
  qits_refuse "the signing key reached this step as a variable, not as a secret file; nothing is signed"
fi
[ -n "$qits_sign_ks" ] && [ -f "$qits_sign_ks" ] && [ ! -L "$qits_sign_ks" ] ||
  qits_refuse "this step was handed no keystore file (QITS_ANDROID_KEYSTORE_SECRET_FILE)"
[ -n "$qits_sign_pw" ] && [ -f "$qits_sign_pw" ] && [ ! -L "$qits_sign_pw" ] ||
  qits_refuse "this step was handed no keystore password file (QITS_ANDROID_KEYSTORE_PASSWORD_FILE)"
want=${QITS_ANDROID_CERTIFICATE_SHA256:-}
case "$want" in
  '' | *[!0-9A-Fa-f:]*) qits_refuse "QITS_ANDROID_CERTIFICATE_SHA256 '$want' is not a certificate fingerprint" ;;
esac
want=$(printf '%s' "$want" | tr -d ':' | tr 'A-F' 'a-f')
[ "${#want}" -eq 64 ] || qits_refuse "QITS_ANDROID_CERTIFICATE_SHA256 is not a SHA-256"
paths=${QITS_SIGN_APK_PATHS:-}
[ -n "$paths" ] || qits_refuse "this step was told no APK to sign (QITS_SIGN_APK_PATHS)"
qits_no_link "$QITS_RELEASE_ROOT" "${QITS_WORKTREE#"$QITS_RELEASE_ROOT"/}" ||
  qits_refuse "the worktree is reached through a link; a step that ran the repository's code may have planted it"

# The build-tools of the image: the newest under $ANDROID_HOME first, then PATH (ci-slot puts its
# build-tools directory on it).
qits_tool() {
  bt=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-}}
  if [ -n "$bt" ] && [ -d "$bt/build-tools" ]; then
    v=$(ls -1 "$bt/build-tools" 2>/dev/null | sort -V | tail -n 1)
    if [ -n "$v" ] && [ -x "$bt/build-tools/$v/$1" ]; then
      echo "$bt/build-tools/$v/$1"
      return 0
    fi
  fi
  command -v "$1" 2>/dev/null
}
zipalign=$(qits_tool zipalign) || qits_refuse "zipalign is not in the image (the Android build-tools of ci-slot carry it)"
apksigner=$(qits_tool apksigner) || qits_refuse "apksigner is not in the image (the Android build-tools of ci-slot carry it)"

# The keystore, decoded beside its secret file: on the runner's tmpfs, in a directory of its own
# (0700), never on the volume.
qits_sign_dir=$(umask 077 && mktemp -d "$(dirname -- "$qits_sign_ks")/qits-sign.XXXXXX") ||
  qits_refuse "no directory for the keystore beside its secret file"
(umask 077 && base64 -d < "$qits_sign_ks" > "$qits_sign_dir/keystore.p12") ||
  qits_refuse "the keystore file is not base64"
rm -f -- "$qits_sign_ks"
qits_sign_ks=
qits_sign_out=$(mktemp -d /tmp/qits-sign-apk.XXXXXX) || qits_refuse "no directory for the signed APKs"

n=0
while IFS= read -r apk || [ -n "$apk" ]; do
  [ -n "$apk" ] || continue
  case "$apk" in
    /* | .* | */.* | *[!A-Za-z0-9._/-]*) qits_refuse "'$apk' is not a path in the worktree" ;;
  esac
  qits_no_link "$QITS_WORKTREE" "$apk" ||
    qits_refuse "$apk is a link, or lies in one; a step that ran the repository's code may have planted it"
  [ -f "$QITS_WORKTREE/$apk" ] || qits_refuse "$apk is not there: the publish steps before this one left no APK at the path release.yml names"
  n=$((n + 1))
  aligned=$qits_sign_out/$n-aligned.apk
  signed=$qits_sign_out/$n-signed.apk
  echo "qits-release: signing $apk"
  # Read and written from inside its directory, which no link planted meanwhile moves (qits_into,
  # qits-4252). What is signed is this step's own copy: tar copies a link as a link, never what it
  # names, and only a plain file is taken. Not cp, which can wait for the disks (qits_copy).
  qits_into "$QITS_RELEASE_ROOT" "$(dirname -- "$qits_worktree/$apk")" || qits_refuse "$apk lies in a link"
  unsigned=$qits_sign_out/$n-unsigned.apk
  mkdir -- "$qits_sign_out/$n"
  (set -o pipefail && tar -cf - -- "./${apk##*/}" | tar -C "$qits_sign_out/$n" --no-same-owner -xf -) &&
    mv -T -- "$qits_sign_out/$n/${apk##*/}" "$unsigned" || { echo "qits-release: $apk cannot be read" >&2; exit 1; }
  [ -f "$unsigned" ] && [ ! -L "$unsigned" ] || qits_refuse "$apk is a link"
  "$zipalign" -p -f 4 "$unsigned" "$aligned" || { echo "qits-release: zipalign failed on $apk" >&2; exit 1; }
  rm -f -- "$unsigned"
  # No --key-pass: the key's password is the keystore's, which apksigner then reuses. Naming the
  # same file twice makes apksigner read it once and take one line per option, so the key's
  # password would be a second line the file does not have.
  "$apksigner" sign --ks "$qits_sign_dir/keystore.p12" --ks-type PKCS12 \
    --ks-pass "file:$qits_sign_pw" --ks-key-alias qits-release \
    --v2-signing-enabled true --v3-signing-enabled true --v4-signing-enabled false \
    --out "$signed" "$aligned" || { echo "qits-release: apksigner could not sign $apk" >&2; exit 1; }
  certs=$("$apksigner" verify --verbose --print-certs "$signed") ||
    { printf '%s\n' "$certs" >&2; echo "qits-release: apksigner does not verify the signed $apk" >&2; exit 1; }
  # v3 is what a device of the app's minSdk (29, Android 10; v3 since Android 9) checks, and for
  # such an APK apksigner verifies only v3: it reports v2 false although the block is there. It
  # then names the signer "V3.0 Signer:" where a v1/v2 verification says "Signer #1".
  printf '%s\n' "$certs" | grep -q '^Verified using v3 scheme.*: true$' ||
    { echo "qits-release: the signed $apk carries no APK Signature Scheme v3 signature" >&2; exit 1; }
  printf '%s\n' "$certs" | grep -q '^Number of signers: 1$' ||
    { echo "qits-release: the signed $apk does not carry exactly one signer" >&2; exit 1; }
  got=$(printf '%s\n' "$certs" | sed -n 's/^\(Signer #1\|V3[.0-9]* Signer:\) certificate SHA-256 digest: *//p' |
    tr -d ': ' | tr 'A-F' 'a-f' | sort -u)
  if [ "$got" != "$want" ]; then
    echo "qits-release: the signed $apk carries the certificate '${got:-none}', not the stored key's $want; nothing is published" >&2
    exit 1
  fi
  # The signed APK goes back only to where the unsigned one was: a name that is a link by now is
  # replaced, never followed.
  qits_copy "$signed" "./${apk##*/}" || { echo "qits-release: the signed APK cannot replace $apk" >&2; exit 1; }
  echo "qits-release: signed $apk (certificate SHA-256 $got)"
done <<EOF
$paths
EOF
[ "$n" -gt 0 ] || qits_refuse "this step was told no APK to sign (QITS_SIGN_APK_PATHS)"
