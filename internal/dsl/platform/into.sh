# qits_into BASE REL [make|store] goes into BASE/REL, never through a link (qits-4252). The volume
# is written by steps that run the repository's code, and the preparer shows every request's
# directory: a link in place of a directory would lead a platform step into another request's.
# So it enters one directory at a time by its bare name, and before it makes one, and at the end,
# it asks the kernel where it is (the pwd program: bash's own answer is made from the path). It
# then stands in that directory itself, so nothing renamed or linked afterwards moves it, and
# mkdir without -p follows no link. With "make" it makes what is missing; "store" does so too,
# and leaves out the look at the end, for a directory that is only made.
# It answers 2 for a link and 1 when a directory cannot be made or entered, and says which.
qits_into() {
  cd -P -- "$1" || return 1
  qits_into_at=$PWD # BASE is the runner's: no step can rename it
  qits_into_rest=$2
  qits_into_nl='
' # the look below keeps a newline that ends a name
  while [ -n "$qits_into_rest" ]; do
    qits_into_dir=${qits_into_rest%%/*}
    case "$qits_into_rest" in
      */*) qits_into_rest=${qits_into_rest#*/} ;;
      *) qits_into_rest= ;;
    esac
    case "$qits_into_dir" in
      '' | .) continue ;;
      ..)
        echo "qits-release: $2 leaves $1" >&2
        return 2 ;;
    esac
    [ ! -L "./$qits_into_dir" ] || qits_into_link "/$qits_into_dir" || return 2
    if [ -n "${3:-}" ] && [ ! -d "./$qits_into_dir" ]; then
      [ "$(/bin/pwd -P && echo x)" = "$qits_into_at${qits_into_nl}x" ] || qits_into_link || return 2
      # Another step of the request may make it at the same time.
      mkdir -- "./$qits_into_dir" 2> /dev/null || [ -d "./$qits_into_dir" ] || mkdir -- "./$qits_into_dir" || return 1
    fi
    cd -P -- "./$qits_into_dir" || return 1
    qits_into_at=${qits_into_at%/}/$qits_into_dir
  done
  [ "${3:-}" = store ] || [ "$(/bin/pwd -P && echo x)" = "$qits_into_at${qits_into_nl}x" ] || qits_into_link || return 2
}
qits_into_link() {
  echo "qits-release: $qits_into_at${1:-} is a link; a step that ran the repository's code may have planted it" >&2
  # The link outlives the step, and no rerun gives the request another volume.
  echo "qits-release: if a rerun meets this link again, move the request to a new volume on another node (qits release-request relocate --request <id>), then rerun the step" >&2
  return 2
}
# qits_copy SRC DST writes a new file DST with what is in SRC. A DST that is a link by now is
# replaced, never followed. Not cp SRC DST (qits-5574): cp asks where SRC has holes, and for a file
# written a moment ago ZFS answers only once the whole pool is on the disks, up to a minute later.
# A pipe has no holes to ask for. It has the mode 0600, which DST would get too: --no-preserve=mode
# gives DST the mode of any new file. A cat that fails says so past the pipe, as sh has no pipefail.
qits_copy() {
  qits_copy_failed=$({ { cat -- "$1" || echo cat >&3; } |
    cp -T --no-preserve=mode --remove-destination -- /dev/stdin "$2"; } 3>&1) && [ -z "$qits_copy_failed" ]
}
