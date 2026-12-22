# qits-release: one submodule of the worktree $QITS_WORKTREE, at the commit its gitlink pins
# (qits-3376). The lines above name it: qits_sub_path (inside the worktree), qits_sub_repo (the
# repository of the worktree's project, beside $QITS_CI_REPOSITORY_URL) and qits_sub_sha.
# qits-release read them from the githost at the worktree's commit.
#
# The step's token is bound to that one repository: it reads nothing else on the githost. No
# git directory from the volume is read or trusted, with the token or without it:
# 1. With the token, git fetches into a new repository in this container's /tmp. It reads
#    nothing of the volume. Where the runner names the node's git mirror (QITS_NODE_GIT_URL),
#    git asks it first, in a clean environment with no token. Only what is still missing comes
#    from the githost. Every object received is hashed and checked (fsck), and the pinned
#    commit must be a commit with all its objects there: a commit's id is the hash of its
#    content, so it is the commit the gitlink pins, wherever it came from.
# 2. Without the token (a new process with a clean environment), the submodule's repository is
#    made anew inside the request's store, which only the preparer writes. It takes the objects
#    from the /tmp repository and checks the commit out into <worktree>/<path>. Only then it moves
#    to <path>/.git, in place of whatever was there: repository code may have changed that, and
#    may change it still (qits-4252). Where the
#    submodule was at another commit, what it does not track is removed but its installed packages
#    (node_modules), as the platform's checkout does (qits-3960); at the same commit everything
#    stays. No directory on the way may be a link: the step enters one at a time and works from
#    inside, and git writes nothing outside (within.sh).
#
# With qits_sub_own set (a release's move, qits-4251) the submodule is at its pin already, in the
# worktree its fold lent to the release: step 1 takes the commit from the submodule's own objects,
# without the token and hashed and checked alike, and step 2 always removes what the fold's build
# left (qits_clean). Of the submodule's .git only the object files are read, through a
# repository made here: no configuration, hook, link or alternate the build wrote there. One that
# does not hold its pin that way is removed and left to its own step; where that step is kept from
# the fold (QITS_SUBMODULES_KEPT) the move ends with exit 77 (dsl.NotPreparedExit), and qits-release
# plans the release again with nothing kept.
volume=$QITS_RELEASE_ROOT # the root of the volume: the driver sets it, the prologue checks it
qits_refuse() {
  echo "qits-release: $1" >&2
  exit 2
}
url=${QITS_CI_REPOSITORY_URL:-}
wt=${QITS_WORKTREE:-}
node_git=${QITS_NODE_GIT_URL:-}
path=${qits_sub_path:-}
repo=${qits_sub_repo:-}
sha=${qits_sub_sha:-}

case "$url" in
  https://?*) ;;
  *) qits_refuse "QITS_CI_REPOSITORY_URL is not an https:// address" ;;
esac
case "${url#https://}" in
  *[!A-Za-z0-9._~:/%-]* | *//* | */./* | */../* | */. | */..)
    qits_refuse "QITS_CI_REPOSITORY_URL holds what a githost address never holds" ;;
esac
case "$wt" in
  "$volume"/fold) ;;
  "$volume"/src/?* | "$volume"/auto/?* | "$volume"/rel/?*)
    case "${wt#"$volume"/*/}" in
      .* | *..* | *.lock | *[!A-Za-z0-9._-]*) qits_refuse "QITS_WORKTREE is not a worktree of the volume" ;;
    esac ;;
  *) qits_refuse "QITS_WORKTREE is not a worktree of the volume" ;;
esac
case "$path" in
  '' | /* | */ | *//* | *[!A-Za-z0-9._/-]*) qits_refuse "the submodule path $path is not one this step takes" ;;
esac
case "/$path/" in
  */./* | */../* | */.[gG][iI][tT]/*) qits_refuse "the submodule path $path is not inside the worktree" ;;
esac
case "$repo" in
  '' | .* | *[!A-Za-z0-9._-]*) qits_refuse "the submodule's repository $repo is not a name this step takes" ;;
esac
case "$sha" in
  *[!0-9a-f]*) qits_refuse "the submodule's pin $sha is not a commit id" ;;
esac
[ "${#sha}" -eq 40 ] || qits_refuse "the submodule's pin $sha is not a commit id"

sub_url=${url%/*}/$repo
dir=$wt/$path
rel=${wt#"$volume"/}

# The node's git mirror, only as the runner sets it (see the checkout): the same
# <project>/<name> under its /git/ as under the githost's.
qits_mirror_url=
qits_nl=$(printf '\nx')
qits_nl=${qits_nl%x}
if [ -n "$node_git" ]; then
  repo_path=${sub_url#https://*/}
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
qits_mirror_seconds=120
qits_mirror_stall=10

