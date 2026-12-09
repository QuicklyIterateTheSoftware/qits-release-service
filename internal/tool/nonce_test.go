package tool

import "testing"

func TestNonceBinding(t *testing.T) {
	n := "0123456789abcdef0123456789abcdef"
	env := func(k string) string { return map[string]string{EnvNonce: n}[k] }
	if Bound(env) != n+" " || Bound(func(string) string { return "x" }) != "" {
		t.Fatal("Bound")
	}
	log := "a\n" + n + " qits-x: 1\nfedcba9876543210fedcba9876543210 qits-x: 2\n  " + n + " qits-x: 3"
	if got := BoundLines(log, n); got != "qits-x: 1\nqits-x: 3" {
		t.Fatalf("%q", got)
	}
	// As qits-system's log pages have it: each line led by docker's time
	// (2026-12-09, qbuio-rr-4: "it printed no report summary").
	stamped := "2026-12-09T01:50:18.552706123Z " + n + " qits-x: 1\n2026-12-09T01:50:18Z qits-x: 2\n2026-12-09T01:50:19+01:00 " + n + " qits-x: 3\n"
	if got := BoundLines(stamped, n); got != "qits-x: 1\nqits-x: 3" {
		t.Fatalf("%q", got)
	}
	if BoundLines(log, "") != "" || BoundLines(log, "short") != "" {
		t.Fatal("a bad nonce kept lines")
	}
	if !IsWorktree("/workspace/rel/2026.1.1") || IsWorktree("/workspace/rel/../x") {
		t.Fatal("IsWorktree")
	}
}
