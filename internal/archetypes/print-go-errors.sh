# qits-5594: prints the lines of the failed assertions of go test, for the errors of the failed step
# (qits-release's internal/failures). $1 is the events gotestsum wrote. go test marks them from Go
# 1.27 on ("OutputType":"error" and "error-continue"); an older one marks none, and nothing is
# printed. go test splits a line of more than about 1 KiB into several events, between which those of
# other packages may stand. They are printed as one, for half a token is not recognised as one, here
# or in any reader of the log. Of a line longer than 4 KiB the start is printed, up to a character
# that is in no token.
# With parallel tests only "error", the start of a message, is right (qits-5630): "error-continue" is
# also on lines of other tests, and lines of the message come without it. testing indents a new
# message by 4 spaces and its further lines by 8. So those of 8 belong to the message, marked or not,
# one of 4 ends it, and any other is stdout or stderr, which may stand inside it. What is printed
# without a mark gets "error-continue". The rule is in ReadGoErrors (internal/failures) too.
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
    function close_message(test) {
      if (test in message) { delete message[test]; messages-- }
      delete other[test]
    }
    { begins = /","OutputType":"error"/ }
    # Most lines of a large file end here: no message is open.
    !begins && !messages { next }
    /","OutputType":"frame"/ { next }
    { from = index($0, "\"Package\":") }
    !from { next }
    !/"Action":"output"/ {
      # The end of a test ends its message.
      if (/"Action":"fail"/ && (end = index($0, "\"Elapsed\":")) > from) {
        test = substr($0, from, end - from)
        if (test in open) show(test)
        close_message(test)
      }
      next
    }
    {
      at = index($0, "\"Output\":\"") + 10
      end = index($0, "\",\"OutputType\":\"error")
      if (!end) end = length($0) - 1
      if (at < from || end < at) next
      test = substr($0, from, at - 10 - from)
      if (!begins && !(test in message)) next
      piece = substr($0, at, end - at)
      # An odd number of backslashes before the n: a line end, not a backslash and an n.
      ended = piece ~ /(^|[^\\])(\\\\)*\\n$/
      if (begins) {
        # "error" starts a message, so what is open is whole: only its line end came without a mark.
        if (test in open) show(test)
        if (!(test in message)) { message[test] = 1; messages++ }
        delete other[test]
      } else if (test in other) {
        # The rest of a line of stdout or stderr, whatever it starts with.
        if (ended) delete other[test]
        next
      } else if (!(test in open) && piece !~ /^        /) {
        if (piece ~ /^    /) close_message(test)
        else if (!ended) other[test] = 1
        next
      }
      if (!(test in open)) {
        open[test] = 1; lines[test]++
        head[test] = substr($0, 1, at - 1); text[test] = ""
        tail[test] = begins ? substr($0, end) : "\",\"OutputType\":\"error-continue\"}"
      }
      if (length(text[test]) <= 4096) text[test] = text[test] piece
      if (ended) show(test)
    }
    END { if (!full) for (test in open) show(test) }' "$1" 2>/dev/null || :
}
