package failures_test

import (
	"strings"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/failures"
)

const workerHeap = "Error [ERR_WORKER_OUT_OF_MEMORY]: Worker terminated due to reaching memory limit: JS heap out of memory"

func heap(line string) failures.Failure {
	return failures.Failure{Kind: apigen.ReleaseStepFailureDtoKindError.String(), Name: "node", Lines: []string{line}}
}

// qits-5647: qlana-rr-221 and 222, steps 557951, 561182 and 561880. The
// compiler's worker ran out of heap; that is no compiler error.
func TestNodeOutOfItsHeapIsNoCompilerError(t *testing.T) {
	for _, step := range []string{"557951", "561182", "561880"} {
		got := failures.Summarize(read(t, "node-heap-"+step+".log"))
		if !got.NodeHeap {
			t.Errorf("step %s: not told as out of heap", step)
		}
		check(t, got, heap(workerHeap))
	}
	const fatal = "FATAL ERROR: Ineffective mark-compacts near heap limit Allocation failed - JavaScript heap out of memory"
	for _, before := range []string{"", "#12 34.56 "} {
		got := failures.Summarize("<--- Last few GCs --->\n\n" + before + fatal + "\n----- Native stack trace -----\n")
		if !got.NodeHeap {
			t.Errorf("%q: not told as out of heap", before+fatal)
		}
	}
}

// Real compiler errors beside it stay, and are then why the step failed.
func TestCompilerErrorsBesideNodeOutOfItsHeapAreShown(t *testing.T) {
	got := failures.Summarize("✘ [ERROR] TS2322: Type 'string' is not assignable to type 'number'. [plugin angular-compiler]\n\n    src/app/a.ts:2:8:\n\n" +
		read(t, "node-heap-557951.log"))
	if got.NodeHeap {
		t.Error("a step with a compiler error is told as out of heap")
	}
	check(t, got, compile("src/app/a.ts:2:8", "TS2322: Type 'string' is not assignable to type 'number'."), heap(workerHeap))
}

// The words in a test, a message or a source line are not node's own line, and
// a step whose tests failed failed for them.
func TestTheWordsOfAHeapErrorElsewhereAreNone(t *testing.T) {
	for _, log := range []string{
		" FAIL  src/a.spec.ts > tells a heap error\nAssertionError: expected 'x' to be '" + workerHeap + "'\n",
		" FAIL  src/a.spec.ts > tells a heap error\n" + workerHeap + "\n",
		"✓ tells 'JS heap out of memory'\nsrc/a.ts:3:1 - error TS2304: Cannot find name 'heap'.\n3 throw new Error('JS heap out of memory')\n",
		"      12 │ " + workerHeap + "\nlint failed\n",
		"log: FATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory\nlint failed\n",
		"Aborted (core dumped)\nCommand failed with exit code 134.\n",
	} {
		got := failures.Summarize(log)
		if got.NodeHeap || strings.Contains(got.Text(0), "- node") {
			t.Errorf("told as out of heap: %q", log)
		}
	}
}
