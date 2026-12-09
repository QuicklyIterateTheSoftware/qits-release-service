# qits-release: the worktree $QITS_WORKTREE at $QITS_CI_SHA of $QITS_CI_BRANCH (qits-3376).
# The volume holds one object store, $QITS_RELEASE_ROOT/git. Every worktree shares it, so only the
# first step of a request downloads the repository; every later one fetches only the objects
# the store lacks. Nothing is cleaned: build output and installed packages stay.
#
# The volume is also written by steps that run the repository's own code, so nothing in it is
# trusted while the step's token is in reach:
# 1. With the token, git fetches into a new repository in this container's /tmp. It reads the
#    store's objects as data (an alternate) and runs nothing from the volume: no config, no
#    hook, no attribute, no alternate's git. It writes nothing to the volume and opens no path
#    there for writing: on the volume it only lists the worktrees' refs and reads them (each
#    read bounded in time), and git reads the store's objects.
#    Where the runner names the node's git mirror (QITS_NODE_GIT_URL, qits-3377), git first
#    fetches most objects from there, in a process of its own with a clean environment: no
#    token, no credential helper, no redirect, every object checked (fsck). The githost fetch
#    that follows sends only what the mirror lacked, and stays the source of truth: the commit
#    checked out must lie in the history of the branch the githost names, else the mirror's
#    objects are dropped. A mirror that is down, slow, wrong or absent costs only time.
#    Where the runner mounts the node mirror's objects of this repository read-only at
#    /qits-node-git/<project id>/<name>.git/objects (qits-3545), the store borrows them: that
#    path is the store's one alternate, and the githost sends only what the mirror lacks. Nothing
#    is ever written there.
# 2. Without the token (a new process with a clean environment), the store is made when there
#    is none and the new packs are copied into it. The store and the worktrees' links to it are
#    checked against what qits-release writes. A difference is put back and the step stops with
#    exit 3; else the worktree moves. Here a path that repository code swaps for a link between
#    a check and a write can at most make this step write qits-release's fixed text or a pack
#    where that code could write anyway: nothing in this stage is secret. Every git call runs with hooks,
#    fsmonitor, ssh, the file and ext protocols and every credential helper off.
# Every input comes from the environment and is checked here before git sees it.
# qits-release runs one step that writes a request's store at a time (internal/checkout,
# writesStore), so no lock is taken or read on the volume.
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
# The node mirror's objects of this repository (qits-3545): the only line the store's
# objects/info/alternates may hold (qits_trust). They are borrowed only when the path is here:
# the runner mounts it read-only where its mirror holds the repository, the whole mirror in the
# preparer and the repository's objects alone in a request's lease, at the same path. Mounts are
# fixed when a container is made, so the path is looked for in this one.
qits_borrow_line=
qits_borrow=
case "$project_id" in
  *[!0-9a-f-]*) ;;
  ????????-????-????-????-????????????)
    case "$repo_name" in
      '' | .* | *..* | *[!A-Za-z0-9._-]*) ;;
      *) [ "${#repo_name}" -gt 100 ] || qits_borrow_line=/qits-node-git/$project_id/$repo_name.git/objects ;;
    esac ;;
esac
if [ -n "$qits_borrow_line" ] && [ -d "$qits_borrow_line" ] && [ ! -L "$qits_borrow_line" ]; then
  qits_borrow=$qits_borrow_line
fi
# The mirror's ref tips, when the whole repository is mounted (the preparer): what the githost
# need not send, and what the mirror keeps however it prunes.
qits_tips=/tmp/qits-mirror-tips
qits_unborrowed=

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

