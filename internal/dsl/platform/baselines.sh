# qits-release: pull baseline blobs referenced by .baselines/<prefix>/**/*.ref
# from ci-baselines before stage artifacts packs @routes/<app>.
#
# Security boundary:
# 1. With the step's token: read only .baselines/<prefix>/**/*.ref as data, extract
#    64-hex sha256 digests, download each unique blob into /tmp, and verify its
#    sha256sum.
# 2. Drop the token, then copy the verified blobs into $QITS_WORKTREE/<path>
#    (refusing a symlink anywhere on the target path).
#
# It runs in the target's preparer (qits-4249), which shows every request's directory: a link the
# repository's code planted on a path it reads or writes would lead into another request's. So no
# directory from the volume's root down to what it touches may be a link. It writes each file from
# inside its directory, entered with qits_into (into.sh), so a link planted while this step runs
# moves no write either (qits-4252).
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
prefix=${QITS_BASELINES_PREFIX:-}
case "$prefix" in
  '' | /* | */ | *..* | *[!A-Za-z0-9._/-]*) qits_refuse "QITS_BASELINES_PREFIX is not a safe relative path" ;;
esac
qits_has_token || qits_refuse "this step was given no token, and baselines are read with one"
qits_no_link "$QITS_RELEASE_ROOT" "${QITS_WORKTREE#"$QITS_RELEASE_ROOT"/}" ||
  qits_refuse "the worktree is reached through a link; a step that ran the repository's code may have planted it"
qits_no_link "$QITS_WORKTREE" ".baselines/$prefix" ||
  qits_refuse "refusing to read baselines through a link: .baselines/$prefix"

if [ ! -d "$QITS_WORKTREE/.baselines/$prefix" ]; then
  echo "qits-release: no .baselines/$prefix directory; nothing to pull"
  exit 0
fi

work=$(mktemp -d /tmp/qits-baselines.XXXXXX)
trap 'rm -rf -- "$work"' EXIT
mkdir -p "$work/blobs"

# Collect <hex>\t<relpath> pairs from .ref files as plain data.
manifest="$work/manifest.tsv"
: > "$manifest"
(
  qits_into "$QITS_RELEASE_ROOT" "$qits_worktree/.baselines" || exit
  find "$prefix" -type f -name '*.ref' -print | LC_ALL=C sort
) > "$work/refs" || qits_refuse "refusing to read baselines through a link: .baselines"
while IFS= read -r ref_rel; do
  [ -n "$ref_rel" ] || continue
  target_rel=${ref_rel%.ref}
  case "$target_rel" in
    '' | /* | *..* | *[!][A-Za-z0-9._/@+-]*) qits_refuse "unsafe baseline path: $target_rel" ;;
  esac
  line=$(head -n 1 "$QITS_WORKTREE/.baselines/$ref_rel" 2>/dev/null || true)
  digest=${line%% *}
  hex=${digest#sha256:}
  case "$hex" in
    *[!0-9a-f]*) qits_refuse "invalid digest in .baselines/$ref_rel" ;;
  esac
  [ "${#hex}" -eq 64 ] || qits_refuse "invalid digest length in .baselines/$ref_rel"
  printf '%s\t%s\n' "$hex" "$target_rel" >> "$manifest"
done < "$work/refs"

# 1. With the token: download each unique blob into /tmp in parallel and verify sha256. curl
# reads the bearer from a header file in /tmp, never from its command line or its environment
# (qits-3510).
qits_bearer_header "$work/auth" || qits_refuse "the step's bearer cannot be written to its header file"
cat > "$work/fetch.sh" <<'FETCH_EOF'
#!/bin/sh
set -eu
hex="$1"
path="/artifacts/api/repositories/ci-baselines/blobs/$hex"
url="https://registry.qits.$QITS_DOMAIN$path"
dst="$WORK_DIR/blobs/$hex"
ok=0
for wait in 0 1 2 4 8 15; do
  [ "$wait" -eq 0 ] || sleep "$wait"
  # The node mirror first (qits-3986), with no bearer: it adds the node's.
  if [ -n "$NODE_REGISTRY" ] && curl -fsSL --connect-timeout 10 --speed-limit 1024 --speed-time 30 \
    -o "$dst" "$NODE_REGISTRY$path"; then
    ok=1
    break
  fi
  if curl -fsSL --connect-timeout 10 --speed-limit 1024 --speed-time 30 \
    -H @"$WORK_DIR/auth" -o "$dst" "$url"; then
    ok=1
    break
  fi
done
if [ "$ok" -ne 1 ]; then
  echo "qits-release: could not fetch baseline blob $hex" >&2
  exit 1
fi
got=$(sha256sum "$dst" | awk '{print $1}')
if [ "$got" != "$hex" ]; then
  echo "qits-release: baseline blob $hex digest mismatch (got $got)" >&2
  exit 1
fi
FETCH_EOF
chmod +x "$work/fetch.sh"
WORK_DIR="$work" cut -f1 "$manifest" | LC_ALL=C sort -u |
  WORK_DIR="$work" NODE_REGISTRY="$(qits_node_registry)" xargs -r -n 1 -P 16 "$work/fetch.sh"
rm -f -- "$work/auth"
qits_drop_token

# 2. Without the token: materialize verified blobs into the worktree.
at=/ # in no directory of the worktree yet
while IFS='	' read -r hex target_rel; do
  [ -n "$hex" ] || continue
  case "$target_rel" in
    */*) dir=${target_rel%/*} ;;
    *) dir= ;;
  esac
  if [ "$dir" != "$at" ]; then
    qits_into "$QITS_RELEASE_ROOT" "$qits_worktree/$dir" make ||
      qits_refuse "refusing to write baseline through symlink: $target_rel"
    at=$dir
  fi
  name=${target_rel##*/}
  [ ! -L "./$name" ] || qits_refuse "refusing to write baseline through symlink: $target_rel"
  # A name that is a link by now is replaced, never followed.
  cp -T --remove-destination -- "$work/blobs/$hex" "./$name"
done < "$manifest"

total=$(wc -l < "$manifest" | tr -d ' ')
echo "qits-release: pulled $total baseline file(s) under $prefix"
