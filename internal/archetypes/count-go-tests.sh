# qits-5228: prints how many tests of go test ended so far, for the count of the running step
# (qits-release's internal/testcount). $1 is the events gotestsum writes, $2 the module's name.
# It runs beside the tests: every 10 s it reads what is new of the events, and prints a line when
# the count changed. TERM ends it, with a last count; so does the end of this script. Nothing
# depends on it: whatever fails here ends it alone, silently.
count_go_tests() {
  set +e
  stop='' last='' nap='' file='' state=''
  trap 'stop=1; kill "$nap" 2>/dev/null' TERM
  # A TERM that comes during a count is followed by one more: that count may have read too early.
  while [ -z "$last" ] && kill -0 "$$" 2>/dev/null; do
    if [ -z "$stop" ]; then
      sleep 10 &
      nap=$!
      [ -z "$stop" ] || kill "$nap"
      wait "$nap"
    fi
    last=$stop
    if [ -z "$file" ]; then
      [ -f "$1" ] || continue
      exec 3< "$1"
      file=open
    fi
    # The open file keeps its place: each awk reads on from where the last one ended. state is the
    # numbers so far, how many failed tests were named, and the packages with one.
    out=$(LC_ALL=C QITS_TESTS="$state" awk -v module="$2" '
      function field(key) {
        if (!match($0, "\"" key "\":\"([^\"\\\\]|\\\\.)*\"")) return ""
        return substr($0, RSTART + length(key) + 4, RLENGTH - length(key) - 5)
      }
      function fails(name) {
        failed++; run++
        if (named++ < 20) lines = lines "\nqits-release-tests: " module " failed " package " " substr(name, 1, 300)
      }
      BEGIN {
        n = split(ENVIRON["QITS_TESTS"], old, " ")
        run = old[1] + 0; failed = old[2] + 0; skipped = old[3] + 0; named = old[4] + 0
        for (i = 5; i <= n; i++) bad[old[i]] = 1
      }
      !/"Action":"(pass|fail|skip)"/ { next }
      { package = field("Package"); test = field("Test") }
      test != "" && /"Action":"fail"/ { fails(test); bad[package] = 1; next }
      test != "" { run++; if ($0 ~ /"Action":"skip"/) skipped++; next }
      # A package that failed with no failed test did not build, or its TestMain failed.
      /"Action":"fail"/ && !(package in bad) { fails("TestMain") }
      { delete bad[package] }
      END {
        printf "%d %d %d %d", run, failed, skipped, named
        for (package in bad) printf " %s", package
        printf "%s", lines
        if (run != old[1] + 0)
          printf "\nqits-release-tests: %s %d run, %d failed, %d skipped", module, run, failed, skipped
      }' <&3) || return 0
    lines=${out#*"
"}
    [ "$lines" = "$out" ] || printf '%s\n' "$lines"
    state=${out%%"
"*}
  done
}
