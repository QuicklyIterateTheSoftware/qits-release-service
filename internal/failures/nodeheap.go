package failures

import "regexp"

// nodeHeap is the line node itself prints when a process or a worker thread
// reached the limit of its JavaScript heap (qits-5647): V8's fatal error, and
// the error of a worker thread, which its parent prints. It is the whole line,
// so the words in a test's message or a source line are none. An image build
// leads it with the build step's number and time.
var nodeHeap = regexp.MustCompile(`^(?:(?:#\d+ )?\d+\.\d+ )?\s*(?:` +
	`FATAL ERROR: .*\bAllocation failed - JavaScript heap out of memory|` +
	`(?:Uncaught )?Error(?: \[ERR_WORKER_OUT_OF_MEMORY\])?: Worker terminated due to reaching memory limit: JS heap out of memory` +
	`)\s*$`)

// nodeHeapLine is the first line of lines that node printed when it ran out of
// its heap, "" without one.
func nodeHeapLine(lines []string) string {
	for _, l := range lines {
		if nodeHeap.MatchString(l) {
			return l
		}
	}
	return ""
}

// endedByNodeHeap says whether the text of an esbuild error, below its
// heading, is node's own heap error: Angular reports a compiler worker that
// died so as "Angular compilation diagnostics failed."
func endedByNodeHeap(below []string) bool {
	for _, l := range below[:min(len(below), 3)] {
		if esbuildError.MatchString(l) {
			return false
		}
		if nodeHeap.MatchString(l) {
			return true
		}
	}
	return false
}