# qits_read prints at most 4 KiB of a file of the volume and gives up after 5 seconds: a FIFO
# or a device planted there cannot hold the step.
qits_read() {
  if command -v timeout > /dev/null 2>&1; then
    timeout 5 head -c 4096 -- "$1" 2>/dev/null
  else
    head -c 4096 -- "$1" 2>/dev/null
  fi
}
# qits_is says whether the file $1 holds exactly the text $2 and one newline, nothing more. The
# size is asked without opening the file, so text after the first 4 KiB, or newlines a shell
# strips, cannot hide behind a matching start.
qits_is() {
  [ -f "$1" ] && [ ! -L "$1" ] && [ "$(stat -c %s -- "$1" 2>/dev/null)" = "$((${#2} + 1))" ] &&
    [ "$(qits_read "$1")" = "$2" ]
}
# qits_put writes $2 as the file $1: into a new file beside it, then renamed over it, so a link
# or a FIFO at $1 is replaced, never written through.
qits_put() {
  qits_put_tmp=$(mktemp "$1.XXXXXX") || return 1
  printf '%s\n' "$2" > "$qits_put_tmp" && mv -f -- "$qits_put_tmp" "$1"
}

# qits_trust checks the store and every worktree's link to it against what qits-release
# writes, and puts back what differs. It answers 1 when anything differed.
qits_trust() {
  changed=
  qits_changed() {
    echo "qits-release: the object store on the volume was changed by something other than qits-release: $1; it is put back" >&2
    changed=1
  }
  for entry in "$git_dir"/* "$git_dir"/.[!.]* "$git_dir"/..?*; do
    [ -e "$entry" ] || [ -L "$entry" ] || continue
    case "${entry##*/}" in
      HEAD | config) [ -f "$entry" ] && [ ! -L "$entry" ] && continue ;;
      objects | refs | worktrees | packed-refs) [ ! -L "$entry" ] && continue ;;
      # git's own lock files, made while a step beside this one runs git: data, never read as
      # configuration or run.
      *.lock) [ -f "$entry" ] && [ ! -L "$entry" ] && continue ;;
    esac
    qits_changed "${entry##*/}"
    rm -rf -- "$entry"
  done
  qits_is "$git_dir/config" "$qits_store_config" ||
    { qits_changed "its config"; qits_put "$git_dir/config" "$qits_store_config"; }
  qits_is "$git_dir/HEAD" "$qits_store_head" ||
    { qits_changed "its HEAD"; qits_put "$git_dir/HEAD" "$qits_store_head"; }
  # The one alternate the store may name is the node mirror's objects of this repository, on a
  # line of its own (qits-3545): a changed or planted line is put back.
  for entry in "$git_dir/objects/info/alternates" "$git_dir/objects/info/http-alternates"; do
    if [ -e "$entry" ] || [ -L "$entry" ]; then
      [ "${entry##*/}" = alternates ] && [ -n "$qits_borrow_line" ] && qits_is "$entry" "$qits_borrow_line" && continue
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
    gitdir=
    [ -n "$bad" ] || gitdir=$(qits_read "$admin/gitdir")
    [ -n "$bad" ] || qits_is "$admin/gitdir" "$gitdir" || bad="worktrees/$n/gitdir"
    if [ -z "$bad" ]; then
      qits_is "$admin/commondir" "../.." || bad="worktrees/$n/commondir"
      case "$gitdir" in
        "$volume"/fold/.git | "$volume"/src/*/.git | "$volume"/auto/*/.git | "$volume"/rel/*/.git) ;;
        *) bad="worktrees/$n/gitdir" ;;
      esac
      case "${gitdir#"$volume"/}" in
        */*/*/.git | *..* | *[!A-Za-z0-9._/-]*) bad="worktrees/$n/gitdir" ;;
      esac
    fi
    if [ -z "$bad" ]; then
      link=${gitdir%/.git}/.git
      if [ -e "$link" ] || [ -L "$link" ]; then
        qits_is "$link" "gitdir: $admin" || bad="the .git of ${gitdir%/.git}"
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
    dotgit=
    [ -f "$wt/.git" ] && [ ! -L "$wt/.git" ] && dotgit=$(qits_read "$wt/.git")
    qits_is "$wt/.git" "$dotgit" || dotgit=
    case "$dotgit" in
      "gitdir: $git_dir/worktrees/"*)
        admin=${dotgit#gitdir: }
        { case "$admin" in *"$qits_nl"* | */../* | */..) false ;; esac &&
          [ -d "$admin" ] && [ ! -L "$admin" ] && qits_is "$admin/gitdir" "$wt/.git"; } ||
          { qits_changed "the .git of $wt"; rm -rf -- "$wt/.git"; } ;;
      *) qits_changed "the .git of $wt"; rm -rf -- "$wt/.git" ;;
    esac
  fi
  [ -z "$changed" ]
}

