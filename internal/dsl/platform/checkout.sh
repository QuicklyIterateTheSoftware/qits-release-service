# qits-release: the worktree $QITS_WORKTREE at $QITS_CI_SHA of $QITS_CI_BRANCH (qits-3376).
# The volume holds one object store, /workspace/git. Every worktree shares it, so only the
# first step of a request downloads the repository; every later one fetches only the objects
# the store lacks. Nothing is cleaned: build output and installed packages stay.
#
# The volume is also written by steps that run the repository's own code, so nothing in it is
# trusted while the step's token is in reach:
# 1. With the token, git fetches into a new repository in this container's /tmp. It reads the
#    store's objects as data (an alternate) and runs nothing from the volume: no config, no
#    hook, no attribute, no alternate's git. The new packs are then copied into the store.
#    Where the runner names the node's git mirror (QITS_NODE_GIT_URL, qits-3377), git first
#    fetches most objects from there, in a process of its own with a clean environment: no
#    token, no credential helper, no redirect, every object checked (fsck). The githost fetch
#    that follows sends only what the mirror lacked, and stays the source of truth: the commit
#    checked out must lie in the history of the branch the githost names, else the mirror's
#    objects are dropped. A mirror that is down, slow, wrong or absent costs only time.
# 2. Without the token (a new process with a clean environment), the store and the worktrees'
#    links to it are checked against what qits-release writes. A difference is put back and
#    the step stops with exit 3; else the worktree moves. Every git call runs with hooks,
#    fsmonitor, ssh, the file and ext protocols and every credential helper off.
# Every input comes from the environment and is checked here before git sees it.
volume=/workspace
qits_refuse() {
  echo "qits-release: $1" >&2
  exit 2
}
url=${QITS_CI_REPOSITORY_URL:-}
branch=${QITS_CI_BRANCH:-}
sha=${QITS_CI_SHA:-}
wt=${QITS_WORKTREE:-}
node_git=${QITS_NODE_GIT_URL:-}

case "$url" in
  https://?*) ;;
  *) qits_refuse "QITS_CI_REPOSITORY_URL is not an https:// address" ;;
esac
case "${url#https://}" in
  *[!A-Za-z0-9._~:/%-]* | *//* | */./* | */../* | */. | */..)
    qits_refuse "QITS_CI_REPOSITORY_URL holds what a githost address never holds" ;;
esac

case "$branch" in
  '' | [!A-Za-z0-9]* | */ | *. | *.lock | *.lock/* | *..* | *//* | */.* | *[!A-Za-z0-9._/-]*)
    qits_refuse "QITS_CI_BRANCH is not a branch name this checkout takes" ;;
esac
[ "${#branch}" -le 255 ] || qits_refuse "QITS_CI_BRANCH is longer than 255 characters"

case "$sha" in
  *[!0-9a-f]*) qits_refuse "QITS_CI_SHA is not a commit id" ;;
esac
[ "${#sha}" -eq 40 ] || qits_refuse "QITS_CI_SHA is not a commit id"

case "$wt" in
  "$volume"/fold) name=fold ;;
  "$volume"/src/* | "$volume"/auto/*) name=${wt#"$volume"/*/} ;;
  *) qits_refuse "QITS_WORKTREE is not a worktree of the volume" ;;
esac
case "$name" in
  '' | .* | *..* | *.lock | *[!A-Za-z0-9._-]*) qits_refuse "QITS_WORKTREE is not a worktree of the volume" ;;
esac

