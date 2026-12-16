# qits-release: the deployed consumers' pacts of a pact provider, for its build to verify
# (qits-3377). `qits artifacts fetch deployed-pacts` needs a token, and a build step runs the
# repository's own code and gets none, so this platform step fetches them before the build.
#
# The volume is written by steps that run the repository's own code, so nothing in it is used
# while the step's token is in reach:
# 1. With the token, in this container's /tmp: the pinned qits CLI is downloaded there (never
#    the copy on the volume), and it writes the pacts there, run from there.
# 2. Without the token (a new process with a clean environment): every file the CLI wrote is
#    checked (names, kinds, sizes) and copied to $QITS_RELEASE_ROOT/state/deployed-pacts/<sha>, which
#    the build reads through QITS_DEPLOYED_PACTS_DIR. A link planted on the way is refused.
# The pacts are data from other repositories: nothing here reads or runs what they hold.
volume=$QITS_RELEASE_ROOT # the root of the volume: the driver sets it, the prologue checks it
qits_refuse() {
  echo "qits-release: $1" >&2
  exit 2
}
repo=${QITS_CI_REPO_NAME:-}
provider=${QITS_PACT_PROVIDER:-$repo}
sha=${QITS_CI_SHA:-}
package=${QITS_ARTIFACTS_CLI_PACKAGE:-}
version=${QITS_ARTIFACTS_CLI_VERSION:-}
case "$repo" in
  '' | [!a-z0-9]* | *[!a-z0-9._-]*) qits_refuse "QITS_CI_REPO_NAME is not a repository name" ;;
esac
case "$provider" in
  '' | [!a-z0-9]* | *[!a-z0-9._-]*) qits_refuse "QITS_PACT_PROVIDER is not a repository name" ;;
esac
case "$sha" in
  *[!0-9a-f]*) qits_refuse "QITS_CI_SHA is not a commit id" ;;
esac
[ "${#sha}" -eq 40 ] || qits_refuse "QITS_CI_SHA is not a commit id"
case "$package" in
  '' | .* | *[!A-Za-z0-9._-]*) qits_refuse "no qits CLI package is configured, and the deployed pacts are fetched with it" ;;
esac
case "$version" in
  '' | .* | *[!A-Za-z0-9._-]*) qits_refuse "no qits CLI version is pinned, and the deployed pacts are fetched with it" ;;
esac
qits_has_token || qits_refuse "this step was given no token, and the deployed pacts are read with one"

# --- 1. With the token: the CLI and its output stay in this container's /tmp. ---
work=$(mktemp -d /tmp/qits-deployed-pacts.XXXXXX)
cd "$work"
url="https://registry.qits.$QITS_DOMAIN/artifacts/daemons/$package/$version"
# curl reads the bearer from a header file, never from its command line (qits-3510).
qits_bearer_header "$work/auth" || qits_refuse "the step's bearer cannot be written to its header file"
# The node mirror first (qits-3986), with no bearer: it adds the node's.
node=$(qits_node_registry)
if [ -n "$node" ] && qits_retry curl -fsSL --connect-timeout 10 --speed-limit 10240 --speed-time 30 \
  -o "$work/qits" "$node/artifacts/daemons/$package/$version"; then
  :
elif ! qits_retry curl -fsSL --connect-timeout 10 --speed-limit 10240 --speed-time 30 \
  -H @"$work/auth" -o "$work/qits" "$url"; then
  echo "qits-release: could not fetch $package $version" >&2
  exit 1
fi
rm -f -- "$work/auth"
chmod 755 "$work/qits"
mkdir "$work/home"
# Each try starts from an empty output, so no half fetch is kept. The qits CLI reads its bearer
# from QITS_TOKEN alone, so that one process, the platform's CLI just fetched, is given it in
# its environment; this shell exports it to nothing else.
fetch_pacts() {
  rm -rf -- "$work/out" && mkdir "$work/out" &&
    QITS_TOKEN="$(qits_token)" HOME="$work/home" "$work/qits" artifacts fetch deployed-pacts --provider "$provider" --out "$work/out"
}
qits_retry fetch_pacts || {
  echo "qits-release: could not fetch the deployed consumers' pacts for $provider, so its build cannot verify them" >&2
  exit 1
}
rm -rf -- "$work/qits" "$work/home"
qits_drop_token

# --- 2. Without the token: check what the CLI wrote, then copy it to the volume. ---
stage2=$(declare -f qits_refuse)'
max_files=1000
max_bytes=33554432
out=$work/out
files=0
entries=$(cd "$out" && find . -mindepth 1) || qits_refuse "the fetched pacts cannot be listed"
while IFS= read -r entry; do
  [ -n "$entry" ] || continue
  p=${entry#./}
  rest=$p
  depth=0
  while :; do
    part=${rest%%/*}
    case "$part" in
      "" | .* | *[!A-Za-z0-9._-]*) qits_refuse "the fetched pacts hold a name qits-release does not take: $p" ;;
    esac
    [ "$part" = "$rest" ] && break
    rest=${rest#*/}
    depth=$((depth + 1))
  done
  if [ -L "$out/$p" ]; then
    qits_refuse "the fetched pacts hold a link: $p"
  fi
  case "$depth" in
    0 | 1) [ -d "$out/$p" ] || qits_refuse "the fetched pacts hold $p, which is no <consumer>/<version> directory" ;;
    *)
      # find lists a directory before what it holds, so nothing deeper is reached.
      [ -f "$out/$p" ] || qits_refuse "the fetched pacts hold $p, which is no file"
      case "${p##*/}" in
        *_"$repo".json) ;;
        *) qits_refuse "the fetched pacts hold $p, which is no pact with $repo" ;;
      esac
      size=$(wc -c < "$out/$p")
      [ "$size" -le "$max_bytes" ] || qits_refuse "the fetched pact $p is larger than 32 MB"
      files=$((files + 1))
      [ "$files" -le "$max_files" ] || qits_refuse "more than $max_files pacts were fetched" ;;
  esac
done <<EOF
$entries
EOF
for d in "$volume" "$volume/state" "$volume/state/deployed-pacts"; do
  [ -L "$d" ] && qits_refuse "$d is a link; a step that ran the repository'"'"'s code may have planted it"
done
mkdir -p -- "$volume/state/deployed-pacts"
dest=$volume/state/deployed-pacts/$sha
rm -rf -- "$dest"
mkdir -- "$dest" || qits_refuse "$dest cannot be made anew"
while IFS= read -r entry; do
  [ -n "$entry" ] || continue
  p=${entry#./}
  if [ -d "$out/$p" ]; then
    mkdir -- "$dest/$p" || qits_refuse "$dest/$p cannot be made"
  else
    cp -- "$out/$p" "$dest/$p" || qits_refuse "$p cannot be copied to the volume"
  fi
done <<EOF
$entries
EOF
rm -rf -- "$work"
echo "qits-release: $files deployed pact(s) of $repo'"'"'s consumers are in $dest"
'
exec env -i PATH="$PATH" LANG=C.UTF-8 volume="$volume" work="$work" repo="$provider" sha="$sha" bash -c "$stage2"
