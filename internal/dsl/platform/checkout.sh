# qits-release: the worktree $QITS_WORKTREE at $QITS_CI_SHA of $QITS_CI_BRANCH (qits-3376).
# The volume holds one object store, $QITS_RELEASE_ROOT/git. Every worktree shares it, so only the
# first step of a request downloads the repository; every later one fetches only the objects
# the store lacks. A worktree that moves to another commit keeps its installed packages
# (node_modules, which a dependency step skipped for an unchanged lockfile relies on) and nothing
# else it does not track: build output of the old commit (target/, build/, dist/, compiled tests
# whose sources the new commit no longer has) is removed, so a step runs only what its commit
# holds (qits-3960). The shared caches live outside the worktree ($QITS_RELEASE_ROOT/cache) and
# stay. A move to the commit the worktree is at (a rerun) removes nothing.
#
# When the keeper makes a request's directory it hardlinks the bare object store from the node's
# git mirror (qits-5405), so the store already holds the repository's packs and never writes
# objects/info/alternates. When a commit is not yet in the store and the preparer mounts the node
# mirror read-only at /qits-node-git/<project id>/<name>.git/objects (qits-6037), git fetches
# from the local mirror's objects directory first through a clean temporary bare repository, and
# only falls back to the githost (sending only the delta) when the mirror lacks the commit.
# Nothing is ever written to the mirror.
#
# The token reaches git only through the prologue's credential helper, never a command line or
# a file of the volume. qits-release runs one step that writes a request's store at a time
# (internal/checkout, writesStore), so no lock is taken on the volume but the one that makes
# the store. Only the preparer writes the store: a request's own container mounts it
# read-only (qits-3510).
#
# The worktree itself is written by steps that run the repository's code. So git never learns from it
# where its repository is (qits-4251): it is given the worktree's own git directory in the store, as
# the store names it, and a .git that is not the plain file naming that directory is written anew.
# A .git left there could name a repository whose configuration runs a command. And a process a build
# left may still swap directories there (qits-4252): this step enters the worktree through no link
# (qits_into), works on it from inside, by names alone, and git writes nothing outside it (within.sh).
volume=$QITS_RELEASE_ROOT # the root of the volume: the driver sets it, the prologue checks it
qits_refuse() {
  echo "qits-release: $1" >&2
  exit 2
}
url=${QITS_CI_REPOSITORY_URL:-}
branch=${QITS_CI_BRANCH:-}
sha=${QITS_CI_SHA:-}
wt=${QITS_WORKTREE:-}
project_id=${QITS_CI_PROJECT_ID:-}
repo_name=${QITS_CI_REPO_NAME:-}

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
  "$volume"/src/* | "$volume"/auto/* | "$volume"/rel/*) name=${wt#"$volume"/*/} ;;
  *) qits_refuse "QITS_WORKTREE is not a worktree of the volume" ;;
esac
case "$name" in
  '' | .* | *..* | *.lock | *[!A-Za-z0-9._-]*) qits_refuse "QITS_WORKTREE is not a worktree of the volume" ;;
esac

git_dir=$volume/git
rel=${wt#"$volume"/}
ref=refs/qits/worktrees/$rel
fetched=refs/qits/fetched/$rel

# The node mirror's objects of this repository (qits-5405, qits-6037), read where the preparer
# mounts the node git mirror read-only at /qits-node-git/<project id>/<name>.git/objects. Only
# its objects directory is read, through a clean bare repository made here: never mirror
# configuration, hooks or alternates.
qits_mirror_root=/qits-node-git
qits_mirror_repo=
qits_mirror_objects=
case "$project_id" in
  *[!0-9a-f-]*) ;;
  ????????-????-????-????-????????????)
    case "$repo_name" in
      '' | .* | *..* | *[!A-Za-z0-9._-]*) ;;
      *)
        qits_mirror_repo=$qits_mirror_root/$project_id/$repo_name.git
        if [ "${#repo_name}" -le 100 ] && [ ! -L "$qits_mirror_root/$project_id" ] &&
          [ ! -L "$qits_mirror_repo" ] && [ -d "$qits_mirror_repo/objects" ] &&
          [ ! -L "$qits_mirror_repo/objects" ]; then
          qits_mirror_objects=$qits_mirror_repo/objects
        fi ;;
    esac ;;
