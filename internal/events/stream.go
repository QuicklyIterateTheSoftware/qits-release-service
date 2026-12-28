package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
)

// The qits-system event that wakes the release service's step and automation
// loops immediately instead of waiting for the next polling tick: a lease's
// change. qits-system's own stream tells every change (FollowLeases); this
// event is to stay for the outcomes (qits-5566). A step's end is not qits-system's: the step daemon reports it to
// this service (internal/daemonhost, Hub.OnEnded), which wakes the loops.
const NameTargetLeaseChanged = "TargetLeaseChanged"

// TokenSource mints the service's bearer token for the event stream upgrade.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// WatchOptions configures the live WebSocket subscriber to qits-events' /events/stream.
type WatchOptions struct {
	// EventsURL is qits-events' origin (http(s)://host[:port]). When empty,
	// falls back to QITS_EVENTS_URL, then https://events.qits.<Domain>.
	EventsURL string
	Domain    string
	Tokens    TokenSource
	// OwnerApp filters events whose payload carries an ownerApp field (e.g.
	// "qits-release-service"). Empty wakes on every matching event name.
	OwnerApp string
	// Names is the list of event names to subscribe to. Defaults to
	// TargetLeaseChanged.
	Names []string
	// OnWake is called whenever a matching event arrives.
	OnWake func()
	// OnReleaseWake, when set, is called when a lease event can advance
	// release-phase work directly (a shared-builder IMAGE_BUILD lease change,
	// or a RELEASE container lease reaching a terminal state).
	OnReleaseWake func()
	Logger        *slog.Logger
	// PingInterval keeps idle streams alive across IPVS/VIP timeouts. Default 30s.
	PingInterval time.Duration
	// InitialBackoff and MaxBackoff bound reconnect pauses. Defaults 1s and 30s.
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
}

type streamFrame struct {
	Name    string          `json:"name"`
	Payload json.RawMessage `json:"payload"`
}

type wakePayload struct {
	OwnerApp string `json:"ownerApp"`
	SlotType string `json:"slotType"`
	State    string `json:"state"`
}

// Watch keeps a live WebSocket open to qits-events' /events/stream and invokes
// OnWake whenever a matching TargetLeaseChanged arrives.
// Returns immediately when QITS_EVENTSTREAM_ENABLED=false or OnWake is nil.
// Any drop is logged and redialled until ctx ends; the periodic step ticker
// stays as the safety fallback across disconnects.
func Watch(ctx context.Context, opts WatchOptions) {
	if opts.OnWake == nil || strings.EqualFold(strings.TrimSpace(os.Getenv("QITS_EVENTSTREAM_ENABLED")), "false") {
		return
	}
	base := strings.TrimRight(strings.TrimSpace(opts.EventsURL), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(os.Getenv("QITS_EVENTS_URL")), "/")
	}
	if base == "" && opts.Domain != "" {
		base = "https://events.qits." + opts.Domain
	}
	if base == "" {
		return
	}
	wsURL := streamURL(base)
	names := opts.Names
	if len(names) == 0 {
		names = []string{NameTargetLeaseChanged}
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	pingEvery := opts.PingInterval
	if pingEvery <= 0 {
		pingEvery = 30 * time.Second
	}
	initialBackoff := opts.InitialBackoff
	if initialBackoff <= 0 {
		initialBackoff = time.Second
	}
	maxBackoff := opts.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = 30 * time.Second
	}

	backoff := initialBackoff
	for ctx.Err() == nil {
		connectedAt := time.Now()
		err := watchOnce(ctx, wsURL, names, opts.OwnerApp, opts.Tokens, opts.OnWake, opts.OnReleaseWake, pingEvery)
		if ctx.Err() != nil {
			return
		}
		if time.Since(connectedAt) > 10*time.Second {
			backoff = initialBackoff
		}
		log.Debug("event stream wake connection ended; reconnecting", "url", wsURL, "backoff", backoff, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func watchOnce(ctx context.Context, wsURL string, names []string, ownerApp string, tokens TokenSource, onWake, onReleaseWake func(), pingEvery time.Duration) error {
	headers := http.Header{}
	if tokens != nil {
		tok, err := tokens.Token(ctx)
		if err != nil {
			return err
		}
		if tok != "" {
			headers.Set("Authorization", "Bearer "+tok)
		}
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, 15*time.Second)
	conn, _, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{HTTPHeader: headers})
	cancelDial()
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
	conn.SetReadLimit(1 << 20)

	sub, err := json.Marshal(map[string]any{"subscribe": names})
	if err != nil {
		return err
	}
	writeCtx, cancelWrite := context.WithTimeout(ctx, 10*time.Second)
	err = conn.Write(writeCtx, websocket.MessageText, sub)
	cancelWrite()
	if err != nil {
		return err
	}

	readCtx, cancelRead := context.WithCancel(ctx)
	defer cancelRead()
	go func() {
		t := time.NewTicker(pingEvery)
		defer t.Stop()
		for {
			select {
			case <-readCtx.Done():
				return
			case <-t.C:
				pctx, cancel := context.WithTimeout(readCtx, 10*time.Second)
				perr := conn.Ping(pctx)
				cancel()
				if perr != nil {
					cancelRead()
					return
				}
			}
		}
	}()

	for {
		_, data, err := conn.Read(readCtx)
		if err != nil {
			return err
		}
		var frame streamFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}
		var p wakePayload
		if len(frame.Payload) > 0 {
			raw := frame.Payload
			var asString string
			if json.Unmarshal(raw, &asString) == nil {
				raw = []byte(asString)
			}
			_ = json.Unmarshal(raw, &p)
			if ownerApp != "" && p.OwnerApp != "" && p.OwnerApp != ownerApp {
				continue
			}
		}
		onWake()
		if onReleaseWake != nil && frame.Name == NameTargetLeaseChanged && shouldWakeRelease(p) {
			onReleaseWake()
		}
	}
}

func shouldWakeRelease(p wakePayload) bool {
	if p.SlotType == "IMAGE_BUILD" {
		return true
	}
	if p.SlotType == "RELEASE" {
		switch p.State {
		case "EXITED", "FAILED", "ENDED":
			return true
		}
	}
	return false
}

func streamURL(base string) string {
	switch {
	case strings.HasPrefix(base, "https://"):
		return "wss://" + strings.TrimPrefix(base, "https://") + "/events/stream"
	case strings.HasPrefix(base, "http://"):
		return "ws://" + strings.TrimPrefix(base, "http://") + "/events/stream"
	default:
		return base + "/events/stream"
	}
}