# --- 1. With the token: fetch into a repository of this container, then copy the packs. ---
made=
if [ ! -f "$git_dir/HEAD" ]; then
  echo "qits-release: making the request's object store; this is its only full download"
  made=1
fi
[ -n "$made" ] || echo "qits-release: fetching only what the object store lacks"

fetch=/tmp/qits-fetch
rm -rf -- "$fetch"
qits_git init --quiet --bare --template= -- "$fetch" || exit 1
mkdir -p -- "$fetch/objects/info"
# The store's objects, when there is a store yet: read as data, never written here. A store
# whose alternates file is not the node mirror's line this step borrows is not read: the check
# in stage 2 puts it back, and this fetch gets what it needs from elsewhere.
qits_store_objects=
if [ -d "$git_dir/objects" ]; then
  if { [ ! -e "$git_dir/objects/info/alternates" ] && [ ! -L "$git_dir/objects/info/alternates" ]; } ||
    { [ -n "$qits_borrow" ] && qits_is "$git_dir/objects/info/alternates" "$qits_borrow"; }; then
    qits_store_objects=$git_dir/objects
  else
    echo "qits-release: the object store names an alternate this step does not borrow; it is not read"
  fi
fi
# The alternates of a repository of /tmp: the store's objects and the node mirror's, read as data.
qits_alternates() {
  [ -z "$qits_store_objects" ] || printf '%s\n' "$qits_store_objects"
  [ -z "$qits_borrow" ] || printf '%s\n' "$qits_borrow"
}
qits_alternates > "$fetch/objects/info/alternates"
# What the store has, so the githost sends only the rest: the worktrees' refs, read as text.
n=0
# One path per line, never word-split or globbed: a ref's name is the volume's.
find "$git_dir/refs/qits" -type f 2>/dev/null | head -n 100 > "$fetch/have-refs"
while IFS= read -r have; do
  have=$(qits_read "$have" | head -c 40)
  case "$have" in
    *[!0-9a-f]*) continue ;;
  esac
  [ "${#have}" -eq 40 ] || continue
  qits_git -C "$fetch" cat-file -e "$have^{commit}" 2>/dev/null || continue
  n=$((n + 1))
  qits_git -C "$fetch" update-ref "refs/have/$n" "$have"
done < "$fetch/have-refs"
# The mirror's tips, read as text and kept only where they are commits it holds.
rm -f -- "$qits_tips"
qits_mirror_repo=${qits_borrow%/objects}
if [ -n "$qits_borrow" ] && [ -f "$qits_mirror_repo/HEAD" ]; then
  {
    [ ! -f "$qits_mirror_repo/packed-refs" ] || head -c 8388608 -- "$qits_mirror_repo/packed-refs" | sed -n 's/^\([0-9a-f]\{40\}\) refs\/.*/\1/p'
    find "$qits_mirror_repo/refs" -type f 2>/dev/null | head -n 1000 | while IFS= read -r tip; do
      qits_read "$tip" | head -c 40
      echo
    done
  } | LC_ALL=C grep -Ex '[0-9a-f]{40}' | sort -u | head -n 1000 | sed 's/$/^{commit}/' |
    qits_git -C "$fetch" cat-file --batch-check='%(objectname)' 2>/dev/null | LC_ALL=C grep -Ex '[0-9a-f]{40}' | sort -u > "$qits_tips"
fi
if [ -s "$qits_tips" ]; then
  awk '{ printf "create refs/have/mirror-%d %s\n", NR, $1 }' "$qits_tips" | qits_git -C "$fetch" update-ref --stdin || exit 1
  echo "qits-release: borrowing the node mirror's objects of $repo_name; the git host sends only what the mirror lacks"
elif [ -n "$qits_borrow" ]; then
  echo "qits-release: borrowing the node mirror's objects of $repo_name"
