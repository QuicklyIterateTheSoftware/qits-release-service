# qits_maven_wrapper installs the worktree's Maven wrapper distribution before the step's script
# runs ./mvnw (qits-4767). mvnw takes any folder at its distribution's path as an installed Maven,
# and it puts the folder there with a mv from /tmp, which is a copy, file by file, as the volume is
# another file system. So a second step meets a half copied folder (bin/mvn: not found), and a copy
# that was cut off breaks every later step of the volume.
#
# Here the repository's own mvnw installs into a directory of its own on the volume, and the
# finished folder gets its name by one rename. The installation alone runs under a lock, never a
# build: a flock on wrapper/qits, which the kernel drops with the process that holds it. A record in
# that directory, written last, names the folder a wrapper (its script and its properties) uses. A
# folder without one is of unknown origin: it stays when it holds every file of the new one (a
# running Maven may use it), else the new one replaces it.
qits_maven_wrapper() {
  [ -x ./mvnw ] && [ -f ./.mvn/wrapper/maven-wrapper.properties ] || return 0
  if ! command -v flock > /dev/null; then
    echo "qits-release: this image has no flock, so ./mvnw installs Maven itself, unguarded" >&2
    return 0
  fi
  qits_mvnw_dir=$MAVEN_USER_HOME/wrapper
  qits_mvnw_key=$({ printf '%s\n' "${MVNW_REPOURL:-}" && cat ./mvnw ./.mvn/wrapper/maven-wrapper.properties; } | sha256sum | cut -c1-64) || return 1
  ! qits_maven_installed || return 0
  (qits_into "$QITS_RELEASE_ROOT" cache/m2/wrapper/qits store) || return
  (
    exec 9< "$qits_mvnw_dir/qits" || exit 1
    qits_mvnw_wait=${QITS_MAVEN_WRAPPER_WAIT_SECONDS:-300}
    qits_mvnw_waited=0
    until flock -n 9; do
      if [ "$qits_mvnw_waited" -ge "$qits_mvnw_wait" ]; then
        echo "qits-release: another step of this request still installs the Maven wrapper's distribution after ${qits_mvnw_waited}s (it holds the lock on $qits_mvnw_dir/qits); this step gives up" >&2
        exit 1
      fi
      [ "$qits_mvnw_waited" -gt 0 ] || echo "qits-release: waiting for another step of this request, which installs the Maven wrapper's distribution (the lock on $qits_mvnw_dir/qits, at most ${qits_mvnw_wait}s)" >&2
      sleep 1
      qits_mvnw_waited=$((qits_mvnw_waited + 1))
    done
    ! qits_maven_installed || exit 0
    # Only the lock's holder has a stage: any other was left by a step that was cut off.
    rm -rf -- "$qits_mvnw_dir/qits"/stage.*
    qits_mvnw_stage=$(mktemp -d "$qits_mvnw_dir/qits/stage.XXXXXX") || exit 1
    trap 'rm -rf -- "$qits_mvnw_stage"' EXIT
    # Without the lock's descriptor, so nothing it leaves running keeps the lock.
    qits_mvnw_status=0
    MAVEN_USER_HOME=$qits_mvnw_stage ./mvnw --version > "$QITS_STEP_TMP/mvnw.log" 2>&1 9<&- || qits_mvnw_status=$?
    if [ "$qits_mvnw_status" -ne 0 ]; then
      cat "$QITS_STEP_TMP/mvnw.log" >&2
      echo "qits-release: ./mvnw could not install its Maven distribution (exit $qits_mvnw_status)" >&2
      exit "$qits_mvnw_status"
    fi
    set -- "$qits_mvnw_stage"/wrapper/dists/*/*
    # A mvnw that installs nothing there is not the Maven wrapper: nothing to guard.
    [ "$#" -eq 1 ] && [ -d "$1" ] || exit 0
    qits_mvnw_home=${1#"$qits_mvnw_stage/wrapper/"}
    qits_mvnw_at=$qits_mvnw_dir/$qits_mvnw_home
    if [ -e "$qits_mvnw_at" ] && ! qits_maven_holds "$1" "$qits_mvnw_at"; then
      echo "qits-release: the Maven distribution at $qits_mvnw_at is incomplete (its installation was cut off); it is replaced" >&2
      mv -T -- "$qits_mvnw_at" "$qits_mvnw_stage/incomplete" || exit 1
    fi
    if [ ! -e "$qits_mvnw_at" ]; then
      mkdir -p -- "${qits_mvnw_at%/*}" && mv -T -- "$1" "$qits_mvnw_at" || exit 1
    fi
    printf '%s\n' "$qits_mvnw_home" > "$qits_mvnw_stage/record" &&
      mv -- "$qits_mvnw_stage/record" "$qits_mvnw_dir/qits/$qits_mvnw_key" || exit 1
  )
}
# qits_maven_installed says whether this wrapper's distribution is recorded as complete and is there.
qits_maven_installed() {
  [ -f "$qits_mvnw_dir/qits/$qits_mvnw_key" ] &&
    qits_mvnw_home=$(cat "$qits_mvnw_dir/qits/$qits_mvnw_key") &&
    qits_maven_starts "$qits_mvnw_dir/$qits_mvnw_home"
}
qits_maven_starts() {
  [ -x "$1/bin/mvn" ] || [ -x "$1/bin/mvnd.sh" ]
}
# qits_maven_holds NEW OLD says whether OLD holds every file of NEW, unchanged. OLD may hold more:
# two mvnw that install at once leave the second folder inside the first.
qits_maven_holds() {
  qits_maven_starts "$2" && [ -z "$(LC_ALL=C diff -rq -- "$1" "$2" 2>&1 | grep -vF "Only in $2")" ]
}