esac

# No configuration from the system or the user; the store never collects garbage; every pack is
# kept as it comes; no credential helper but the step's own, which is named on the githost's
# fetches alone.
qits_git_helper=
[ -n "${QITS_STEP_TMP:-}" ] && [ -x "$QITS_STEP_TMP/git-credential" ] && [ -n "${qits_githost:-}" ] && qits_git_helper="$QITS_STEP_TMP/git-credential"
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0
qits_git_by= # what runs git: nothing, or qits_within with its directories
qits_git() {
  $qits_git_by git -c credential.helper= -c gc.auto=0 -c maintenance.auto=false -c fetch.unpackLimit=1 \
    -c transfer.unpackLimit=1 -c safe.directory='*' -c core.hooksPath=/dev/null -c core.fsmonitor=false "$@"
}
# git in the worktree this step stands in, with its own git directory (qits_admin_dir) and the store,
# and never what its .git names. It writes in these two directories alone.
qits_wt_git() (
  export GIT_COMMON_DIR="$git_dir"
  qits_git_by="qits_within . $qits_admin --" # neither holds a space (the prologue checks the root)
  qits_git --git-dir="$qits_admin" --work-tree=. "$@"
)
# The git directory the store keeps for $wt, into $qits_admin; empty when it keeps none.
qits_admin_dir() {
  qits_admin=
  qits_root=$(cd -- "$volume" && pwd -P) || return 1
  for qits_d in "$git_dir"/worktrees/*; do
    [ -d "$qits_d" ] && [ ! -L "$qits_d" ] && [ -f "$qits_d/gitdir" ] && [ ! -L "$qits_d/gitdir" ] || continue
    case "$(head -c 4096 -- "$qits_d/gitdir")" in
      "$wt/.git" | "$qits_root/$rel/.git") qits_admin=$qits_d ;;
    esac
  done
}
# The githost's fetches.
qits_githost_git() {
  qits_git -c "credential.https://${qits_githost:-none}.helper=${qits_git_helper:-}" "$@"
}

# --- The store. ---
# A store is made once it holds a HEAD. Its directory alone says nothing: the runner makes it
# empty with a request's lease, to mount it read-only there (qits-3510).
if [ ! -e "$git_dir/HEAD" ]; then
  echo "qits-release: making the request's object store; this is its only full download"
  # A checkout beside this one may be making it too: the one that makes the lock, under the
  # request's state/, makes the store, and the other waits for it. A lock a killed checkout
  # left is waited out once, then the store is made all the same.
  qits_into "$volume" state make || exit
  lock=./git-store.lock
  if mkdir -- "$lock" 2> /dev/null; then
    locked=1
  else
    locked=
    n=0
    while [ ! -e "$git_dir/HEAD" ] && [ "$n" -lt 30 ]; do
      sleep 1
      n=$((n + 1))
    done
  fi
  if [ ! -e "$git_dir/HEAD" ]; then
    qits_git init --quiet --bare --template= -- "$git_dir" &&
      qits_git -C "$git_dir" config gc.auto 0 && qits_git -C "$git_dir" config maintenance.auto false || {
      [ -z "$locked" ] || rmdir -- "$lock"
      exit 1
    }
  fi
  if [ -n "$locked" ]; then
    rmdir -- "$lock"
  elif [ "$n" -ge 30 ] && rmdir -- "$lock" 2> /dev/null; then
    echo "qits-release: a checkout left the store's lock behind; it is removed"
  fi
  cd -- "$volume"
else
  echo "qits-release: fetching only what the object store lacks"
fi

# --- A shallow store (qits-5087). ---
# The release commit step leaves one where it met an empty store without a linked mirror: the
# fold and its parents alone. A release needs no more, and of main only its files (check migration
# versions). Every other worktree gets the whole history here, as from any checkout.
deepen=
main_depth=
if [ -s "$git_dir/shallow" ]; then
  rm -f -- "$git_dir/shallow.lock" # one step writes the store at a time: a killed fetch left it
  if [ -n "${QITS_VERSION:-}" ]; then
    main_depth=--depth=1
  else
    echo "qits-release: the object store holds the last commits alone; fetching the history too"
    deepen=--unshallow
  fi
fi

# --- Local mirror first (qits-5405, qits-6037). ---
# If the store already holds $sha and does not need --unshallow, skip fetching $branch.
# Otherwise try the node mirror's objects through a clean temporary bare repository first
# before asking the githost.
if [ -n "$qits_mirror_objects" ] &&
  { [ -n "$deepen" ] || ! qits_git -C "$git_dir" cat-file -e "$sha^{commit}" 2>/dev/null; }; then
  mirror_tmp=${QITS_STEP_TMP:?the prologue makes no step directory}/mirror-fetch
  rm -rf -- "$mirror_tmp"
  if qits_git init --quiet --bare --template= -- "$mirror_tmp"; then
    rm -rf -- "$mirror_tmp/objects"
    ln -s -- "$qits_mirror_objects" "$mirror_tmp/objects" # git only reads there
    if qits_git -C "$mirror_tmp" cat-file -e "$sha^{commit}" 2>/dev/null &&
      qits_git -C "$mirror_tmp" update-ref refs/qits/pin "$sha" 2>/dev/null; then
      # shellcheck disable=SC2086 # --unshallow or nothing
      if qits_git -C "$git_dir" -c protocol.file.allow=always fetch --quiet --no-tags --no-write-fetch-head $deepen \
        --upload-pack=git-upload-pack -- "$mirror_tmp" "refs/qits/pin:$fetched" 2>/dev/null; then
        [ -s "$git_dir/shallow" ] || deepen=
        if [ -z "$deepen" ] && qits_git -C "$git_dir" cat-file -e "$sha^{commit}" 2>/dev/null; then
          echo "qits-release: fetched $sha from the node mirror"
        fi
      fi
    fi
  fi
  rm -rf -- "$mirror_tmp"
fi

# --- The githost, with the token. ---
if [ -n "$deepen" ] || ! qits_git -C "$git_dir" cat-file -e "$sha^{commit}" 2>/dev/null; then
  # shellcheck disable=SC2086 # --unshallow or nothing
  qits_retry qits_githost_git -C "$git_dir" fetch --quiet --no-tags --no-write-fetch-head $deepen -- "$url" "+refs/heads/$branch:$fetched" || exit 1
fi
if [ -n "${QITS_VERSION:-}" ]; then
  # shellcheck disable=SC2086 # --depth=1 or nothing
  qits_retry qits_githost_git -C "$git_dir" fetch --quiet --no-tags --no-write-fetch-head $main_depth -- "$url" '+refs/heads/main:refs/qits/migration-check-main' || exit 1
fi
if ! qits_git -C "$git_dir" cat-file -e "$sha^{commit}" 2>/dev/null; then
  echo "qits-release: $branch moved past $sha; fetching the commit itself"
  qits_githost_git -C "$git_dir" fetch --quiet --no-tags --no-write-fetch-head -- "$url" "$sha" ||
    qits_refuse "the githost no longer has $sha of $branch; a newer move checks out its new commit"
fi
qits_git -C "$git_dir" update-ref -d "$fetched"

# --- The worktree. ---
# Nothing below asks the githost: the token goes before git looks at the worktree.
qits_drop_token
qits_git -C "$git_dir" update-ref "$ref" "$sha"
qits_confine_on
# From here on the step stands in the directory it works on.
case "$rel" in
  */*) qits_into "$volume" "${rel%/*}" make || exit ;;
  *) qits_into "$volume" "" || exit ;;
