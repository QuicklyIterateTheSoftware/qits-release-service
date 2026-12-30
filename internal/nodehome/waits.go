package nodehome

import (
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/system"
)

// What waits says so in the log (qits-5342): the first release on a node hung, and only the
// page of its step knew. The waits of a step are told by internal/checkout, which knows its
// name; these are the others.
const (
	// tellAfter is how long something waits before the log says so, and tellAgain how long
	// until it says so again.
	tellAfter = 5 * time.Minute
	tellAgain = 30 * time.Minute
)

// told is a wait: since when, when it was seen last, and when the log said so.
type told struct{ since, seen, at time.Time }

// waiting is told of something that still waits, each time it is looked at. since is when it
// began, zero for now. The log says it after a while, with args.
func (s *Service) waiting(key string, since time.Time, message string, args ...any) {
	now := s.now()
	s.mu.Lock()
	if s.waits == nil {
		s.waits = map[string]told{}
	}
	for k, w := range s.waits {
		if now.Sub(w.seen) >= tellAgain {
			delete(s.waits, k)
		}
	}
	w, known := s.waits[key]
	if !known {
		w.since = now
	}
	if !since.IsZero() {
		w.since = since
	}
	w.seen = now
	tell := now.Sub(w.since) >= tellAfter && (w.at.IsZero() || now.Sub(w.at) >= tellAgain)
	if tell {
		w.at = now
	}
	s.waits[key] = w
	s.mu.Unlock()
	if tell {
		s.log().Warn(message, append(args, "since", w.since)...)
	}
}

// waited ends a wait.
func (s *Service) waited(key string) {
	s.mu.Lock()
	delete(s.waits, key)
	s.mu.Unlock()
}

// why says for each node why a request got no place there.
func why(rooms []system.Room, requires []string) string {
	var out []string
	for _, r := range rooms {
		switch {
		case r.Away != "":
			out = append(out, r.Name+": "+r.Away)
		case !r.Reports(requires):
			out = append(out, fmt.Sprintf("%s: it does not have %s", r.Name, strings.Join(requires, ", ")))
		case r.RequestsFree > 0 && r.FreeMB < r.BeginsMB:
			out = append(out, fmt.Sprintf("%s: %d MB are free, and a request begins with %d MB", r.Name, r.FreeMB, r.BeginsMB))
		case r.Detail != "":
			out = append(out, r.Name+": "+r.Detail)
		default:
			out = append(out, fmt.Sprintf("%s: %d places are free", r.Name, r.RequestsFree))
		}
	}
	return clip(strings.Join(out, "; "), 2000)
}
