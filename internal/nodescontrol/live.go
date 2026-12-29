package nodescontrol

import (
	"context"
	"encoding/json"
	"log/slog"

	"qits.wohlben.eu/qits-integrations-golib/live"
)

// LiveNode is a node on the live stream (section 14.10).
type LiveNode struct {
	ID     string `json:"id"`
	Target string `json:"target"`
	// FreeMemoryMB is what a new container can have there now, whoever asks; nil while
	// the node takes none.
	FreeMemoryMB *int64 `json:"freeMemoryMb"`
	// Services are all that have an allotment or a container there.
	Services    []ServiceMemory `json:"services"`
	Maintenance *Maintenance    `json:"maintenance"`
}

// Watcher hears what the live stream says. Its functions are called one at a time, and
// must not block.
type Watcher interface {
	// Seen gets a container as it is now, after each connect and after each change.
	Seen(Container)
	// Gone gets the id of one that nodes-control does not know any more.
	Gone(id string)
	// SeenNode gets a node, likewise.
	SeenNode(LiveNode)
	// Ready is called once the whole state came; has says whether it had the container.
	Ready(has func(id string) bool)
	// Lost is called when the stream ends or cannot be opened: what was seen may be out
	// of date until the next Ready. It ends about every five minutes, with the token.
	Lost(error)
}

// Watch reads the live stream until ctx ends, and connects again whenever it breaks.
func (c *Client) Watch(ctx context.Context, w Watcher, log *slog.Logger) error {
	return live.Listen(ctx, live.ListenOptions{URL: c.BaseURL + "/nodes/api/live", HTTP: c.HTTP, Log: log,
		Frame: func(m live.Message) {
			switch {
			case m.Kind == "container" && m.Gone:
				w.Gone(m.ID)
			case m.Kind == "container":
				var row Container
				if err := json.Unmarshal(m.Row, &row); err != nil || row.ID == "" {
					log.Error("a container on the live stream of nodes-control is not readable", "container", m.ID, "error", err)
					return
				}
				w.Seen(row)
			case m.Kind == "node" && !m.Gone:
				var row LiveNode
				if err := json.Unmarshal(m.Row, &row); err != nil || row.ID == "" {
					log.Error("a node on the live stream of nodes-control is not readable", "node", m.ID, "error", err)
					return
				}
				w.SeenNode(row)
			}
		},
		Ready: func(s live.State) { w.Ready(func(id string) bool { return s.Has("container", id) }) },
		Lost:  w.Lost,
	})
}
