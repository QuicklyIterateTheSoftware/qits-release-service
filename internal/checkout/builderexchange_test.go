package checkout_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/requests"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// A build whose node's builder is exchanged has not started (qits-5760): no time of it
// runs, a new process goes on with it, and it stops waiting with its request.
func TestAStepWaitsForTheExchangeOfTheBuilder(t *testing.T) {
	parallel(t)
	for _, end := range []string{"the builder is back", "the request is withdrawn"} {
		t.Run(end, func(t *testing.T) {
			f, tgt, id := pipelined(t, 1, "echo image-built")
			clk := f.clock()
			f.refuseCommand("image-built", fmt.Errorf("%w: the image builder of workstation is being exchanged", target.ErrNotReady))
			var waiting int64
			f.until("the build waits", func() bool {
				for _, s := range f.steps(id) {
					if strings.Contains(detail(s.Detail), "is being exchanged") {
						waiting = s.ID
						return true
					}
				}
				return false
			})
			for range 4 {
				clk.add(time.Minute)
				f.pass()
			}
			f.restart()
			f.pass()
			s := stepAt(f.steps(id), waiting)
			if s.State.String() != apigen.ReleaseStepStateLeased.String() || s.StartedAt != nil || s.Attempt != 1 {
				t.Fatalf("after 4 minutes and a restart it is %+v", s)
			}
			if end == "the request is withdrawn" {
				f.setState(id, requests.Withdrawn, nil)
				f.until("the step is over", func() bool {
					return stepAt(f.steps(id), waiting).State.String() == apigen.ReleaseStepStateSuperseded.String()
				})
				f.refuseCommand("", nil)
				for range 5 {
					clk.add(time.Minute)
					f.pass()
				}
				if n := ranScripts(tgt, "image-built"); n != 0 {
					t.Fatalf("the build of a withdrawn request ran %d times", n)
				}
				return
			}
			back := clk.now().Truncate(time.Microsecond) // as the database keeps it
			f.refuseCommand("", nil)
			f.until("the request is ready", f.all(id, checkout.Ready))
			s = stepAt(f.steps(id), waiting)
			if s.StartedAt == nil || s.StartedAt.Before(back) || s.Attempt != 1 || ranScripts(tgt, "image-built") != 1 {
				t.Fatalf("it started before the builder was back at %s, or not once: %+v", back, s)
			}
		})
	}
}
