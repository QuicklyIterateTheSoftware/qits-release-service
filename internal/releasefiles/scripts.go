package releasefiles

// The scripts of the keeper. It runs them as root, in bash, through its step daemon.
// QITS_FILES_ROOT is /work there, which is Root of the node, and QITS_FILES_GO the node's
// Go cache; a test has directories of its own.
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

// makeScript makes a request's directory with its git store, and gives it links to the
// pnpm store of its repository (qits-5495). What is there stays. The files of the store
// are linked, as pnpm links them into node_modules, and pnpm's index is copied, since
// pnpm writes it. The store is put together aside and moved in whole; without one the
// request downloads its packages.
const makeScript = entryHead + `if [ -e "$entry" ] || [ -L "$entry" ]; then echo ended; exit 0; fi
[ ! -L "$key" ] || refuse "$key is a link"
[ -d "$key" ] || mkdir -- "$key"
chown -h -- "$QITS_FILES_USER" "$key"
cd -P -- "$key"
[ "$(pwd -P)" = "$root/$key" ] || refuse "$key is somewhere else"
[ ! -L git ] || refuse "$key/git is a link"
[ -d git ] || mkdir -- git
chown -h -- "$QITS_FILES_USER" git
cd -P -- "$root"
echo made
link_store() (
  set -e
  own_directory .pnpm
  from=.pnpm/$store aside=.pnpm/.in.$key.$id
  if [ -L "$from" ] || [ ! -d "$from" ] || [ -e "$key/cache" ] || [ -L "$key/cache" ]; then exit 0; fi
  rm -rf --one-file-system -- "$aside"
  mkdir -- "$aside" "$aside/pnpm"
  for v in "$from"/v*; do
    if [ -L "$v" ] || [ -L "$v/files" ] || [ ! -d "$v/files" ]; then continue; fi
    to=$aside/pnpm/${v##*/}
    mkdir -- "$to"
    for f in "$v"/*; do
      if [ -L "$f" ] || [ ! -f "$f" ]; then continue; fi
      cat -- "$f" > "$to/${f##*/}"
      chown -h -- "$QITS_FILES_USER" "$to/${f##*/}"
    done
    cp -al -- "$v/files" "$to/"
    chown -h -- "$QITS_FILES_USER" "$to"
  done
  chown -h -- "$QITS_FILES_USER" "$aside" "$aside/pnpm"
  mv -T -- "$aside" "$key/cache"
  echo linked
)
if [ -n "$store" ]; then
  # Not "link_store || ...": set -e would not count inside.
  set +e; link_store; st=$?; set -e
  [ "$st" = 0 ] || echo "the pnpm store of $store was not linked"
fi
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
echo deleted
`

// sweepScript deletes the pnpm stores that no request handed on for a day, and of the Go
// cache (qits-5474) the days before QITS_FILES_DAY and the compiled results that nobody
// used for hours. The steps own the days, and may put a link in the place of one at any
// moment: the script goes into each and looks where it is.
const sweepScript = scriptHead + `if [ ! -L .pnpm ] && [ -d .pnpm ]; then
  cd -P -- .pnpm
  [ "$(pwd -P)" = "$root/.pnpm" ] || refuse '.pnpm is somewhere else'
  find . -xdev -mindepth 1 -maxdepth 1 -mmin "+$QITS_FILES_STORE_MINUTES" -print0 |
    while IFS= read -r -d '' s; do rm -rf --one-file-system -- "$s"; printf 'store %q\n' "${s#./}"; done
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
`

// objectsScript says whether the preparer sees the objects of a repository in the node's
// git mirror. A container that mounts a directory which is not there fails.
const objectsScript = `if [ -d "$QITS_FILES_OBJECTS" ] && [ ! -L "$QITS_FILES_OBJECTS" ]; then echo there; else echo missing; fi
`
