package nodescontrol_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
)

// What a container may certainly use (contract, section 14.4): the number of the change
// is compared, never the limit alone.
func TestLimitInForce(t *testing.T) {
	change := func(n int64) *int64 { return &n }
	for name, c := range map[string]struct {
		wanted int
		number int64
		force  *nodescontrol.MemoryInForce
		want   int
	}{
		"not known":                 {6000, 1, nil, 0},
		"of an unknown change":      {6000, 1, &nodescontrol.MemoryInForce{MemoryMB: 6000}, 0},
		"in force":                  {6000, 1, &nodescontrol.MemoryInForce{MemoryMB: 6000, Change: change(1)}, 6000},
		"a raise on its way":        {6000, 2, &nodescontrol.MemoryInForce{MemoryMB: 128, Change: change(1)}, 128},
		"a lower one on its way":    {3000, 2, &nodescontrol.MemoryInForce{MemoryMB: 6000, Change: change(1)}, 3000},
		"back up before it was low": {6000, 3, &nodescontrol.MemoryInForce{MemoryMB: 6000, Change: change(1)}, 0},
	} {
		got := nodescontrol.Container{MemoryMB: c.wanted, MemoryChange: c.number, MemoryInForce: c.force}.LimitMB()
		if got != c.want {
			t.Errorf("%s: %d MB, want %d", name, got, c.want)
		}
	}
}

type watcher struct {
	heard []string
	done  context.CancelFunc
}

func (w *watcher) Seen(c nodescontrol.Container) { w.heard = append(w.heard, c.ID+" "+c.State) }
func (w *watcher) Gone(id string)                { w.heard = append(w.heard, id+" gone"); w.done() }
func (w *watcher) SeenNode(n nodescontrol.LiveNode) {
	w.heard = append(w.heard, n.Target)
}
func (w *watcher) Lost(error) {}
func (w *watcher) Ready(has func(string) bool) {
	if has("a") && !has("b") {
		w.heard = append(w.heard, "ready")
	}
}

func TestWatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data:{"kind":"container","id":"a","row":{"id":"a","state":"running"}}

data:{"kind":"node","id":"n","row":{"id":"n","target":"laptop","freeMemoryMb":null}}

data:{"kind":"new","id":"x","row":{}}

data:{"kind":"ready"}

data:{"kind":"container","id":"a","gone":true}

`)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(t.Context())
	w := &watcher{done: cancel}
	if err := nodescontrol.New(srv.URL, token("abc")).Watch(ctx, w, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"a running", "laptop", "ready", "a gone"}; !slices.Equal(w.heard, want) {
		t.Errorf("heard %q, want %q", w.heard, want)
	}
}
