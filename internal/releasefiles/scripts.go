package releasefiles

import "qits.wohlben.eu/qits-integrations-golib/workspacefill"

// The scripts of the keeper. It runs them as root, in bash, through its step daemon.
// QITS_FILES_ROOT is workspacefill.Releases there, which is Root of the node,
// QITS_FILL_ROOT is workspacefill.Root (parent of mirror/githost and releases), and
// QITS_FILES_GO is the node's Go cache; a test has directories of its own.
//
// Root and what begins with a '.' in it belong to root and nobody else may write there.
// What is below belongs to steps, which may run at the same time and may have made any
// link. So no script goes through a link of theirs, and what deletes begins at a directory
// it stands in, after a look where that really is.
//
// Each may be cut off at any place, when the keeper is exchanged, and run again.

const scriptHead = `set -euo pipefail
export LC_ALL=C
umask 022
root=$(cd -P -- "$QITS_FILES_ROOT" && pwd -P)
[ "$root" != / ] || { echo 'the root of the machine is no place for releases' >&2; exit 1; }
cd -P -- "$root"
refuse() { echo "$1" >&2; exit 1; }
own_directory() {
  [ ! -L "$1" ] || refuse "$1 is a link"
  [ -d "$1" ] || mkdir -- "$1"
  chmod 0755 -- "$1"
}
`

// entryHead checks the names, though the service has made them: a wrong one would be
// deleted.
const entryHead = scriptHead + `key=$QITS_FILES_KEY id=$QITS_FILES_ID store=${QITS_FILES_STORE:-}
[[ $key =~ ^[a-z0-9][a-z0-9-]{0,99}$ ]] || refuse "no work key: $key"
[[ $id =~ ^[0-9a-f]{8}-[0-9a-f-]{27}$ ]] || refuse "no id of a directory: $id"
[[ $store =~ ^[a-z0-9]*$ ]] || refuse "no name of a store: $store"
own_directory .purged
entry=.purged/$key.$id
`