git_dir=$volume/git
rel=${wt#"$volume"/}
ref=refs/qits/worktrees/$rel

# The node's git mirror, only as the runner sets it: http://<IPv4>:<port>/git/ on one line, the
# lease network's gateway. Any other value is ignored, never used. The repository is the same
# <project>/<name> under it as under the githost's /git/.
qits_mirror_url=
qits_nl=$(printf '\nx')
qits_nl=${qits_nl%x}
if [ -n "$node_git" ]; then
  repo_path=${url#https://*/}
  case "$node_git" in
    *"$qits_nl"*) ;;
    *)
      case "$repo_path" in
        git/*/*/*) ;;
        git/?*/?*)
          if printf '%s\n' "$node_git" | LC_ALL=C grep -Eqx 'http://[0-9]{1,3}(\.[0-9]{1,3}){3}:[0-9]{1,5}/git/?'; then
            qits_mirror_url=${node_git%/}/${repo_path#git/}
          fi ;;
      esac ;;
  esac
  [ -n "$qits_mirror_url" ] || echo "qits-release: QITS_NODE_GIT_URL is no node mirror address; fetching from the git host alone"
fi
# How long the mirror may take in all, and how long it may stall, in seconds.
qits_mirror_seconds=120
qits_mirror_stall=10

# The only git configuration any git call here reads: none from the system, the user or the
# environment, hooks and fsmonitor off, https only, every credential helper cleared.
# The step's credential helper (the prologue's) is named on the fetch alone.
qits_git_helper=
[ -x /tmp/qits-git-credential ] && [ -n "${qits_githost:-}" ] && qits_git_helper=/tmp/qits-git-credential
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0
unset GIT_CONFIG_PARAMETERS GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0 GIT_ASKPASS SSH_ASKPASS GIT_SSH GIT_SSH_COMMAND GIT_PROXY_COMMAND GIT_EXEC_PATH GIT_DIR GIT_WORK_TREE \
  GIT_COMMON_DIR GIT_INDEX_FILE GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES GIT_TEMPLATE_DIR GIT_CONFIG \
  GIT_EXTERNAL_DIFF GIT_PAGER GIT_EDITOR
qits_git() {
  git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c core.sshCommand=false \
    -c protocol.allow=never -c protocol.https.allow=always -c protocol.file.allow=never -c protocol.ext.allow=never \
    -c core.alternateRefsCommand=true -c credential.helper= -c gc.auto=0 -c maintenance.auto=false \
    -c fetch.unpackLimit=1 -c transfer.unpackLimit=1 -c core.symlinks=true "$@"
}

# What qits-release writes into the store, and nothing else.
qits_store_config='[core]
	repositoryformatversion = 0
	filemode = true
	bare = true
[gc]
	auto = 0
[maintenance]
	auto = false'
qits_store_head='ref: refs/heads/qits-none'

# qits_trust checks the store and every worktree's link to it against what qits-release
# writes, and puts back what differs. It answers 1 when anything differed.
qits_trust() {
  changed=
  qits_changed() {
    echo "qits-release: the object store on the volume was changed by something other than qits-release: $1; it is put back" >&2
    changed=1
  }
  [ "$(cat -- "$git_dir/config" 2>/dev/null)" = "$qits_store_config" ] ||
    { qits_changed "its config"; printf '%s\n' "$qits_store_config" > "$git_dir/config"; }
  [ "$(cat -- "$git_dir/HEAD" 2>/dev/null)" = "$qits_store_head" ] ||
    { qits_changed "its HEAD"; printf '%s\n' "$qits_store_head" > "$git_dir/HEAD"; }
  for entry in "$git_dir"/* "$git_dir"/.[!.]* "$git_dir"/..?*; do
    [ -e "$entry" ] || [ -L "$entry" ] || continue
    case "${entry##*/}" in
      HEAD | config | objects | refs | worktrees | packed-refs) [ ! -L "$entry" ] && continue ;;
      # git's own lock files, made while a step beside this one runs git: data, never read as
      # configuration or run.
      *.lock) [ -f "$entry" ] && [ ! -L "$entry" ] && continue ;;
    esac
    qits_changed "${entry##*/}"
    rm -rf -- "$entry"
  done
  for entry in "$git_dir/objects/info/alternates" "$git_dir/objects/info/http-alternates"; do
    if [ -e "$entry" ] || [ -L "$entry" ]; then
      qits_changed "objects/info/${entry##*/}"
      rm -f -- "$entry"
    fi
  done
  for admin in "$git_dir"/worktrees/*; do
    [ -e "$admin" ] || [ -L "$admin" ] || continue
    n=${admin##*/}
    bad=
    [ -d "$admin" ] && [ ! -L "$admin" ] || bad="worktrees/$n is no directory"
    if [ -z "$bad" ]; then
      for entry in "$admin"/* "$admin"/.[!.]* "$admin"/..?*; do
        [ -e "$entry" ] || [ -L "$entry" ] || continue
        case "${entry##*/}" in
          gitdir | commondir | HEAD | index | ORIG_HEAD | logs | refs) [ ! -L "$entry" ] && continue ;;
          locked | *.lock) [ -f "$entry" ] && [ ! -L "$entry" ] && continue ;;
        esac
        bad="worktrees/$n/${entry##*/}"
      done
    fi
    gitdir=$(cat -- "$admin/gitdir" 2>/dev/null)
    if [ -z "$bad" ]; then
      [ "$(cat -- "$admin/commondir" 2>/dev/null)" = "../.." ] || bad="worktrees/$n/commondir"
      case "$gitdir" in
        "$volume"/fold/.git | "$volume"/src/*/.git | "$volume"/auto/*/.git) ;;
        *) bad="worktrees/$n/gitdir" ;;
      esac
      case "${gitdir#"$volume"/}" in
        */*/*/.git | *..* | *[!A-Za-z0-9._/-]*) bad="worktrees/$n/gitdir" ;;
      esac
    fi
    if [ -z "$bad" ]; then
      link=${gitdir%/.git}/.git
      if [ -e "$link" ] || [ -L "$link" ]; then
        [ -f "$link" ] && [ ! -L "$link" ] && [ "$(cat -- "$link")" = "gitdir: $admin" ] || bad="the .git of ${gitdir%/.git}"
      fi
    fi
    if [ -n "$bad" ]; then
      qits_changed "$bad"
      case "$gitdir" in
        "$volume"/*/.git) rm -rf -- "${gitdir%/.git}/.git" ;;
      esac
      rm -rf -- "$admin"
    fi
  done
  # The worktree this step moves: its .git is a link qits-release wrote, or not there.
  if [ -e "$wt/.git" ] || [ -L "$wt/.git" ]; then
    case "$(cat -- "$wt/.git" 2>/dev/null)" in
      "gitdir: $git_dir/worktrees/"*)
        admin=$(sed -n 's/^gitdir: //p' "$wt/.git")
        { [ -f "$wt/.git" ] && [ ! -L "$wt/.git" ] && [ -d "$admin" ] &&
          [ "$(cat -- "$admin/gitdir" 2>/dev/null)" = "$wt/.git" ]; } ||
          { qits_changed "the .git of $wt"; rm -rf -- "$wt/.git"; } ;;
      *) qits_changed "the .git of $wt"; rm -rf -- "$wt/.git" ;;
    esac
  fi
  [ -z "$changed" ]
}

# --- 1. With the token: fetch into a repository of this container, then copy the packs. ---
# qits-release runs one step that writes the store per request at a time (internal/checkout,
# writesStore): the first checkout makes the store and fetches the history, the next fetches only
# what it lacks, and one step's check of the store never meets another's worktree half made.
# Here a lock is only a belt for a step started by hand beside another: flock(1) on a file of the
# volume, held through both stages (the descriptor outlives the exec into stage 2) and let go when
# the step ends. Repository code can hold that file too, so the wait is bounded: after
# $qits_store_wait seconds the step stops with a reason rather than hang. Nothing here removes
# a lock; a stale one is simply not held by anyone.
qits_store_wait=120
made=
flock_file=$volume/.store.flock
if ! command -v flock > /dev/null 2>&1; then
  :
elif [ -L "$flock_file" ] || { [ -e "$flock_file" ] && [ ! -f "$flock_file" ]; }; then
  echo "qits-release: $flock_file is no plain file; this step takes no lock, qits-release orders the steps"
else
  exec 9>> "$flock_file" || exit 1
  if ! flock -n 9; then
    echo "qits-release: another step holds the object store; waiting up to $qits_store_wait seconds"
    flock -w "$qits_store_wait" 9 ||
      qits_refuse "the object store stayed held for $qits_store_wait seconds; something on the volume holds $flock_file"
  fi
fi
if [ ! -f "$git_dir/HEAD" ]; then
  echo "qits-release: making the request's object store; this is its only full download"
  mkdir -p "$git_dir/objects/pack" "$git_dir/objects/info" "$git_dir/refs/heads" "$git_dir/refs/qits" || exit 1
  printf '%s\n' "$qits_store_config" > "$git_dir/config"
  printf '%s\n' "$qits_store_head" > "$git_dir/HEAD"
  made=1
fi
[ -n "$made" ] || echo "qits-release: fetching only what the object store lacks"

fetch=/tmp/qits-fetch
rm -rf -- "$fetch"
qits_git init --quiet --bare --template= -- "$fetch" || exit 1
mkdir -p -- "$fetch/objects/info"
printf '%s\n' "$git_dir/objects" > "$fetch/objects/info/alternates"
# What the store has, so the githost sends only the rest: the worktrees' refs, read as text.
n=0
# One path per line, never word-split or globbed: a ref's name is the volume's.
find "$git_dir/refs/qits" -type f 2>/dev/null | head -n 100 > "$fetch/have-refs"
while IFS= read -r have; do
  have=$(head -c 40 -- "$have" 2>/dev/null)
  case "$have" in
    *[!0-9a-f]*) continue ;;
  esac
  [ "${#have}" -eq 40 ] || continue
  qits_git -C "$fetch" cat-file -e "$have^{commit}" 2>/dev/null || continue
  n=$((n + 1))
  qits_git -C "$fetch" update-ref "refs/have/$n" "$have"
done < "$fetch/have-refs"

# The node's mirror first, into a repository of its own in /tmp, so a fetch that is cut off
# leaves nothing the githost fetch reads. It runs in a clean environment (env -i): no
# QITS_TOKEN, no GIT_CONFIG_* naming the helper, every credential helper cleared, http allowed
# for this call alone, no redirect followed, and every object it receives checked.
mirror=/tmp/qits-mirror
mirrored=
qits_mirror_git() {
  qits_mirror_timeout=
  command -v timeout > /dev/null 2>&1 && qits_mirror_timeout="timeout $qits_mirror_seconds"
  # shellcheck disable=SC2086 # the timeout prefix is two words or none
  env -i PATH="$PATH" HOME="$HOME" LANG=C.UTF-8 GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0 \
    $qits_mirror_timeout bash -c "$(declare -f qits_git)"'
exec 9>&-
qits_git -c protocol.http.allow=always -c http.followRedirects=false -c fetch.fsckObjects=true \
  -c transfer.fsckObjects=true -c http.lowSpeedLimit=1000 -c "http.lowSpeedTime=$0" "$@"' "$qits_mirror_stall" "$@"
}
if [ -n "$qits_mirror_url" ]; then
  rm -rf -- "$mirror"
  if qits_git init --quiet --bare --template= -- "$mirror"; then
    mkdir -p -- "$mirror/objects/info"
    printf '%s\n' "$git_dir/objects" > "$mirror/objects/info/alternates"
    qits_git -C "$fetch" for-each-ref --format='%(objectname)' refs/have/ |
      while read -r have; do qits_git -C "$mirror" update-ref "refs/have/${have}" "$have"; done
    # The worktree's branch where the mirror has it, else its default branch, which holds most of
    # the history a fold or a ticket branch shares.
    mirror_from=
    if mirror_refs=$(qits_mirror_git -C "$mirror" ls-remote -- "$qits_mirror_url" "refs/heads/$branch" HEAD 2>&1); then
      if printf '%s\n' "$mirror_refs" | awk -v r="refs/heads/$branch" '$2 == r { f = 1 } END { exit !f }'; then
        mirror_from=refs/heads/$branch
      elif printf '%s\n' "$mirror_refs" | awk '$2 == "HEAD" { f = 1 } END { exit !f }'; then
        mirror_from=HEAD
      else
        echo "qits-release: the node mirror has neither $branch nor a default branch of ${qits_mirror_url##*/git/}; fetching from the git host alone"
      fi
    else
      printf '%s\n' "$mirror_refs" | tail -n 3
      echo "qits-release: the node mirror did not answer for ${qits_mirror_url##*/git/}; fetching from the git host alone"
    fi
    if [ -z "$mirror_from" ]; then
      :
    elif qits_mirror_git -C "$mirror" fetch --quiet --no-tags --no-write-fetch-head -- "$qits_mirror_url" "+$mirror_from:refs/mirror" 2>&1 &&
      mirror_tip=$(qits_git -C "$mirror" rev-parse --verify --quiet "refs/mirror^{commit}"); then
      mirrored=1
      printf '%s\n%s\n' "$git_dir/objects" "$mirror/objects" > "$fetch/objects/info/alternates"
      qits_git -C "$fetch" update-ref refs/have/mirror "$mirror_tip"
    else
      echo "qits-release: the node mirror did not serve ${qits_mirror_url##*/git/} in time or in order; fetching from the git host alone"
    fi
  fi
