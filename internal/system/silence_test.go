package system

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"qits.wohlben.eu/qits-system-golib/leases"
)

// standIn is qits-system as a transport: it answers each list with an empty one, after takes.
type standIn struct {
	takes time.Duration
	fails error
	asked int
}

func (q *standIn) RoundTrip(r *http.Request) (*http.Response, error) {
	q.asked++
	if q.fails != nil {
		return nil, q.fails
	}
	select {
	case <-time.After(q.takes):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-r.Cancel: //nolint:staticcheck // how http.Client ends a request of a transport that is not its own
		return nil, errors.New("canceled")
	}
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("[]")), Request: r}, nil
}

func TestASilentQitsSystemIsNotAskedByEachCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &standIn{}
		c, err := New(leases.Options{URL: "http://system.example", Client: &http.Client{Transport: q, Timeout: 30 * time.Second}})
		if err != nil {
			t.Fatal(err)
		}
		// asks makes a call, which is to take that long, and to arrive or not.
		asks := func(what string, ctx context.Context, takes time.Duration, arrives, answers bool) {
			t.Helper()
			before, at := q.asked, time.Now()
			_, err := c.OwnLeases(ctx)
			if took := time.Since(at); took != takes || (q.asked > before) != arrives || (err == nil) != answers {
				t.Errorf("%s: it took %s, arrived %v, %v", what, took, q.asked > before, err)
			}
			if err != nil && (Lost(err) || Permanent(err)) {
				t.Errorf("%s: a lease is judged by %v", what, err)
			}
		}
		ctx := t.Context()
		q.takes = 25 * time.Second
		asks("a slow answer", ctx, 25*time.Second, true, true)
		asks("and the next", ctx, 25*time.Second, true, true)

		// Neither one that is refused nor a caller that has no time says that it is silent.
		q.fails = errors.New("connection refused")
		asks("refused", ctx, 0, true, false)
		asks("refused again", ctx, 0, true, false)
		q.fails, q.takes = nil, time.Hour
		hurry, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		asks("in a hurry", hurry, time.Second, true, false)
		gone, leave := context.WithCancel(ctx)
		time.AfterFunc(20*time.Second, leave)
		asks("a caller that leaves", gone, 20*time.Second, true, false)
		read, end := context.WithTimeout(ctx, 40*time.Second)
		defer end()
		if _, err := c.LogPage(read, "l1", ""); err == nil {
			t.Error("a log")
		}

		asks("the first without an answer", ctx, 30*time.Second, true, false)
		asks("in the pause", ctx, 0, false, false)
		if _, err := c.LogPage(ctx, "l1", ""); err == nil || errors.Is(err, ErrNoLog) {
			t.Errorf("a log in the pause: %v", err)
		}
		time.Sleep(firstPause)
		asks("after it", ctx, 10*time.Second, true, false)
		time.Sleep(nextPause - time.Second)
		asks("in the longer pause", ctx, 0, false, false)
		time.Sleep(time.Second)
		// While one asks, the others do not wait too.
		time.AfterFunc(time.Second, func() { asks("beside the one that asks", ctx, 0, false, false) })
		asks("after the longer one", ctx, 10*time.Second, true, false)

		time.Sleep(nextPause)
		q.fails = errors.New("connection refused")
		asks("it goes down", ctx, 0, true, false)
		asks("it is down", ctx, 0, true, false)
		q.fails, q.takes = nil, time.Hour
		asks("silent once more", ctx, 30*time.Second, true, false)
		time.Sleep(firstPause)
		q.takes = 5 * time.Second
		asks("it answers again", ctx, 5*time.Second, true, true)
		q.takes = 25 * time.Second
		asks("and has its time again", ctx, 25*time.Second, true, true)
	})
}
