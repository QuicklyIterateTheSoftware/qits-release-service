package system

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"qits.wohlben.eu/qits-system-golib/leases"
)

// standIn is qits-system as a transport: it answers each list with an empty one, after takes.
type standIn struct {
	mu    sync.Mutex
	takes time.Duration
	fails error
	asked int
}

func (q *standIn) is(takes time.Duration, fails error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.takes, q.fails = takes, fails
}

func (q *standIn) count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.asked
}

func (q *standIn) RoundTrip(r *http.Request) (*http.Response, error) {
	q.mu.Lock()
	q.asked++
	takes, fails := q.takes, q.fails
	q.mu.Unlock()
	if fails != nil {
		return nil, fails
	}
	select {
	case <-time.After(takes):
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
			at := time.Now()
			_, err := c.OwnLeases(ctx)
			arrived := err == nil || !strings.Contains(err.Error(), "asked again soon")
			if took := time.Since(at); took != takes || arrived != arrives || (err == nil) != answers {
				t.Errorf("%s: it took %s, arrived %v, %v", what, took, arrived, err)
			}
			if err != nil && (Lost(err) || Permanent(err)) {
				t.Errorf("%s: a lease is judged by %v", what, err)
			}
		}
		ctx := t.Context()
		q.is(25*time.Second, nil)
		asks("a slow answer", ctx, 25*time.Second, true, true)
		asks("and the next", ctx, 25*time.Second, true, true)

		// Neither one that is refused nor a caller that has no time says that it is silent.
		q.is(0, errors.New("connection refused"))
		asks("refused", ctx, 0, true, false)
		asks("refused again", ctx, 0, true, false)
		q.is(time.Hour, nil)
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

		// One hanging node is not a silent qits-system.
		short, over := context.WithTimeout(ctx, 10*time.Second)
		defer over()
		if err := c.Leases.EndImageBuild(short, "l1", "b1"); err == nil {
			t.Error("the end of an image build")
		}

		// Two that wait together are one silence.
		go func() {
			time.Sleep(time.Second)
			_, _ = c.OwnLeases(ctx)
		}()
		asks("the first without an answer", ctx, 30*time.Second, true, false)
		asks("in the pause", ctx, 0, false, false)
		if _, err := c.LogPage(ctx, "l1", ""); err == nil || errors.Is(err, ErrNoLog) {
			t.Errorf("a log in the pause: %v", err)
		}
		tried := func(what string, more int) {
			t.Helper()
			before := q.count()
			asks(what, ctx, 0, false, false)
			synctest.Wait()
			asks(what+", beside it", ctx, 0, false, false)
			if q.count() != before+more {
				t.Errorf("%s: %d were tried", what, q.count()-before)
			}
		}
		time.Sleep(pause + time.Second)
		tried("after it", 1)
		time.Sleep(trialTime + pause - time.Second)
		tried("in the next pause", 0)
		// It answers each time, but slower than some callers wait.
		q.is(12*time.Second, nil)
		time.Sleep(time.Second)
		tried("after that", 1)
		time.Sleep(12 * time.Second)
		synctest.Wait()
		asks("it answers", ctx, 12*time.Second, true, true)

		q.is(time.Hour, nil)
		asks("silent once more", ctx, 30*time.Second, true, false)
		q.is(0, errors.New("connection refused"))
		time.Sleep(pause)
		asks("it goes down", ctx, 0, false, false)
		synctest.Wait()
		asks("it is down", ctx, 0, true, false)
	})
}