fi
qits_objects() {
  qits_git -C "$1" count-objects -v 2>/dev/null | sed -n 's/^in-pack: //p'
}

qits_git -C "$fetch" -c "credential.https://${qits_githost:-none}.helper=${qits_git_helper:-}" \
  fetch --quiet --no-tags --no-write-fetch-head -- "$url" "+refs/heads/$branch:refs/fetched" || exit 1
if [ -n "$mirrored" ] && ! qits_git -C "$fetch" merge-base --is-ancestor "$sha" refs/fetched 2>/dev/null; then
  # The githost's branch does not lead to the commit: the mirror may not answer for it. Its
  # objects go, and the commit comes from what the githost serves, as without a mirror.
  echo "qits-release: $sha is not in the history the git host names for $branch; the node mirror's objects are not used"
  mirrored=
  qits_git -C "$fetch" update-ref -d refs/have/mirror
  qits_git -C "$fetch" update-ref -d refs/fetched
  printf '%s\n' "$git_dir/objects" > "$fetch/objects/info/alternates"
  rm -rf -- "$mirror"
fi
if [ -n "$mirrored" ]; then
  echo "qits-release: fetched $(qits_objects "$mirror") objects from the node mirror, then $(qits_objects "$fetch") from the git host"
fi
if ! qits_git -C "$fetch" cat-file -e "$sha^{commit}" 2>/dev/null; then
  echo "qits-release: $branch moved past $sha; fetching the commit itself"
  qits_git -C "$fetch" -c "credential.https://${qits_githost:-none}.helper=${qits_git_helper:-}" \
    fetch --quiet --no-tags --no-write-fetch-head -- "$url" "$sha" ||
    qits_refuse "the githost no longer has $sha of $branch; a newer move checks out its new commit"
