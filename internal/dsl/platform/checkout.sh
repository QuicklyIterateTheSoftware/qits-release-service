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
# Where the runner mounts the node mirror's objects of this repository read-only at
# /qits-node-git/<project id>/<name>.git/objects (qits-3545), the store borrows them: that path
# is the line of its objects/info/alternates, and the githost sends only what the mirror lacks.
# Nothing is ever written there. Where the runner names the node's git mirror by address
# (QITS_NODE_GIT_URL, qits-3377), git first fetches most objects from there, with no credential.
# The githost names the branch; a mirror that is down, slow or absent costs only time.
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
node_git=${QITS_NODE_GIT_URL:-}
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

# The node's git mirror, only as the runner sets it: http://<IPv4>:<port>/git/ on one line, the
# lease network's gateway. Any other value is ignored. The repository is the same
# <project>/<name> under it as under the githost's /git/.
qits_mirror_url=
if [ -n "$node_git" ]; then
  repo_path=${url#https://*/}
  case "$repo_path" in
    git/*/*/*) ;;
    git/?*/?*)
      if [ "$(printf '%s\n' "$node_git" | wc -l)" -eq 1 ] &&
        printf '%s\n' "$node_git" | LC_ALL=C grep -Eqx 'http://[0-9]{1,3}(\.[0-9]{1,3}){3}:[0-9]{1,5}/git/?'; then
        qits_mirror_url=${node_git%/}/${repo_path#git/}
      fi ;;
  esac
  [ -n "$qits_mirror_url" ] || echo "qits-release: QITS_NODE_GIT_URL is no node mirror address; fetching from the git host alone"
fi
# The node mirror's objects of this repository (qits-3545), borrowed where the path is in this
# container: the runner mounts it read-only where its mirror holds the repository, the whole
# mirror in the preparer and the repository's objects alone in a request's lease, at the same
# path. Mounts are fixed when a container is made, so the path is looked for in this one.
qits_borrow=
qits_mirror_repo=
case "$project_id" in
  *[!0-9a-f-]*) ;;
  ????????-????-????-????-????????????)
    case "$repo_name" in
      '' | .* | *..* | *[!A-Za-z0-9._-]*) ;;
      *)
        qits_mirror_repo=/qits-node-git/$project_id/$repo_name.git
        [ "${#repo_name}" -le 100 ] && [ -d "$qits_mirror_repo/objects" ] && qits_borrow=$qits_mirror_repo/objects ;;
    esac ;;
esac

# How long the address mirror may take in all, and how long it may stall, in seconds.
qits_mirror_seconds=120
qits_mirror_stall=10