// makeScript makes a request's directory with its git store (hardlinked from the node's
// git mirror via workspacefill.BareScript when the mirror holds the repository, qits-5405),
// and gives it links to the pnpm store of its repository (qits-5495). What is there stays.
// The files of the store are linked, as pnpm links them into node_modules, and pnpm's index
// is copied, since pnpm writes it.
//
// The directory is put together aside and appears whole, with the git and pnpm stores. The
// preparer takes a request's first step once the directory is there, and every step makes the
// caches that are missing: a store that came later found cache in its place, and the
// request downloaded its packages (qits-5342). For the same reason one that is there
// already gets no store.
//
// A lock on .pnpm keeps the stores as they are while they are linked: deleteScript and
// sweepScript wait for it. Without a store, or when linking takes longer than a download,
// the request downloads its packages. When the mirror does not hold the repository or linking
// fails, an empty git/ directory is created so checkout.sh or release-commit falls back to the
// git host (qits-5087). Hardlinked packfiles keep the mirror's owner and mode untouched.
var makeScript = entryHead + `if [ -e "$entry" ] || [ -L "$entry" ]; then echo ended; exit 0; fi
aside=.making/$key.$id store_in=.pnpm/.in.$key.$id linked= git_linked=
project_id=${QITS_FILES_PROJECT_ID:-} repo_name=${QITS_FILES_REPO:-} fill_root=${QITS_FILL_ROOT:-}
link_git() {
  local bare_script
  IFS= read -r -d '' bare_script <<'QITS_BARE_LINK_EOF' || true
` + workspacefill.BareScript() + `
QITS_BARE_LINK_EOF
  QITS_FILL_ROOT="$fill_root" sh -c "$bare_script" qits-bare-link "$project_id" "$repo_name" "$root/$aside/git" "$QITS_FILES_USER"
}
copy_store() (
  set -e
  own_directory .pnpm
  rm -rf --one-file-system -- "$store_in"
  exec 9< .pnpm
  flock -s -w "$QITS_FILES_LINK_SECONDS" 9
  if [ -L ".pnpm/$store" ] || [ ! -d ".pnpm/$store" ]; then exit 0; fi
  to=$root/$store_in
  mkdir -- "$to" "$to/pnpm"
  cd -P -- ".pnpm/$store"
  for v in v*; do
    if [ -L "$v" ] || [ -L "$v/files" ] || [ ! -d "$v/files" ]; then continue; fi
    mkdir -- "$to/pnpm/$v"
    for f in "$v"/*; do
      if [ -L "$f" ] || [ ! -f "$f" ]; then continue; fi
      cat -- "$f" > "$to/pnpm/$f"
      chown -h -- "$QITS_FILES_USER" "$to/pnpm/$f"
    done
    timeout --foreground "$QITS_FILES_LINK_SECONDS" cp -al -- "$v/files" "$to/pnpm/$v/"
    chown -h -- "$QITS_FILES_USER" "$to/pnpm/$v"
  done
  chown -h -- "$QITS_FILES_USER" "$to" "$to/pnpm"
)
if [ ! -e "$key" ] && [ ! -L "$key" ]; then
  own_directory .making
  rm -rf --one-file-system -- "$aside"
  mkdir -- "$aside"
  if [ -n "$project_id" ] && [ -n "$repo_name" ]; then
    # Not "link_git || ...": set -e would not count inside.
    set +e; link_git; st=$?; set -e
    if [ "$st" != 0 ]; then
      rm -rf --one-file-system -- "$aside/git"
      mkdir -- "$aside/git"
      chown -h -- "$QITS_FILES_USER" "$aside/git"
      git_linked="the git store was not linked"
    fi
  else
    mkdir -- "$aside/git"
    chown -h -- "$QITS_FILES_USER" "$aside/git"
  fi
  if [ -n "$store" ]; then
    # Not "copy_store || ...": set -e would not count inside.
    set +e; copy_store; st=$?; set -e
    if [ "$st" != 0 ]; then
      linked="the pnpm store of $store was not linked"
    elif [ -d "$store_in" ]; then
      mv -T -- "$store_in" "$aside/cache"
      linked=linked
    fi
  fi
  chown -h -- "$QITS_FILES_USER" "$aside"
  # It may have ended meanwhile.
  if [ -e "$entry" ] || [ -L "$entry" ]; then rm -rf --one-file-system -- "$aside"; echo ended; exit 0; fi
  mv -T -- "$aside" "$key"
fi
[ ! -L "$key" ] || refuse "$key is a link"
chown -h -- "$QITS_FILES_USER" "$key"
cd -P -- "$key"
[ "$(pwd -P)" = "$root/$key" ] || refuse "$key is somewhere else"
[ ! -L git ] || refuse "$key/git is a link"
[ -d git ] || mkdir -- git
chown -h -- "$QITS_FILES_USER" git
cd -P -- "$root"
echo made
[ -z "$linked" ] || echo "$linked"
[ -z "$git_linked" ] || echo "$git_linked"
# What a failed or cut off run left: last, as the first step does not wait for it.
[ -L .pnpm ] || rm -rf --one-file-system -- "$store_in" || true
`

// moveScript takes an ended directory out of the way of a later one of the same name.
// The entry is made even when there is nothing to move: once it is there, this directory
// has been moved, and what has its name now is another one.
const moveScript = entryHead + `if [ -e "$entry" ] || [ -L "$entry" ]; then echo moved; exit 0; fi
if [ -e "$key" ] || [ -L "$key" ]; then mv -T -- "$key" "$entry"; else mkdir -- "$entry"; fi
echo moved
`

