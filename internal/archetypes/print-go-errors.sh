# qits-5594: prints the lines of the failed assertions of go test, for the errors of the failed step
# (qits-release's internal/failures). $1 is the events gotestsum wrote. go test marks them from Go
# 1.27 on ("OutputType":"error" and "error-continue"); an older one marks none, and nothing is
# printed. go test splits a line of more than about 1 KiB into several events, between which those of
# other packages may stand. They are printed as one, for half a token is not recognised as one, here
# or in any reader of the log. Of a line longer than 4 KiB the start is printed, up to a character
# that is in no token.
# At most 64 KiB, and 10 lines of one test, so that a long diff leaves room for the others.
# Nothing depends on it: whatever fails here is silent, and it never changes the step's status.
print_go_errors() {
  LC_ALL=C awk '
    function show(test,    line) {
      line = text[test]
      if (length(line) > 4096) {
        line = substr(line, 1, 4096)
        sub(/[^ ",:;(){}|]*$/, "", line)
        line = line "…\\n"
      }
      line = "qits-release-go-error: " head[test] line tail[test]
      delete open[test]
      if (lines[test] > 10) return
      size += length(line) + 1
      if (size > 65536) { full = 1; exit }
      print line
    }
    !/","OutputType":"error/ { next }
    {
      from = index($0, "\"Package\":"); at = index($0, "\"Output\":\"") + 10; end = index($0, "\",\"OutputType\":\"error")
      if (!from || at < from || end < at) next
      test = substr($0, from, at - from)
      # "error" starts a message, so what is open is whole: only its line end came without a mark.
      if (test in open && /","OutputType":"error"/) show(test)
      if (!(test in open)) {
        open[test] = 1; lines[test]++
        head[test] = substr($0, 1, at - 1); text[test] = ""; tail[test] = substr($0, end)
      }
      piece = substr($0, at, end - at)
      if (length(text[test]) <= 4096) text[test] = text[test] piece
      # An odd number of backslashes before the n: a line end, not a backslash and an n.
      if (piece ~ /(^|[^\\])(\\\\)*\\n$/) show(test)
    }
    END { if (!full) for (test in open) show(test) }' "$1" 2>/dev/null || :
}