# No configuration from the system or the user; the store never collects garbage, since it may
# borrow objects; every pack is kept as it comes; no credential helper but the step's own, which
# is named on the githost's fetches alone.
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
# The githost's fetches. Where only the mirror's objects are mounted, there is no repository to
# read its refs from, so git does not ask for them.
qits_githost_git() {
  if [ -f "$qits_mirror_repo/HEAD" ]; then
    qits_git -c "credential.https://${qits_githost:-none}.helper=${qits_git_helper:-}" "$@"
  else
    qits_git -c "credential.https://${qits_githost:-none}.helper=${qits_git_helper:-}" -c core.alternateRefsCommand=true "$@"
  fi
}
# What the checkout keeps for itself while it repairs a store whose mirror has gone (qits-5090): a
# line "<commit> <name>" for each ref, by its full name, and each worktrees/<entry>/HEAD that it
# took out of git's way. It outlives a try that fails or is killed, and the next checkout reads it.
# The release commit step (internal/automations) writes and reads the same file.
lost=$git_dir/qits-lost
qits_lost_line() {
  case "$1" in *[!0-9a-f]*) return 1 ;; esac
  [ "${#1}" -eq 40 ] || return 1
  case "$2" in
    *..*) return 1 ;;
    refs/*) git check-ref-format "$2" ;;
    worktrees/*/HEAD)
      qits_entry=${2#worktrees/}
      case "${qits_entry%/HEAD}" in '' | .* | *[!A-Za-z0-9._-]*) return 1 ;; esac ;;
    *) return 1 ;;
  esac
}
# What worktrees/<entry>/HEAD holds; nothing where it is no plain file of a plain directory.
qits_head() {
  [ ! -L "$git_dir/${1%/HEAD}" ] && [ -f "$git_dir/$1" ] && [ ! -L "$git_dir/$1" ] && head -c 100 -- "$git_dir/$1"
}
# Writes a ref or a HEAD by its .lock and a rename, as git does. git itself writes none whose commit
# the store lacks.
qits_set() (
  qits_into "$git_dir" "${1%/*}" make && printf '%s\n' "$2" > "./${1##*/}.lock" && mv -f -- "./${1##*/}.lock" "./${1##*/}"
)
# Puts commit $1 back as $2, unless something was written there since.
qits_put_back() {
  rm -f -- "$git_dir/$2.lock" # one step writes the store at a time: a killed one left it
  case "$2" in
    refs/*) qits_git -C "$git_dir" rev-parse --verify --quiet "$2" > /dev/null 2>&1 || qits_set "$2" "$1" ;;
    *) [ "$(qits_head "$2")" != "ref: refs/qits/lost" ] || qits_set "$2" "$1" ;;
  esac
}
# Whether the store holds the whole history of commit $1. What was found whole is not walked again.
qits_whole() {
  { echo "$1" && cat -- "$QITS_STEP_TMP/whole"; } |
    qits_git -C "$git_dir" rev-list --objects --quiet --stdin 2> /dev/null && echo "^$1" >> "$QITS_STEP_TMP/whole"
}
# Runs git without its word, on each call, that the kept line names no directory.
qits_unmounted() {
  qits_unmounted_status=0
  "$@" 2> "$QITS_STEP_TMP/unmounted" || qits_unmounted_status=$?
  grep -v 'unable to normalize alternate object path' "$QITS_STEP_TMP/unmounted" >&2 || :
  return "$qits_unmounted_status"
}
qits_objects() {
  qits_git -C "$git_dir" count-objects -v 2>/dev/null | sed -n 's/^in-pack: //p'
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
mkdir -p -- "$git_dir/objects/info" || exit 1
alternates=$git_dir/objects/info/alternates
refetch=
if [ -f "$lost" ]; then
  echo "qits-release: an earlier checkout did not finish fetching what the store had borrowed; its refs are put back first"
  while read -r o r; do
    qits_lost_line "$o" "$r" || continue
    qits_put_back "$o" "$r" || exit 1
  done < "$lost"
fi
if [ -n "$qits_borrow" ]; then
  printf '%s\n' "$qits_borrow" > "$alternates" || exit 1
  if [ -f "$qits_mirror_repo/HEAD" ]; then
    echo "qits-release: borrowing the node mirror's objects of $repo_name; the git host sends only what the mirror lacks"
  else
    echo "qits-release: borrowing the node mirror's objects of $repo_name"
  fi
  rm -f -- "$lost" "$lost.new" || exit 1
elif [ -s "$alternates" ] || [ -f "$lost" ]; then
  # The store borrowed where the mirror was mounted, and it is not here: what it borrowed is
  # fetched again from the githost. The line stays until all of it is there, so that a try that
  # fails is repeated in full (qits-5090).
  echo "qits-release: the node mirror's objects are not mounted here; the store fetches what it borrowed"
  refetch=--refetch
  qits_git_by=qits_unmounted
  # A fetch reads every ref and every worktree's HEAD, and fails at one whose history is not whole.
  # So those are written down, then taken out of its way.
  : > "$QITS_STEP_TMP/whole"
  qits_git -C "$git_dir" for-each-ref --format='%(objectname) %(refname) %(symref)' > "$QITS_STEP_TMP/refs" || exit 1
  for head in "$git_dir"/worktrees/*/HEAD; do
    head=${head#"$git_dir"/}
    printf '%s %s\n' "$(qits_head "$head")" "$head" >> "$QITS_STEP_TMP/refs"
  done
  : > "$lost.new" || exit 1
  while read -r o r; do
    qits_lost_line "$o" "$r" || continue # what names a ref, no commit
    qits_whole "$o" || printf '%s %s\n' "$o" "$r" >> "$lost.new" || exit 1
  done < "$QITS_STEP_TMP/refs"
  mv -f -- "$lost.new" "$lost" || exit 1
  while read -r o r; do
    case "$r" in
      refs/*) qits_git -C "$git_dir" update-ref --no-deref -d "$r" || exit 1 ;;
      *) qits_set "$r" "ref: refs/qits/lost" || exit 1 ;;
    esac
  done < "$lost"
fi

# --- A shallow store (qits-5087). ---
# The release commit step leaves one where it met an empty store and no mirror to borrow from: the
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

# --- The address mirror first, with no credential. ---
mirrored=
start=$(qits_objects)
if [ -n "$qits_mirror_url" ] && [ -z "$qits_borrow" ] && [ -z "$main_depth" ]; then
  qits_mirror_git() {
    qits_mirror_timeout=
    command -v timeout > /dev/null 2>&1 && qits_mirror_timeout="timeout $qits_mirror_seconds"
    # shellcheck disable=SC2086 # the timeout prefix is two words or none
    $qits_git_by $qits_mirror_timeout git -c credential.helper= -c gc.auto=0 -c fetch.unpackLimit=1 -c http.followRedirects=false \
      -c http.lowSpeedLimit=1000 -c "http.lowSpeedTime=$qits_mirror_stall" -c core.alternateRefsCommand=true "$@"
  }
  # The worktree's branch where the mirror has it, else its default branch, which holds most of
  # the history a fold or a ticket branch shares.
  mirror_from=
  if mirror_refs=$(qits_mirror_git -C "$git_dir" ls-remote -- "$qits_mirror_url" "refs/heads/$branch" HEAD 2>&1); then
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
  elif qits_mirror_git -C "$git_dir" fetch --quiet --no-tags --no-write-fetch-head -- "$qits_mirror_url" "+$mirror_from:$fetched" 2>&1; then
    mirrored=1
  else
    echo "qits-release: the node mirror did not serve ${qits_mirror_url##*/git/} in time or in order; fetching from the git host alone"
  fi
fi
after_mirror=$(qits_objects)

# --- The githost, with the token. ---
# shellcheck disable=SC2086 # --refetch, --unshallow, --depth=1 or nothing
qits_retry qits_githost_git -C "$git_dir" fetch --quiet --no-tags --no-write-fetch-head $refetch $deepen -- "$url" "+refs/heads/$branch:$fetched" || exit 1
if [ -n "${QITS_VERSION:-}" ]; then
  # shellcheck disable=SC2086
  qits_retry qits_githost_git -C "$git_dir" fetch --quiet --no-tags --no-write-fetch-head $main_depth -- "$url" '+refs/heads/main:refs/qits/migration-check-main' || exit 1
fi
if [ -n "$mirrored" ]; then
  echo "qits-release: fetched $((after_mirror - start)) objects from the node mirror, then $(($(qits_objects) - after_mirror)) from the git host"
elif [ -n "$qits_borrow" ]; then
  echo "qits-release: fetched $(($(qits_objects) - start)) objects from the git host"
fi
if ! qits_git -C "$git_dir" cat-file -e "$sha^{commit}" 2>/dev/null || { [ -n "$refetch" ] && ! qits_whole "$sha"; }; then
  echo "qits-release: $branch moved past $sha; fetching the commit itself"
  qits_githost_git -C "$git_dir" fetch --quiet --no-tags --no-write-fetch-head -- "$url" "$sha" ||
    qits_refuse "the githost no longer has $sha of $branch; a newer move checks out its new commit"
fi
if [ -n "$refetch" ]; then
  # What was taken out goes back, each fetched by its commit where the branch did not bring it. This
  # worktree's own ref and main are set anew. A commit the store made itself is on no githost, but
  # may be whole once the ones it stands on are here: those the githost lacks are looked at again.
  : > "$QITS_STEP_TMP/missing"
  while read -r o r; do
    case "$r" in "$ref" | "$fetched" | refs/qits/migration-check-main) continue ;; esac
    if ! qits_whole "$o" &&
      ! qits_retry qits_githost_git -C "$git_dir" fetch --quiet --no-tags --no-write-fetch-head -- "$url" "$o" 2> "$QITS_STEP_TMP/fetch"; then
      # Only the githost's word that it lacks the commit counts; any other failure is the step's.
      grep -Eq 'not our ref|unadvertised object' "$QITS_STEP_TMP/fetch" || {
        cat -- "$QITS_STEP_TMP/fetch" >&2
        exit 1
      }
      printf '%s %s\n' "$o" "$r" >> "$QITS_STEP_TMP/missing"
      continue
    fi
    qits_put_back "$o" "$r" || exit 1
  done < "$lost"
  while read -r o r; do
    if qits_whole "$o"; then
      qits_put_back "$o" "$r" || exit 1
    else
      echo "qits-release: the githost no longer has $o ($r); the store goes on without it"
    fi
  done < "$QITS_STEP_TMP/missing"
  # The line goes last: a step killed before that finds it, and a store that is whole.
  rm -f -- "$lost" && rm -f -- "$alternates" || exit 1
  qits_git_by=
