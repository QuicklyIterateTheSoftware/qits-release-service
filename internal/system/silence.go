package system

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-system-golib/leases"
)

// A qits-system that takes connections and never answers holds up each call until its time is
// over, and a pass over the releases makes many (qits-5960). So after one such call the others
// fail at once, with the error that they would have had later: what it did not answer is
// unknown, never gone. After each pause one read is tried beside them, with all its time, and
// nobody waits for it. One that refuses connections costs no time and is always asked.

const (
	// noAnswerIn is after how long without an answer it counts as silent. It is a little less
	// than the 10 s that internal/nodehome gives it.
	noAnswerIn = 9 * time.Second
	pause      = 10 * time.Second
	// trialTime is how long a read that is tried gets, unless the client has a time of its own.
	trialTime = 30 * time.Second
)

// silence is what the calls of one Client know of qits-system together.
type silence struct {
	after, trial time.Duration
	mu           sync.Mutex
	silent       bool
	// trying: a read is on its way; until is the end of the pause.
	trying bool
	until  time.Time
}

// ask says whether a call is sent, and whether it is to be tried beside its caller instead.
func (s *silence) ask(read bool) (send, try bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case !s.silent:
		return true, false
	case s.trying || time.Now().Before(s.until):
		return false, false
	case read:
		s.trying = true
		return false, true
	}
	// A call that changes something cannot be tried without its caller.
	return true, false
}

// heard notes how a call went: with an answer or a refusal, or with nothing in time.
func (s *silence) heard(answered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.silent, s.until = !answered, time.Now().Add(pause)
}

// unlessSilent sends requests as next does, but none while qits-system is silent.
type unlessSilent struct {
	next http.RoundTripper
	s    *silence
}

// guarded is c with s before each of its requests.
func guarded(c http.Client, s *silence) *http.Client {
	next := c.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	c.Transport = unlessSilent{next, s}
	return &c
}

// ofRunner says whether qits-system asks the runner of a node for the answer: when that takes
// long, only the one node may hang.
func ofRunner(r *http.Request) bool {
	return strings.HasSuffix(r.URL.Path, "/log-page") || strings.Contains(r.URL.Path, "/image-builds/")
}

func (u unlessSilent) RoundTrip(r *http.Request) (*http.Response, error) {
	runner := ofRunner(r)
	send, try := u.s.ask(r.Method == http.MethodGet && !runner)
	if try {
		go u.try(r.Clone(context.WithoutCancel(r.Context())))
	}
	if !send {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, fmt.Errorf("it gave no answer a moment ago, and is asked again soon: %w", context.DeadlineExceeded)
	}
	began := time.Now()
	res, err := u.next.RoundTrip(r)
	waited, why := time.Since(began) >= u.s.after, r.Context().Err()
	switch {
	case err == nil:
		u.s.heard(true)
	case runner || errors.Is(why, context.Canceled) || !waited && why != nil:
		// The runner hangs, or the caller left or had little time: that says nothing.
	default:
		u.s.heard(!waited)
	}
	return res, err
}

// try sends the read r to learn whether qits-system answers again.
func (u unlessSilent) try(r *http.Request) {
	ctx, stop := context.WithTimeout(r.Context(), u.s.trial)
	defer stop()
	r = r.WithContext(ctx)
	r.Cancel = nil //nolint:staticcheck // http.Client's, for the caller that is gone
	res, err := u.next.RoundTrip(r)
	if err == nil {
		_, err = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}
	u.s.heard(err == nil || ctx.Err() == nil)
	u.s.mu.Lock()
	u.s.trying = false
	u.s.mu.Unlock()
}

// NoAnswer says whether err is that qits-system gave no answer of its own.
func NoAnswer(err error) bool {
	r, ok := errors.AsType[*leases.Refused](err)
	return ok && (r.Status == 0 || r.Status >= http.StatusInternalServerError)
}
