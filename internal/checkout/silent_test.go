package checkout_test

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/checkout"
	"qits.wohlben.eu/qits-release-service/internal/nodehome"
	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-release-service/internal/target/systemtarget"
	"qits.wohlben.eu/qits-system-golib/leases"
)

// A qits-system that takes calls and answers none holds up the listed nodes once, and not in
// each pass and at each question (qits-5960): with the real client, as time is what it is about.
func TestASilentQitsSystemHoldsUpOnce(t *testing.T) {
	for name, before := range map[string]int{"after some passes": 3, "from the start of the process": 0} {
		t.Run(name, func(t *testing.T) {
			var silent atomic.Bool
			var unanswered atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if silent.Load() {
					unanswered.Add(1)
					<-r.Context().Done()
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch path := strings.TrimPrefix(r.URL.Path, "/system/api"); path {
				case "/leases", "/targets":
					fmt.Fprint(w, "[]")
				case "/targets/capacity":
					fmt.Fprint(w, `{"slotType":"RELEASE","targets":[]}`)
				case "/release-preparer":
					fmt.Fprint(w, `{"ownerApp":"qits-release","spec":{"image":"tools"},"specHash":"h","leases":[]}`)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)

			f := newFixture(t)
			n := f.useNodes(20000)
			const patience = 500 * time.Millisecond
			sys, err := system.New(leases.Options{URL: srv.URL, Client: &http.Client{Timeout: patience}})
			if err != nil {
				t.Fatal(err)
			}
			log := &lines{}
			f.s.Log = slog.New(slog.NewTextHandler(log, nil))
			was := n.home
			n.home = &nodehome.Service{DB: was.DB, QitsSystem: sys, Leases: systemtarget.New(sys.Leases, leases.LeaseSpec{Image: "tools"}), API: n.api,
				Files: n.files, Logger: f.s.Log, Now: was.Now, Subject: was.Subject, TypicalMB: was.TypicalMB}
			n.Containers = n.home.Containers()
			f.s.System = n.home.System()
			f.s.UsePipeline(n, 2)
			for range before {
				f.pass()
			}
			silent.Store(true)
			began := time.Now()
			f.repo.Commit("main", ".config/qits/release-steps.yml", stepsWith("true"))
			r, _ := f.folded()
			n.until("the request is ready", f.all(r.ID, checkout.Ready))
			for range 5 {
				f.pass()
			}
			// It is asked again after a pause of 10 s, which a slow machine may reach.
			if got, most := int(unanswered.Load()), 1+int(time.Since(began)/(10*time.Second)); got == 0 || got > most {
				t.Errorf("it was asked %d times in %s", got, time.Since(began))
			}
			if got := log.count("image could not be synced"); before == 0 && got != 1 || got > 1 {
				t.Errorf("the log says %d times that the preparers' image is not synced", got)
			}
		})
	}
}

// lines is a log that is counted.
type lines struct {
	mu  sync.Mutex
	all strings.Builder
}

func (l *lines) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.all.Write(b)
}

func (l *lines) count(what string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.all.String(), what)
}