# The only git configuration any git call here reads (see the checkout).
qits_git_helper=
[ -n "${QITS_STEP_TMP:-}" ] && [ -x "$QITS_STEP_TMP/git-credential" ] && [ -n "${qits_githost:-}" ] && qits_git_helper="$QITS_STEP_TMP/git-credential"
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0
unset GIT_CONFIG_PARAMETERS GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0 GIT_ASKPASS SSH_ASKPASS GIT_SSH GIT_SSH_COMMAND GIT_PROXY_COMMAND GIT_EXEC_PATH GIT_DIR GIT_WORK_TREE \
  GIT_COMMON_DIR GIT_INDEX_FILE GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES GIT_TEMPLATE_DIR GIT_CONFIG \
  GIT_EXTERNAL_DIFF GIT_PAGER GIT_EDITOR
qits_git_by= # what runs git: nothing, or qits_within with its directories
qits_git() {
  $qits_git_by git -c core.hooksPath=/dev/null -c core.fsmonitor=false -c core.sshCommand=false \
    -c protocol.allow=never -c protocol.https.allow=always -c protocol.file.allow=never -c protocol.ext.allow=never \
    -c core.alternateRefsCommand=true -c credential.helper= -c gc.auto=0 -c maintenance.auto=false \
    -c fetch.fsckObjects=true -c transfer.fsckObjects=true -c core.symlinks=true \
    -c core.attributesFile=/dev/null -c core.excludesFile=/dev/null "$@"
}
qits_has() {
  qits_git -C "$fetch" cat-file -e "$sha^{commit}" 2>/dev/null
}

