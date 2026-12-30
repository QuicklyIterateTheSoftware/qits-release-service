package system

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// A qits-system that takes connections and never answers holds up each call until its time is
// over, and a pass over the releases makes many (qits-5960). So after one such call the others
// fail at once for a while, with the error that they would have had later: what it did not
// answer is unknown, never gone. One that refuses connections costs no time and is always asked.

const (
	// noAnswerIn is after how long without an answer it counts as silent. It is a little less
	// than the 10 s that internal/nodehome gives it.
	noAnswerIn = 9 * time.Second
	// The pause after the first call without an answer, and after further ones in a row.
	firstPause, nextPause = 10 * time.Second, 30 * time.Second
)

// silence is what the calls of one Client know of qits-system together.
type silence struct {
	after time.Duration
	mu    sync.Mutex
	// row is how many calls in a row had no answer; until is the end of the pause.
	row   int
	until time.Time
}

// ask says whether a call may be sent now, and whether it is the first after a pause. The others
// wait for what that one learns.
func (s *silence) ask() (ok, again bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.row == 0 {
		return true, false
	}
	if time.Now().Before(s.until) {
		return false, true
	}
	s.until = time.Now().Add(firstPause)
	return true, true
}

// heard notes how a call went: with an answer or a refusal, or with nothing in time.
func (s *silence) heard(answered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if answered {
		s.row = 0
		return
	}
	pause := firstPause
	if s.row > 0 {
		pause = nextPause
	}
	s.row++
	s.until = time.Now().Add(pause)
}

// unlessSilent sends requests as next does, but none during a pause.
type unlessSilent struct {
	next http.RoundTripper
	s    *silence
	// logs: a read of a log also takes long when only the runner that has it does not answer.
	logs bool
}

// guarded is c with s before each of its requests.
func guarded(c http.Client, s *silence, logs bool) *http.Client {
	next := c.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	c.Transport = unlessSilent{next, s, logs}
	return &c
}

func (u unlessSilent) RoundTrip(r *http.Request) (*http.Response, error) {
	ok, again := u.s.ask()
	if !ok {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, fmt.Errorf("it gave no answer a moment ago, and is asked again soon: %w", context.DeadlineExceeded)
	}
	stop := context.CancelFunc(func() {})
	if again && r.Method == http.MethodGet {
		// Nobody expects much of it now. What changes something keeps its time.
		var ctx context.Context
		ctx, stop = context.WithTimeout(r.Context(), u.s.after*10/9)
		r = r.WithContext(ctx)
	}
	began := time.Now()
	res, err := u.next.RoundTrip(r)
	if err != nil {
		why := r.Context().Err()
		stop()
		switch waited := time.Since(began) >= u.s.after; {
		case u.logs || errors.Is(why, context.Canceled) || !waited && why != nil:
			// The caller left, or had little time: that says nothing.
		default:
			u.s.heard(!waited)
		}
		return nil, err
	}
	u.s.heard(true)
	res.Body = &endsWith{res.Body, stop}
	return res, nil
}

// endsWith is a body that ends the time limit of its request when it is closed.
type endsWith struct {
	io.ReadCloser
	stop context.CancelFunc
}

func (b *endsWith) Close() error {
	defer b.stop()
	return b.ReadCloser.Close()
}