esac
if [ -L "./$name" ]; then
  echo "qits-release: $wt is a link; the link is removed and the worktree made anew"
  rm -f -- "./$name" || exit 1
fi
qits_admin_dir || exit 1
# The .git git writes in a worktree, never through a link that takes its name meanwhile.
qits_git_file() {
  rm -rf -- ./.git && (
    set -C
    printf 'gitdir: %s\n' "$qits_root/git/worktrees/${qits_admin##*/}" > ./.git
  )
}
# What the store keeps for the worktree names the store alone, and no configuration of its own.
qits_admin_own() {
  printf '../..\n' > "$qits_admin/commondir" && rm -f -- "$qits_admin/config.worktree"
}
if [ -n "$qits_admin" ] && [ -d "./$name" ]; then
  qits_into "$volume" "$rel" || exit
  qits_admin_own || exit 1
  if [ -L ./.git ] || [ ! -f ./.git ] ||
    { [ "$(head -c 4096 -- ./.git)" != "gitdir: $qits_admin" ] &&
      [ "$(head -c 4096 -- ./.git)" != "gitdir: $qits_root/git/worktrees/${qits_admin##*/}" ]; }; then
    echo "qits-release: $wt/.git was not the file the checkout wrote; it is written anew"
    qits_git_file || exit 1
  fi
  was=$(qits_wt_git rev-parse --verify --quiet HEAD 2>/dev/null) || was=
  qits_wt_git checkout --quiet --force --detach "$sha" -- || exit 1
  if [ "$was" != "$sha" ]; then
    # Ignored files too, and repositories of submodules the commit no longer pins. The submodules
    # it pins are tracked paths here; each submodule step cleans its own.
    qits_clean "$rel" moved qits_wt_git || exit
    echo "qits-release: $wt moved from ${was:-an unknown commit}; what the old commit built is removed, installed packages stay"
  fi