fi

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
qits_git -c protocol.http.allow=always -c http.followRedirects=false -c fetch.fsckObjects=true \
  -c transfer.fsckObjects=true -c http.lowSpeedLimit=1000 -c "http.lowSpeedTime=$0" "$@"' "$qits_mirror_stall" "$@"
}
# Skipped where the mirror's tips are read here: its objects are borrowed already.
if [ -n "$qits_mirror_url" ] && [ ! -s "$qits_tips" ]; then
  rm -rf -- "$mirror"
  if qits_git init --quiet --bare --template= -- "$mirror"; then
    mkdir -p -- "$mirror/objects/info"
    qits_alternates > "$mirror/objects/info/alternates"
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
      { qits_alternates; printf '%s\n' "$mirror/objects"; } > "$fetch/objects/info/alternates"
      qits_git -C "$fetch" update-ref refs/have/mirror "$mirror_tip"
    else
      echo "qits-release: the node mirror did not serve ${qits_mirror_url##*/git/} in time or in order; fetching from the git host alone"
    fi
  fi
fi
qits_objects() {
  qits_git -C "$1" count-objects -v 2>/dev/null | sed -n 's/^in-pack: //p'
}

qits_retry qits_git -C "$fetch" -c "credential.https://${qits_githost:-none}.helper=${qits_git_helper:-}" \
  fetch --quiet --no-tags --no-write-fetch-head -- "$url" "+refs/heads/$branch:refs/fetched" || exit 1
if [ -n "$mirrored" ] && ! qits_git -C "$fetch" merge-base --is-ancestor "$sha" refs/fetched 2>/dev/null; then
  # The githost's branch does not lead to the commit: the mirror may not answer for it. Its
  # objects go, and the commit comes from what the githost serves, as without a mirror.
  echo "qits-release: $sha is not in the history the git host names for $branch; the node mirror's objects are not used"
  mirrored=
  qits_git -C "$fetch" update-ref -d refs/have/mirror
  qits_git -C "$fetch" update-ref -d refs/fetched
  qits_alternates > "$fetch/objects/info/alternates"
  rm -rf -- "$mirror"
fi
if [ -n "$qits_borrow" ] && [ -z "$mirrored" ] && ! qits_git -C "$fetch" merge-base --is-ancestor "$sha" refs/fetched 2>/dev/null; then
  # The githost decides which commit is checked out: one its branch does not lead to is fetched
  # from it alone, into a repository that borrows nothing, as without a mirror.
  echo "qits-release: $sha is not in the history the git host names for $branch; it is fetched from the git host alone"
  qits_unborrowed=1
  rm -rf -- "$fetch" "$mirror"
  mirrored=
  qits_git init --quiet --bare --template= -- "$fetch" || exit 1
  qits_git -C "$fetch" -c "credential.https://${qits_githost:-none}.helper=${qits_git_helper:-}" \
    fetch --quiet --no-tags --no-write-fetch-head -- "$url" "$sha" ||
    qits_refuse "the githost no longer has $sha of $branch; a newer move checks out its new commit"
fi
if [ -n "$mirrored" ]; then
  echo "qits-release: fetched $(qits_objects "$mirror") objects from the node mirror, then $(qits_objects "$fetch") from the git host"
elif [ -n "$qits_borrow" ] && [ -z "$qits_unborrowed" ]; then
  echo "qits-release: fetched $(qits_objects "$fetch") objects from the git host"
fi
# The mirror prunes what its refs no longer reach (a deleted or rewritten branch). So what the
# commit needs that no tip of the mirror or of the store reaches, and that did not come from the
# githost now, is copied into the store from the mirror: as a rule nothing, and the whole history
# where the mirror's refs are not mounted here (a request's lease). Only /tmp is written.
qits_local=/tmp/qits-local
rm -rf -- "$qits_local"
if [ -n "$qits_borrow" ] && [ -z "$qits_unborrowed" ] && qits_git -C "$fetch" cat-file -e "$sha^{commit}" 2>/dev/null; then
  mkdir -p -- "$qits_local" || exit 1
  for pack in "$fetch"/objects/pack/pack-*.pack; do
    [ ! -f "$pack" ] || : > "${pack%.pack}.keep"
  done
  { echo "$sha"; qits_git -C "$fetch" for-each-ref --format='^%(objectname)' refs/have/; } |
    qits_git -C "$fetch" pack-objects --revs --honor-pack-keep --quiet "$qits_local/pack" > /dev/null || exit 1
  for idx in "$qits_local"/pack-*.idx; do
    [ -f "$idx" ] || continue
    if [ -z "$(qits_git show-index < "$idx" | head -n 1)" ]; then
      rm -f -- "${idx%.idx}".*
    else
      echo "qits-release: copying $(qits_git show-index < "$idx" | wc -l) objects into the store that no tip of the node mirror keeps"
    fi
  done