fi
qits_git -C "$git_dir" update-ref -d "$fetched"

# --- What the mirror may prune. ---
# The mirror drops what its refs no longer reach (a deleted or rewritten branch). So what the
# commit needs that no tip of the mirror reaches, and that the store does not hold, is copied
# into the store's own packs: as a rule nothing, and the whole history where the mirror's refs
# are not mounted here (a request's lease).
if [ -n "$qits_borrow" ]; then
  kept=$(mktemp) || exit 1
  for pack in "$git_dir"/objects/pack/pack-*.pack; do
    [ -f "$pack" ] && [ ! -e "${pack%.pack}.keep" ] && : > "${pack%.pack}.keep" && printf '%s\n' "${pack%.pack}.keep" >> "$kept"
  done
  {
    echo "$sha"
    [ ! -f "$qits_mirror_repo/HEAD" ] || qits_git --git-dir="$qits_mirror_repo" for-each-ref --format='^%(objectname)'
  } | qits_git -C "$git_dir" pack-objects --revs --honor-pack-keep --quiet "$git_dir/objects/pack/pack" > "$kept.new"
  status=$?
  xargs -r rm -f -- < "$kept"
  [ "$status" -eq 0 ] || exit 1
  new=$git_dir/objects/pack/pack-$(cat "$kept.new").idx
  rm -f -- "$kept" "$kept.new"
  if [ -f "$new" ]; then
    count=$(qits_git show-index < "$new" | wc -l)
    if [ "$count" -eq 0 ]; then
      rm -f -- "${new%.idx}".*
    else
      echo "qits-release: copied $count objects into the store that no tip of the node mirror keeps"
    fi
  fi
fi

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