else
  # Only what the store still keeps for this worktree. `git worktree prune` would also take the entry
  # another checkout is making just now, which has no gitdir file for a moment.
  [ -z "$qits_admin" ] || rm -rf -- "$qits_admin" || exit 1
  if [ -d "./$name" ] && [ -n "$(ls -A -- "./$name")" ]; then
    echo "qits-release: $wt holds files but no worktree; it is made anew"
    rm -rf -- "./$name" || exit 1
  fi
  # git makes a worktree by its path. So it makes the store's part of it alone, for an empty
  # directory of this step, and the step then names the worktree there and checks it out itself.
  new=${QITS_STEP_TMP:?the prologue makes no step directory}/worktree/$name
  qits_git -C "$git_dir" worktree add --quiet --no-checkout --detach -- "$new" "$sha" || exit 1
  qits_admin=$(sed -n 's/^gitdir: //p' "$new/.git")
  qits_admin=$git_dir/worktrees/${qits_admin##*/}
  [ -f "$qits_admin/gitdir" ] || qits_refuse "the store keeps no worktree at $wt after it was made"
  printf '%s\n' "$qits_root/$rel/.git" > "$qits_admin/gitdir" || exit 1
  rm -rf -- "$new"
  qits_into "$volume" "$rel" make || exit
  qits_git_file || exit 1
  qits_wt_git checkout --quiet --force --detach "$sha" -- || exit 1
fi
qits_admin_own || exit 1 # git may write there too (qits_wt_git)
head=$(qits_wt_git rev-parse HEAD)
[ "$head" = "$sha" ] || qits_refuse "$wt is at $head after the checkout, not at $sha"
echo "qits-release: $wt is at $sha ($branch)"
