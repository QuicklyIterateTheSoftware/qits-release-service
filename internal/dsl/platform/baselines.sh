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

# 1. With the token: download each unique blob into /tmp and verify its sha256. A curl per blob
# looked the host up and shook hands once per picture, thousands of times a step, and flooded the
# platform's resolver (qits-5359): so one curl fetches every blob still missing, --parallel, on
# one name lookup and a few connections. The node mirror first (qits-3986), with no bearer: it
# adds the node's; then the registry, whose bearer curl reads from a header file in /tmp, never
# from its command line, its environment or its list (qits-3510).
qits_bearer_header "$work/auth" || qits_refuse "the step's bearer cannot be written to its header file"
blobs_path=/artifacts/api/repositories/ci-baselines/blobs
node=$(qits_node_registry)
case "$node" in
  *'"'* | *'\'*) qits_refuse "the node mirror's address cannot go into curl's list" ;;
esac
cut -f1 "$manifest" | LC_ALL=C sort -u > "$work/digests"
: > "$work/from-node"
: > "$work/from-registry"
# qits_baselines_missing writes the digests with no verified blob yet to $work/missing.
qits_baselines_missing() {
  LC_ALL=C sort -u "$work/from-node" "$work/from-registry" > "$work/verified"
  LC_ALL=C comm -23 "$work/digests" "$work/verified" > "$work/missing"
}
# qits_baselines_fetch BASE SOURCE [CURL-OPTION...] fetches every missing blob from BASE in one
# curl, then hashes what it wrote, many files a sha256sum. A failed transfer leaves no file
# (--remove-on-error) and only makes curl's status non-zero: what is missing after it is what
# counts. A blob that is not what its name says fails the step at once. curl 7.88 draws its
# parallel progress meter despite -s, so --no-progress-meter keeps it out of the log.
# --http1.1: over HTTP/2 curl puts every transfer on one connection, and through the platform's
# gateway that fetched about 10 blobs a second, 2,589 in 7 to 8 minutes (measured 2026-12-26).
# HTTP/1.1 keeps 16 connections, about 80 a second, and still looks the name up only when it opens
# one (qits-5359).
# --speed-limit 1024 --speed-time 30 aborts a transfer that is silent for 30 s; "$@" comes after
# it, and curl takes the last value of a repeated option, so a caller can pass its own --speed-time.
qits_baselines_fetch() {
  qits_bf_base=$1
  qits_bf_from=$2
  shift 2
  while IFS= read -r hex; do
    printf 'url = "%s%s/%s"\noutput = "%s/blobs/%s"\n' "$qits_bf_base" "$blobs_path" "$hex" "$work" "$hex"
  done < "$work/missing" > "$work/list"
  curl --parallel --parallel-max 16 --http1.1 -fsSL --connect-timeout 10 --speed-limit 1024 --speed-time 30 \
    --no-progress-meter --remove-on-error "$@" -K "$work/list" || true
  while IFS= read -r hex; do
    [ ! -f "$work/blobs/$hex" ] || printf '%s\n' "$hex"
  done < "$work/missing" > "$work/written"
  [ -s "$work/written" ] || return 0
  (cd "$work/blobs" && xargs -r sha256sum --) < "$work/written" > "$work/sums" ||
    qits_refuse "the fetched baseline blobs cannot be hashed"
  while read -r got hex; do
    if [ "$got" != "$hex" ]; then
      echo "qits-release: baseline blob $hex digest mismatch (got $got)" >&2
      exit 1
    fi
    printf '%s\n' "$hex" >> "$work/from-$qits_bf_from"
  done < "$work/sums"
}
qits_baselines_missing
for wait in now ${QITS_BASELINES_DELAYS-1 2 4 8 15}; do
  [ -s "$work/missing" ] || break
  [ "$wait" = now ] || sleep "$wait"
  if [ -n "$node" ]; then
    # The mirror is download-then-serve: on a miss the first byte comes only after the whole file
    # reached it, which takes minutes through the gateway, so wait longer than 30 s (qits-5360).
    qits_baselines_fetch "$node" node --speed-time 300
    qits_baselines_missing
    [ -s "$work/missing" ] || break
  fi
  qits_baselines_fetch "https://registry.qits.$QITS_DOMAIN" registry -H @"$work/auth"
  qits_baselines_missing
done
if [ -s "$work/missing" ]; then
  while IFS= read -r hex; do
    echo "qits-release: could not fetch baseline blob $hex" >&2
  done < "$work/missing"
  exit 1
fi
echo "qits-release: $(wc -l < "$work/from-node" | tr -d ' ') baseline blob(s) from the node mirror," \
  "$(wc -l < "$work/from-registry" | tr -d ' ') from the registry"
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
