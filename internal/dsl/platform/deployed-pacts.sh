# qits-release: the deployed consumers' pacts of a pact provider, for its build to verify
# (qits-3377). Reading them needs a token, and a build step runs the repository's own code and
# gets none, so this platform step fetches them before the build.
#
# The volume is written by steps that run the repository's own code, so nothing in it is used
# while the step's token is in reach:
# 1. With the token, in this container's /tmp: this service's binary, from the tools image,
#    writes the pacts there (internal/deployedpacts, qits-4715).
# 2. Without the token (a new process with a clean environment): every file it wrote is
#    checked (names, kinds, sizes) and copied to $QITS_RELEASE_ROOT/state/deployed-pacts/<sha>, which
#    the build reads through QITS_DEPLOYED_PACTS_DIR. A link planted on the way is refused.
# The pacts are data from other repositories: nothing here reads or runs what they hold.
#
# The tools image lags this service, so its binary may not know the command yet: then the pinned
# qits CLI fetches the pacts, as before. The setting QITS_RELEASE_DEPLOYED_PACTS_CLI=true asks for
# the CLI. qits-4717 removes both.
#
# QITS_PACT_FORMER_PROVIDERS (contracts.former-providers) are other names the consumers' pacts may
# still give this provider, such as the Java service a Go service replaced. Their pacts are fetched
# too, into the same directory: each file's name says which provider it is for.
volume=$QITS_RELEASE_ROOT # the root of the volume: the driver sets it, the prologue checks it
qits_refuse() {
  echo "qits-release: $1" >&2
  exit 2
}
repo=${QITS_CI_REPO_NAME:-}
provider=${QITS_PACT_PROVIDER:-$repo}
former=${QITS_PACT_FORMER_PROVIDERS:-}
sha=${QITS_CI_SHA:-}
case "$repo" in
  '' | [!a-z0-9]* | *[!a-z0-9._-]*) qits_refuse "QITS_CI_REPO_NAME is not a repository name" ;;
esac
case "$provider" in
  '' | [!a-z0-9]* | *[!a-z0-9._-]*) qits_refuse "QITS_PACT_PROVIDER is not a repository name" ;;
esac
providers=$provider
for name in $former; do
  case "$name" in
    [!a-z0-9]* | *[!a-z0-9._-]*) qits_refuse "QITS_PACT_FORMER_PROVIDERS holds $name, which is not a repository name" ;;
  esac
  case " $providers " in
    *" $name "*) ;;
    *) providers="$providers $name" ;;
  esac
done
case "$sha" in
  *[!0-9a-f]*) qits_refuse "QITS_CI_SHA is not a commit id" ;;
esac
[ "${#sha}" -eq 40 ] || qits_refuse "QITS_CI_SHA is not a commit id"
qits_has_token || qits_refuse "this step was given no token, and the deployed pacts are read with one"

# --- 1. With the token: the pacts stay in this container's /tmp. ---
work=$(mktemp -d /tmp/qits-deployed-pacts.XXXXXX)
cd "$work"
# Each provider name gets its own output, $work/out/<name>.
mkdir "$work/out"
# Whether the image's binary knows the command: given an argument it refuses, and does nothing.
# It is asked with no environment, so with no token.
knows_command() {
  case "$(env -i PATH="$PATH" timeout 20 qits-release-service fetch-deployed-pacts probe 2>&1 || true)" in
    *"fetch-deployed-pacts takes no arguments"*) ;;
    *) return 1 ;;
  esac
}
fetch_with_cli() {
  package=${QITS_ARTIFACTS_CLI_PACKAGE:-}
  version=${QITS_ARTIFACTS_CLI_VERSION:-}
  case "$package" in
    '' | .* | *[!A-Za-z0-9._-]*) qits_refuse "no qits CLI package is configured, and the deployed pacts are fetched with it" ;;
  esac
  case "$version" in
    '' | .* | *[!A-Za-z0-9._-]*) qits_refuse "no qits CLI version is pinned, and the deployed pacts are fetched with it" ;;
  esac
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
  # The qits CLI reads its bearer from QITS_TOKEN alone, so that one process, the platform's CLI
  # just fetched, is given it in its environment; this shell exports it to nothing else.
  for name in $providers; do
    qits_retry cli_pacts "$name" || {
      echo "qits-release: could not fetch the deployed consumers' pacts for $name, so its build cannot verify them" >&2
      exit 1
    }
  done
  rm -rf -- "$work/qits" "$work/home"
}
# Each try starts from an empty output, so no half fetch is kept.
cli_pacts() {
  rm -rf -- "$work/out/$1" && mkdir "$work/out/$1" &&
    QITS_TOKEN="$(qits_token)" HOME="$work/home" "$work/qits" artifacts fetch deployed-pacts --provider "$1" --out "$work/out/$1"
}
if [ "${QITS_RELEASE_DEPLOYED_PACTS_CLI:-}" = true ]; then
  echo "qits-release: the qits CLI fetches the pacts: the setting QITS_RELEASE_DEPLOYED_PACTS_CLI is true" >&2
  fetch_with_cli
elif ! knows_command; then
  echo "qits-release: the qits CLI fetches the pacts: this step's image has no fetch-deployed-pacts yet" >&2
  fetch_with_cli
else
  # It tries again by itself, and says why it failed.
  HOME=$work QITS_DEPLOYED_PACTS_PROVIDERS=$providers QITS_DEPLOYED_PACTS_OUT=$work/out \
    qits-release-service fetch-deployed-pacts || {
    rm -rf -- "$work"
    exit 1
  }
fi
qits_drop_token

# --- 2. Without the token: check what was written, then copy it to the volume. ---
stage2=$(declare -f qits_refuse qits_into qits_into_link)'
max_files=1000
max_bytes=33554432
files=0
for repo in $providers; do
out=$work/out/$repo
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
done
# From inside each directory, which no link planted meanwhile moves (qits_into, qits-4252).
pacts=state/deployed-pacts/$sha
dest=$volume/$pacts
qits_into "$volume" state/deployed-pacts make || qits_refuse "$volume/state/deployed-pacts cannot take the pacts"
rm -rf -- "./$sha"
mkdir -- "./$sha" || qits_refuse "$dest cannot be made anew"
# A consumer version may hold pacts for two of the names: its directory is made once.
for repo in $providers; do
out=$work/out/$repo
entries=$(cd "$out" && find . -mindepth 1) || qits_refuse "the fetched pacts cannot be listed"
while IFS= read -r entry; do
  [ -n "$entry" ] || continue
  p=${entry#./}
  if [ -d "$out/$p" ]; then
    qits_into "$volume" "$pacts/$p" make || qits_refuse "$dest/$p cannot be made"
  else
    qits_into "$volume" "$pacts/${p%/*}" || qits_refuse "$dest/${p%/*} cannot be written"
    # A name that is a link by now is replaced, never followed.
    cp -T --remove-destination -- "$out/$p" "./${p##*/}" || qits_refuse "$p cannot be copied to the volume"
  fi
done <<EOF
$entries
EOF
done
rm -rf -- "$work"
names=$(printf "%s" "$providers" | sed "s/ /, /g")
echo "qits-release: $files deployed pact(s) of $names'"'"'s consumers are in $dest"
'
exec env -i PATH="$PATH" LANG=C.UTF-8 volume="$volume" work="$work" providers="$providers" sha="$sha" bash -c "$stage2"