// deleteScript deletes a moved directory, after its pnpm store became its repository's:
// without the files that no request uses any more, so a store does not grow. pnpm links a
// file it installs into node_modules: a request that has none installed nothing, and hands
// nothing on. (The runner of qits-system counts the links of the store's files, which
// other requests of the repository have too.)
const deleteScript = entryHead + `hand_on() (
  set -e
  own_directory .pnpm
  at=.pnpm/$store mine=$entry/cache/pnpm
  if [ -L "$entry" ] || [ -L "$entry/cache" ] || [ -L "$mine" ] || [ ! -d "$mine" ]; then exit 0; fi
  if [ -z "$(find "$entry" -xdev -path "$entry/cache" -prune -o -path '*/node_modules/*' -type f -links +1 -print -quit)" ]; then exit 0; fi
  # Requests that link the store now get it whole; the next ones get this one.
  exec 9< .pnpm
  flock -w 600 9
  rm -rf --one-file-system -- .pnpm/.old
  if [ -e "$at" ] || [ -L "$at" ]; then mv -T -- "$at" .pnpm/.old; fi
  mv -T -- "$mine" "$at"
  rm -rf --one-file-system -- .pnpm/.old
  find "$at" -xdev -path '*/files/*' -type f -links 1 -delete
  touch -h -- "$at"
  echo kept
)
if [ -n "$store" ]; then
  set +e; hand_on; st=$?; set -e
  [ "$st" = 0 ] || echo "the pnpm store of $store was not handed on"
fi
rm -rf --one-file-system -- "$entry"
# Of a make that was cut off.
[ -L .pnpm ] || rm -rf --one-file-system -- ".pnpm/.in.$key.$id"
[ -L .making ] || rm -rf --one-file-system -- ".making/$key.$id"
echo deleted
`

// sweepScript deletes the pnpm stores that no request handed on for a day, of the Go
// cache (qits-5474) the days before QITS_FILES_DAY and the compiled results that nobody
// used for hours, and during Stage 2 entries older than QITS_FILES_LEGACY_MINUTES under
// QITS_FILES_LEGACY (/legacy-releases) so pre-cutover release directories drain cleanly
// (qits-5405). The steps own the days, and may put a link in the place of one at any
// moment: the script goes into each and looks where it is.
const sweepScript = scriptHead + `if [ ! -L .pnpm ] && [ -d .pnpm ]; then
  cd -P -- .pnpm
  [ "$(pwd -P)" = "$root/.pnpm" ] || refuse '.pnpm is somewhere else'
  exec 9< . # as in deleteScript
  flock -w 600 9
  find . -ignore_readdir_race -xdev -mindepth 1 -maxdepth 1 -mmin "+$QITS_FILES_STORE_MINUTES" -print0 |
    while IFS= read -r -d '' s; do rm -rf --one-file-system -- "$s"; printf 'store %q\n' "${s#./}"; done
  exec 9<&-
fi
[[ $QITS_FILES_DAY =~ ^[0-9]{8}$ ]] || refuse "no day: $QITS_FILES_DAY"
go=$(cd -P -- "$QITS_FILES_GO" && pwd -P)
[ "$go" != / ] || refuse 'the root of the machine is no Go cache'
cd -P -- "$go"
for d in [0-9][0-9][0-9][0-9][0-9][0-9][0-9][0-9]; do
  if [ -L "$d" ] || [ ! -d "$d" ]; then continue; fi
  if [ "$d" -lt "$QITS_FILES_DAY" ]; then rm -rf --one-file-system -- "$d"; echo "day $d"; continue; fi
  (
    cd -P -- "$d/build" 2>/dev/null && [ "$(pwd -P)" = "$go/$d/build" ] || exit 0
    find . -xdev -type f -mmin "+$QITS_FILES_GO_MINUTES" -delete
  )
done
legacy=${QITS_FILES_LEGACY:-}
legacy_minutes=${QITS_FILES_LEGACY_MINUTES:-1440}
if [ -n "$legacy" ] && [ ! -L "$legacy" ] && [ -d "$legacy" ]; then
  [[ $legacy_minutes =~ ^[0-9]+$ ]] || refuse "no legacy minutes: $legacy_minutes"
  legacy=$(cd -P -- "$legacy" && pwd -P)
  [ "$legacy" != / ] || refuse 'the root of the machine is no legacy release directory'
  cd -P -- "$legacy"
  find . -ignore_readdir_race -xdev -mindepth 1 -maxdepth 1 -mmin "+$legacy_minutes" -print0 |
    while IFS= read -r -d '' l; do
      if [ ! -L "$l" ] && [ -d "$l" ] && [ -n "$(find "$l" -ignore_readdir_race -xdev -mmin "-$legacy_minutes" -print -quit 2>/dev/null)" ]; then
        continue
      fi
      rm -rf --one-file-system -- "$l"
      printf 'legacy %q\n' "${l#./}"
    done
fi
`
