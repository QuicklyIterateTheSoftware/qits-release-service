# qits-5474: go test runs with -coverpkg=./..., so a package gets its coverage counters once and not
# once more, with all that imports it, for every package's tests. In return each test program names
# every line of the module: 38 packages made 44 MB of 1 MB. This keeps each block once, hit when any
# test hit it. When it fails, the profile stays as go wrote it.
merge_go_cover() {
  [ -f "$1" ] || return 0
  LC_ALL=C awk '
    NR == 1 { print; next }
    { block = $1 " " $2 }
    !(block in hits) { order[++n] = block; hits[block] = 0 }
    $3 + 0 > hits[block] { hits[block] = $3 + 0 }
    END { for (i = 1; i <= n; i++) print order[i], hits[order[i]] }' "$1" > "$1.merged" && mv -f "$1.merged" "$1" || rm -f "$1.merged"
}
