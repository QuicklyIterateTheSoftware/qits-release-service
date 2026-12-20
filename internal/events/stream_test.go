package events

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type staticToken string

func (t staticToken) Token(context.Context) (string, error) { return string(t), nil }

func TestWatchWakesOnlyForMatchingOwnerApp(t *testing.T) {
	var subscribed atomic.Value
	var gotAuth atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/events/stream" {
			http.NotFound(w, r)
			return
		}
		gotAuth.Store(r.Header.Get("Authorization"))
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
		_, msg, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		subscribed.Store(string(msg))
		// Other app's event (both string-encoded payload as qits-events sends and object payload) should be ignored.
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"name":"TargetExecChanged","payload":"{\"ownerApp\":\"qits-ci\"}"}`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"name":"TargetExecChanged","payload":{"ownerApp":"qits-workspaces"}}`))
		// Release service's event (string-encoded payload) should wake.
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"name":"TargetExecChanged","payload":"{\"ownerApp\":\"qits-release\"}"}`))
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	woke := make(chan struct{}, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		Watch(ctx, WatchOptions{
			EventsURL:      srv.URL,
			Tokens:         staticToken("tok-123"),
			OwnerApp:       "qits-release",
			InitialBackoff: 50 * time.Millisecond,
			OnWake:         func() { woke <- struct{}{} },
		})
	}()

	select {
	case <-woke:
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not wake on matching TargetExecChanged")
	}
	select {
	case <-woke:
		t.Fatal("Watch woke more than once (should ignore other ownerApp)")
	case <-time.After(150 * time.Millisecond):
	}
	cancel()
	<-done

	if gotAuth.Load() != "Bearer tok-123" {
		t.Fatalf("auth header = %v, want Bearer tok-123", gotAuth.Load())
	}
	var sub struct {
		Subscribe []string `json:"subscribe"`
	}
	if err := json.Unmarshal([]byte(subscribed.Load().(string)), &sub); err != nil {
		t.Fatalf("bad subscribe frame: %v", err)
	}
	if len(sub.Subscribe) != 2 || sub.Subscribe[0] != NameTargetLeaseChanged || sub.Subscribe[1] != NameTargetExecChanged {
		t.Fatalf("subscribe = %v", sub.Subscribe)
	}
}

func TestWatchReleaseWakeFiltersRelevantLeaseEvents(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		// Should wake OnWake only, not OnReleaseWake.
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"name":"TargetExecChanged","payload":{"ownerApp":"qits-release","state":"EXITED"}}`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"name":"TargetLeaseChanged","payload":{"ownerApp":"qits-release","slotType":"RELEASE","state":"RUNNING"}}`))
		// Should wake both OnWake and OnReleaseWake.
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"name":"TargetLeaseChanged","payload":{"ownerApp":"qits-release","slotType":"IMAGE_BUILD","state":"EXITED"}}`))
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"name":"TargetLeaseChanged","payload":{"ownerApp":"qits-release","slotType":"RELEASE","state":"FAILED"}}`))
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	woke := make(chan struct{}, 8)
	relWoke := make(chan struct{}, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		Watch(ctx, WatchOptions{
			EventsURL:      srv.URL,
			Tokens:         staticToken("tok-123"),
			OwnerApp:       "qits-release",
			InitialBackoff: 50 * time.Millisecond,
			OnWake:         func() { woke <- struct{}{} },
			OnReleaseWake:  func() { relWoke <- struct{}{} },
		})
	}()

	for range 4 {
		select {
		case <-woke:
		case <-time.After(5 * time.Second):
			t.Fatal("OnWake did not fire for all 4 events")
		}
	}
	for range 2 {
		select {
		case <-relWoke:
		case <-time.After(5 * time.Second):
			t.Fatal("OnReleaseWake did not fire for IMAGE_BUILD and terminal RELEASE lease events")
		}
	}
	select {
	case <-relWoke:
		t.Fatal("OnReleaseWake fired more than twice")
	case <-time.After(150 * time.Millisecond):
	}
	cancel()
	<-done
}