fi

if ! qits_git -C "$fetch" cat-file -e "$sha^{commit}" 2>/dev/null; then
  echo "qits-release: $branch moved past $sha; fetching the commit itself"
  qits_git -C "$fetch" -c "credential.https://${qits_githost:-none}.helper=${qits_git_helper:-}" \
    fetch --quiet --no-tags --no-write-fetch-head -- "$url" "$sha" ||
    qits_refuse "the githost no longer has $sha of $branch; a newer move checks out its new commit"
fi

rm -f -- "$qits_tips"

# --- 2. Without the token: check the store, then move the worktree. ---
# qits_copy_packs copies the packs of the index files $1 names (globs) into the store. A pack's
# name is the hash of its content: one the store has already (a checkout beside this one fetched
# the same objects) is not copied again. The index goes last, so git never sees a pack whose
# index is half written.
qits_copy_packs() {
  # shellcheck disable=SC2086 # globs, each path without a space
  for idx in $1; do
    [ -f "$idx" ] || continue
    pack=${idx%.idx}.pack
    base=${pack##*/}
    base=${base%.pack}
    into=$git_dir/objects/pack
    [ -f "$into/$base.idx" ] && continue
    cp -- "$pack" "$into/.$base.pack.$$" && mv -f -- "$into/.$base.pack.$$" "$into/$base.pack" &&
      cp -- "$idx" "$into/.$base.idx.$$" && mv -f -- "$into/.$base.idx.$$" "$into/$base.idx" || return 1
  done
}

stage2=$(declare -f qits_refuse qits_git qits_read qits_is qits_put qits_trust qits_copy_packs)'
if [ -n "$made" ] && [ ! -f "$git_dir/HEAD" ]; then
  mkdir -p -- "$git_dir/objects/pack" "$git_dir/objects/info" "$git_dir/refs/heads" "$git_dir/refs/qits" || exit 1
  qits_put "$git_dir/config" "$qits_store_config" && qits_put "$git_dir/HEAD" "$qits_store_head" || exit 1
fi
mkdir -p -- "$git_dir/objects/pack" "$git_dir/objects/info" || exit 1
# The mirror'"'"'s packs go along only when the githost'"'"'s branch led to the commit through them.
qits_packs="$fetch/objects/pack/pack-*.idx"
[ -z "$mirrored" ] || qits_packs="$qits_packs $mirror/objects/pack/pack-*.idx"
qits_copy_packs "$qits_packs" || exit 1
rm -rf -- "$fetch" "$mirror"
qits_trust || exit 3
# The store borrows the node mirror'"'"'s objects where they are here, and names no alternate where
# they are not: its line goes, and this checkout fetched without it.
if [ -n "$qits_borrow" ]; then
  qits_is "$git_dir/objects/info/alternates" "$qits_borrow" || qits_put "$git_dir/objects/info/alternates" "$qits_borrow" || exit 1
else
  rm -f -- "$git_dir/objects/info/alternates"
fi
qits_copy_packs "$qits_local/pack-*.idx" || exit 1
rm -rf -- "$qits_local"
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
  made="$made" mirrored="$mirrored" fetch="$fetch" mirror="$mirror" qits_nl="$qits_nl" \
  qits_borrow="$qits_borrow" qits_borrow_line="$qits_borrow_line" qits_local="$qits_local" \
  qits_store_config="$qits_store_config" qits_store_head="$qits_store_head" \
  bash -c "$stage2"
