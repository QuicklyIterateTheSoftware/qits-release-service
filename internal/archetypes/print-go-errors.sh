# qits-5594: prints the lines of the failed assertions of go test, for the errors of the failed step
# (qits-release's internal/failures). $1 is the events gotestsum wrote. go test marks them from Go
# 1.27 on ("OutputType":"error" and "error-continue"); an older one marks none, and nothing is
# printed. At most 64 KiB, and 10 lines of one test, so that a long diff leaves room for the others.
# Nothing depends on it: whatever fails here is silent, and it never changes the step's status.
print_go_errors() {
  LC_ALL=C awk '
    !/"OutputType":"error/ { next }
    {
      test = match($0, /"Package":.*"Output":/) ? substr($0, RSTART, RLENGTH) : ""
      if (lines[test]++ >= 10) next
      line = "qits-release-go-error: " $0
      size += length(line) + 1
      if (size > 65536) exit
      print line
    }' "$1" 2>/dev/null || :
}
