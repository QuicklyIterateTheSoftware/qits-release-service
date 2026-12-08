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
	if BoundLines(log, "") != "" || BoundLines(log, "short") != "" {
		t.Fatal("a bad nonce kept lines")
	}
	if !IsWorktree("/workspace/rel/2026.1.1") || IsWorktree("/workspace/rel/../x") {
		t.Fatal("IsWorktree")
	}
}
