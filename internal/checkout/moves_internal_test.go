package checkout

import (
	"testing"
	"time"
)

// A wait for room is timed per step (qits-3997): a step that waits after
// another one of the request waited starts its own wait, and a request
// that stays is logged once per wait.
func TestAWaitIsTimedPerStep(t *testing.T) {
	now := time.Date(2026, 12, 16, 13, 40, 0, 0, time.UTC)
	s := &Service{Now: func() time.Time { return now }}
	first := s.waited("r", 1)
	now = now.Add(50 * time.Second)
	if got := s.waited("r", 1); !got.Equal(first) {
		t.Fatalf("the same step's wait began again: %v, want %v", got, first)
	}
	if !s.keeps("r") || s.keeps("r") {
		t.Fatal("a request that stays is not logged exactly once")
	}
	now = now.Add(50 * time.Second)
	if got := s.waited("r", 2); !got.Equal(now) {
		t.Fatalf("the next step's wait counts from the earlier step's: %v, want %v", got, now)
	}
	if !s.keeps("r") {
		t.Fatal("a new wait is not logged")
	}
	if got := s.waited("r", 0); !got.IsZero() {
		t.Fatalf("no wait: %v", got)
	}
	if s.keeps("r") {
		t.Fatal("a request that does not wait is marked as staying")
	}
}
