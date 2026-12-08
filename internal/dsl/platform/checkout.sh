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
        esac
        bad="worktrees/$n/${entry##*/}"
      done
    fi
    gitdir=$(cat -- "$admin/gitdir" 2>/dev/null)
    if [ -z "$bad" ]; then
      [ "$(cat -- "$admin/commondir" 2>/dev/null)" = "../.." ] || bad="worktrees/$n/commondir"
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
    mkdir -p "$git_dir/objects/pack" "$git_dir/objects/info" "$git_dir/refs/heads" "$git_dir/refs/qits" || { rmdir "$lock"; exit 1; }
    printf '%s\n' "$qits_store_config" > "$git_dir/config"
    printf '%s\n' "$qits_store_head" > "$git_dir/HEAD"
    made=1
  fi
  rmdir "$lock"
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
qits_git -C "$fetch" -c "credential.https://${qits_githost:-none}.helper=${qits_git_helper:-}" \
  fetch --quiet --no-tags --no-write-fetch-head -- "$url" "+refs/heads/$branch:refs/fetched" || exit 1
if ! qits_git -C "$fetch" cat-file -e "$sha^{commit}" 2>/dev/null; then
  echo "qits-release: $branch moved past $sha; fetching the commit itself"
  qits_git -C "$fetch" -c "credential.https://${qits_githost:-none}.helper=${qits_git_helper:-}" \
    fetch --quiet --no-tags --no-write-fetch-head -- "$url" "$sha" ||
    qits_refuse "the githost no longer has $sha of $branch; a newer move checks out its new commit"
fi
# A pack's name is the hash of its content: one the store has already (a checkout beside this
# one fetched the same objects) is not copied again. The index goes last, so git never sees a
# pack whose index is half written.
for idx in "$fetch"/objects/pack/pack-*.idx; do
  [ -f "$idx" ] || continue
  pack=${idx%.idx}.pack
  base=${pack##*/}
  base=${base%.pack}
  into=$git_dir/objects/pack
  [ -f "$into/$base.idx" ] && continue
  cp -- "$pack" "$into/.$base.pack.$$" && mv -f -- "$into/.$base.pack.$$" "$into/$base.pack" &&
    cp -- "$idx" "$into/.$base.idx.$$" && mv -f -- "$into/.$base.idx.$$" "$into/$base.idx" || exit 1
done
rm -rf -- "$fetch"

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
