# qits-release: the pinned qits CLI, fetched once onto the volume. A step that declares
# qits-cli: true finds it on PATH, also as qits-publish.
#
# The registry answers a read without a bearer with 401, so this step has a token of its own
# (qits-3377), as qits-ci's steps fetch the CLI with their run's token. The volume is written by
# steps that run the repository's own code, so nothing in it is used while the token is in reach:
# 1. With the token, in this container's /tmp: the CLI is downloaded there. Nothing on the
#    volume is read but whether the CLI is there already. curl reads the bearer from a header
#    file there, never from its command line (qits-3510).
# 2. Without the token (a new process with a clean environment): the download is copied onto
#    the volume. A link planted on the way is refused.
volume=$QITS_RELEASE_ROOT # the root of the volume: the driver sets it, the prologue checks it
qits_refuse() {
  echo "qits-release: $1" >&2
  exit 2
}
package=${QITS_ARTIFACTS_CLI_PACKAGE:-}
version=${QITS_ARTIFACTS_CLI_VERSION:-}
case "$package" in
  '') qits_refuse "a step needs the qits CLI, and no qits CLI package is configured" ;;
  .* | *[!A-Za-z0-9._-]*) qits_refuse "the qits CLI package '$package' is not a package name" ;;
esac
case "$version" in
  '') qits_refuse "a step needs the qits CLI, and no qits CLI version is pinned" ;;
  .* | *[!A-Za-z0-9._-]*) qits_refuse "the qits CLI version '$version' is not a version" ;;
esac

# --- 1. With the token: the CLI is downloaded into this container's /tmp. ---
work=
if [ ! -f "$volume/tools/qits/$version/qits" ] || [ ! -x "$volume/tools/qits/$version/qits" ]; then
  qits_has_token || qits_refuse "this step was given no token, and the registry reads the qits CLI with one"
  work=$(mktemp -d /tmp/qits-cli.XXXXXX)
  url="https://registry.qits.$QITS_DOMAIN/artifacts/daemons/$package/$version"
  qits_bearer_header "$work/auth" || qits_refuse "the step's bearer cannot be written to its header file"
  # The node mirror first (qits-3986), with no bearer: it adds the node's. The platform only when
  # the node has no mirror or it cannot answer.
  node=$(qits_node_registry)
  if [ -n "$node" ] && qits_retry curl -fsSL --connect-timeout 10 --speed-limit 10240 --speed-time 30 \
    -o "$work/qits" "$node/artifacts/daemons/$package/$version"; then
    :
  elif ! qits_retry curl -fsSL --connect-timeout 10 --speed-limit 10240 --speed-time 30 \
    -H @"$work/auth" -o "$work/qits" "$url"; then
    rm -rf -- "$work"
    echo "qits-release: could not fetch $package $version" >&2
    exit 1
  fi
  rm -f -- "$work/auth"
fi
qits_drop_token

# --- 2. Without the token: the download goes onto the volume. ---
stage2=$(declare -f qits_refuse qits_into qits_into_link)'
# From inside the directory, which no link planted meanwhile moves (qits_into, qits-4252).
dir=$volume/tools/qits/$version
qits_into "$volume" "tools/qits/$version" make || qits_refuse "$dir is no directory the qits CLI can be put in"
if [ -z "$work" ]; then
  ln -sfnT qits ./qits-publish || qits_refuse "$dir/qits-publish cannot be made"
  echo "qits-release: the qits CLI $version is on the volume"
  exit 0
fi
part=$(mktemp ./qits.part.XXXXXX) || qits_refuse "$dir cannot be written"
# A name that is a link by now is replaced, never followed; the mode comes with the copy.
chmod 755 "$work/qits" && cp -T --remove-destination --preserve=mode -- "$work/qits" "$part" && mv -fT -- "$part" ./qits || {
  rm -f -- "$part"
  qits_refuse "the qits CLI cannot be put in $dir"
}
ln -sfnT qits ./qits-publish || qits_refuse "$dir/qits-publish cannot be made"
rm -rf -- "$work"
echo "qits-release: fetched $package $version"
'
exec env -i PATH="$PATH" LANG=C.UTF-8 volume="$volume" work="$work" package="$package" version="$version" bash -c "$stage2"
