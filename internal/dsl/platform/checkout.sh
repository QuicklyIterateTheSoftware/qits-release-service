# qits-release: the worktree $QITS_WORKTREE at $QITS_CI_SHA of $QITS_CI_BRANCH (qits-3376).
# The volume holds one object store, /workspace/git. Every worktree shares it, so only the
# first step of a request downloads the repository; every later one fetches only the objects
# the store lacks. Each worktree fetches into a ref of its own, so steps in two worktrees never
# wait on one ref lock. Nothing is cleaned: build output and installed packages stay.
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
ref=refs/qits/worktrees/${wt#"$volume"/}
qits_git() { git -c gc.auto=0 -c maintenance.auto=false "$@"; }

made=
if [ ! -f "$git_dir/HEAD" ]; then
  # The first steps of a request may start together: one makes the store, the others wait.
  lock=$volume/.store.lock
  tries=0
  until mkdir "$lock" 2>/dev/null; do
    tries=$((tries + 1))
    if [ "$tries" -gt 60 ]; then
      echo "qits-release: $lock is a minute old; the step that took it is gone"
      rmdir "$lock" 2>/dev/null || true
      tries=0
    fi
    sleep 1
  done
  if [ ! -f "$git_dir/HEAD" ]; then
    echo "qits-release: making the request's object store; this is its only full download"
    qits_git init --quiet --bare "$git_dir" || { rmdir "$lock"; exit 1; }
    made=1
  fi
  rmdir "$lock"
fi
[ -n "$made" ] || echo "qits-release: fetching only what the object store lacks"
qits_git -C "$git_dir" fetch --quiet --no-tags --no-write-fetch-head -- "$url" "+refs/heads/$branch:$ref"
if ! qits_git -C "$git_dir" cat-file -e "$sha^{commit}" 2>/dev/null; then
  echo "qits-release: $branch moved past $sha; fetching the commit itself"
  qits_git -C "$git_dir" fetch --quiet --no-tags --no-write-fetch-head -- "$url" "$sha" ||
    qits_refuse "the githost no longer has $sha of $branch; a newer move checks out its new commit"
fi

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
echo "qits-release: $wt is at $sha ($branch)"
