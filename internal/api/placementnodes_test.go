package api_test

import (
	"fmt"
	"net/http"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The doors of the list of nodes at nodes-control (qits-5342): empty at first, and only an
// admin or the platform's delivery desk may change it.
func TestPlacementNodesDoors(t *testing.T) {
	const path = "/release/api/placement-nodes"
	env := testkit.Start(t)
	admin := client{t, env, env.Idp.Mint(t, "qits:admin")}
	names := func(body map[string]any) string {
		t.Helper()
		list, ok := body["nodes"].([]any)
		if !ok {
			t.Fatalf("no list: %v", body)
		}
		out := ""
		for i, n := range list {
			m := n.(map[string]any)
			if m["position"] != float64(i+1) || m["addedAt"] == nil || m["addedBy"] == "" {
				t.Errorf("%v", m)
			}
			out += fmt.Sprint(m["name"], " ")
		}
		return out
	}
	code, body := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "*"}, "qits:agent")}.do("GET", path, "")
	if code != http.StatusOK || names(body) != "" {
		t.Fatalf("before: %d %v", code, body)
	}
	for _, role := range []string{"qits:agent", "qits:desk"} {
		if code, body := (client{t, env, env.Idp.Mint(t, role)}).do("PUT", path, `{"nodes": ["ws-proof"]}`); code != http.StatusForbidden {
			t.Errorf("as %s: %d %v", role, code, body)
		}
	}
	other := map[string]any{"context_kind": "desk-delivery", "sub": "desk", "project": "00000000-0000-4000-8000-00000000000f"}
	if code, body := (client{t, env, env.Idp.MintWith(t, other, "qits:agent", "qits:desk", "qits:desk-admin")}).do("PUT", path, `{"nodes": ["ws-proof"]}`); code != http.StatusForbidden {
		t.Errorf("as the desk of another project: %d %v", code, body)
	}
	for _, bad := range []string{`{"nodes": ["nowhere"]}`, `{"nodes": ["ws-proof", "ws-proof"]}`} {
		if code, body := admin.do("PUT", path, bad); code != http.StatusBadRequest || body["code"] != "INVALID_PLACEMENT_NODES" {
			t.Errorf("%s: %d %v", bad, code, body)
		}
	}
	if code, body := admin.do("PUT", path, `{"nodes": ["ws-proof", "workstation"]}`); code != http.StatusOK || names(body) != "ws-proof workstation " {
		t.Errorf("listed: %d %v", code, body)
	}
	if code, body := admin.do("GET", path, ""); code != http.StatusOK || names(body) != "ws-proof workstation " {
		t.Errorf("read: %d %v", code, body)
	}
	desk := map[string]any{"context_kind": "desk-delivery", "sub": "desk"}
	platforms := client{t, env, env.Idp.MintWith(t, desk, "qits:agent", "qits:desk", "qits:desk-admin")}
	if code, body := platforms.do("PUT", path, `{"nodes": []}`); code != http.StatusOK || names(body) != "" {
		t.Errorf("emptied: %d %v", code, body)
	}
}