fi
# A pack's name is the hash of its content: one the store has already (a checkout beside this
# one fetched the same objects) is not copied again. The index goes last, so git never sees a
# pack whose index is half written. The mirror's packs go along only when the githost's branch
# led to the commit through them.
qits_packs="$fetch/objects/pack/pack-*.idx"
[ -z "$mirrored" ] || qits_packs="$qits_packs $mirror/objects/pack/pack-*.idx"
# shellcheck disable=SC2086 # two globs, each path without a space
for idx in $qits_packs; do
  [ -f "$idx" ] || continue
  pack=${idx%.idx}.pack
  base=${pack##*/}
  base=${base%.pack}
  into=$git_dir/objects/pack
  [ -f "$into/$base.idx" ] && continue
  cp -- "$pack" "$into/.$base.pack.$$" && mv -f -- "$into/.$base.pack.$$" "$into/$base.pack" &&
    cp -- "$idx" "$into/.$base.idx.$$" && mv -f -- "$into/.$base.idx.$$" "$into/$base.idx" || exit 1
done
rm -rf -- "$fetch" "$mirror"

# --- 2. Without the token: check the store, then move the worktree. ---
stage2=$(declare -f qits_refuse qits_git qits_trust)'
qits_trust || exit 3
qits_git -C "$git_dir" cat-file -e "$sha^{commit}" || qits_refuse "the store lacks $sha after the fetch"
qits_git -C "$git_dir" update-ref "$ref" "$sha"
cd "$volume"
if [ -e "$wt/.git" ]; then
  qits_git -C "$wt" checkout --quiet --force --detach "$sha" --
else
  qits_git -C "$git_dir" worktree prune
  if [ -d "$wt" ] && [ -n "$(ls -A -- "$wt")" ]; then
    echo "qits-release: $wt holds files but no worktree; it is made anew"
    rm -rf -- "$wt"
  fi
  qits_git -C "$git_dir" worktree add --quiet --detach -- "$wt" "$sha"
fi
head=$(qits_git -C "$wt" rev-parse HEAD)
[ "$head" = "$sha" ] || qits_refuse "$wt is at $head after the checkout, not at $sha"
qits_trust || exit 3
echo "qits-release: $wt is at $sha ($branch)"
'
exec env -i PATH="$PATH" HOME="$HOME" LANG=C.UTF-8 GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0 \
  volume="$volume" git_dir="$git_dir" wt="$wt" sha="$sha" branch="$branch" ref="$ref" \
  qits_store_config="$qits_store_config" qits_store_head="$qits_store_head" \
  bash -c "$stage2"