# --- 1. With the token: the commit, in a repository of this container. ---
fetch="${QITS_STEP_TMP:?the prologue makes no step directory}/sub-fetch"
rm -rf -- "$fetch"
qits_git init --quiet --bare --template= -- "$fetch" || exit 1
{
  if [ -n "${qits_sub_own:-}" ]; then
    qits_drop_token
    # A link on the way is removed, never followed. Then this stands in the directory that holds
    # the submodule, $name.
    at=$rel
    rest=$path/
    while [ -n "$rest" ]; do
      qits_into "$volume" "$at" make || exit
      name=./${rest%%/*}
      rest=${rest#*/}
      [ ! -L "$name" ] || rm -f -- "$name" || exit 1
      at=$at/${name#./}
    done
    own=$QITS_STEP_TMP/sub-own
    rm -rf -- "$own"
    if [ -d "$name/.git/objects" ] && [ ! -L "$name/.git" ] && [ ! -L "$name/.git/objects" ] &&
      (qits_into "$volume" "$rel/$path/.git/objects" && find . -type l -delete && rm -rf -- ./info); then
      qits_git init --quiet --bare --template= -- "$own"
      rm -rf -- "$own/objects"
      ln -s -- "$dir/.git/objects" "$own/objects" # git only reads there
      if qits_git -C "$own" update-ref refs/qits/pin "$sha"; then
        qits_git -C "$fetch" -c protocol.file.allow=always fetch --quiet --no-tags --no-write-fetch-head \
          --upload-pack=git-upload-pack -- "$own" refs/qits/pin:refs/qits/own || true
      fi
    fi
    if ! qits_has; then
      if [ -e "$name" ] && [ -n "$(ls -A -- "$name")" ]; then
        echo "qits-release: the submodule $path is not as its checkout left it; it is removed and checked out again"
      fi
      rm -rf -- "$name" && mkdir -- "$name" || exit 1
      [ -z "${QITS_SUBMODULES_KEPT:-}" ] || exit 77
      exit 0
    fi
  elif [ -n "$qits_mirror_url" ]; then
    qits_mirror_timeout=
    command -v timeout > /dev/null 2>&1 && qits_mirror_timeout="timeout $qits_mirror_seconds"
    # shellcheck disable=SC2086 # the timeout prefix is two words or none
    if env -i PATH="$PATH" HOME="$HOME" LANG=C.UTF-8 GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0 \
      $qits_mirror_timeout bash -c "$(declare -f qits_git)"'
qits_git -c protocol.http.allow=always -c http.followRedirects=false -c http.lowSpeedLimit=1000 \
  -c "http.lowSpeedTime=$0" -C "$1" fetch --quiet --no-tags --no-write-fetch-head -- "$2" "+refs/heads/*:refs/mirror/*"' \
      "$qits_mirror_stall" "$fetch" "$qits_mirror_url" 2>&1; then
      qits_has && echo "qits-release: $path came from the node mirror"
    else
      echo "qits-release: the node mirror did not serve ${qits_mirror_url##*/git/} in time or in order; fetching from the git host"
    fi
  fi
  if ! qits_has; then
    # The pinned commit alone; the mirror's branches tell the githost what is here already.
    qits_retry qits_git -C "$fetch" -c "credential.https://${qits_githost:-none}.helper=${qits_git_helper:-}" \
      fetch --quiet --no-tags --no-write-fetch-head -- "$sub_url" "$sha" ||
      qits_refuse "the git host did not serve $sha of $repo for $path"
  fi
  qits_has || qits_refuse "the git host did not serve $sha of $repo for $path"
}
[ "$(qits_git -C "$fetch" cat-file -t "$sha")" = commit ] || qits_refuse "$sha of $repo is not a commit"
qits_git -C "$fetch" update-ref refs/qits/pin "$sha"
qits_git -C "$fetch" fsck --connectivity-only --no-dangling --no-progress refs/qits/pin ||
  qits_refuse "$sha of $repo came without all its objects"
qits_drop_token

# --- 2. Without the token: the submodule's repository on the volume, made anew, takes the commit. ---
stage2=$(declare -f qits_refuse qits_git qits_into qits_into_link qits_clean qits_confined qits_confine_on qits_confine_probe qits_within)'
qits_git_by=
qits_into "$QITS_RELEASE_ROOT" "$rel" ||
  { [ "$?" -ne 2 ] || exit 2; qits_refuse "$wt is not checked out; the platform'"'"'s checkout runs first"; }
# This step writes in the submodule: it goes there through no link, and stays there.
qits_into "$QITS_RELEASE_ROOT" "$rel/$path" make || exit
qits_confine_on
# The commit the old repository was at, read as text: a detached HEAD is its commit id alone.
was=
if [ -f ./.git/HEAD ] && [ ! -L ./.git ] && [ ! -L ./.git/HEAD ]; then
  was=$(head -c 64 -- ./.git/HEAD 2>/dev/null | tr -d "\n")
fi
rm -rf -- ./.git || exit 1
# What a killed step left goes: one step at a time writes the request'"'"'s store.
rm -rf -- "$QITS_RELEASE_ROOT"/git/.qits-submodule.* || exit 1
new=$(mktemp -d "$QITS_RELEASE_ROOT/git/.qits-submodule.XXXXXX") || exit 1
trap '"'"'rm -rf -- "$new"'"'"' EXIT
qits_git init --quiet --template= -- "$new" || exit 1
qits_git --git-dir="$new/.git" -c protocol.file.allow=always fetch --quiet --no-tags --no-write-fetch-head \
  --upload-pack=git-upload-pack -- "$fetch" refs/qits/pin:refs/qits/pin || exit 1
rm -rf -- "$fetch"
sub() (
  qits_git_by="qits_within . $new/.git --" # no space: the prologue checks the root
  qits_git --git-dir="$new/.git" --work-tree=. "$@"
)
sub checkout --quiet --force --detach "$sha" -- || exit 1
head=$(sub rev-parse HEAD)
[ "$head" = "$sha" ] || qits_refuse "$dir is at $head after the checkout, not at $sha"
if [ -n "$own" ]; then
  qits_clean "$rel/$path" built sub || exit
elif [ "$was" != "$sha" ]; then
  qits_clean "$rel/$path" moved sub || exit
fi
# On one filesystem this is a rename: nothing is written by a path into the worktree.
rm -rf -- ./.git && mv -T -- "$new/.git" ./.git || exit 1
echo "qits-release: $dir is at $sha ($repo)"
'
exec env -i PATH="$PATH" HOME="$HOME" LANG=C.UTF-8 GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0 \
  QITS_STEP_TMP="$QITS_STEP_TMP" QITS_RELEASE_CONFINE_GIT="${QITS_RELEASE_CONFINE_GIT:-true}" qits_confine="$qits_confine" \
  QITS_RELEASE_ROOT="$volume" rel="$rel" wt="$wt" path="$path" dir="$dir" sha="$sha" repo="$repo" fetch="$fetch" own="${qits_sub_own:-}" \
  bash -c "$stage2"
