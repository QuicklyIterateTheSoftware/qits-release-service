package api_test

import (
	"fmt"
	"net/http"
	"testing"

	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The image builders' doors (qits-5760): no node is switched on before somebody says
// so, and only an admin or the platform's delivery desk may.
func TestImageBuilderDoors(t *testing.T) {
	const path = "/release/api/image-builders"
	env := testkit.Start(t)
	admin := client{t, env, env.Idp.Mint(t, "qits:admin")}
	builders := func(body map[string]any) []any {
		t.Helper()
		list, ok := body["builders"].([]any)
		if !ok {
			t.Fatalf("no list: %v", body)
		}
		return list
	}
	code, body := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "*"}, "qits:agent")}.do("GET", path, "")
	if code != http.StatusOK || len(builders(body)) != 0 {
		t.Fatalf("before: %d %v", code, body)
	}
	for _, role := range []string{"qits:agent", "qits:desk"} {
		for _, method := range []string{"PUT", "DELETE"} {
			if code, body := (client{t, env, env.Idp.Mint(t, role)}).do(method, path+"/workstation", `{}`); code != http.StatusForbidden {
				t.Errorf("%s as %s: %d %v", method, role, code, body)
			}
		}
	}
	desk := map[string]any{"context_kind": "desk-delivery", "sub": "desk"}
	platforms := client{t, env, env.Idp.MintWith(t, desk, "qits:agent", "qits:desk", "qits:desk-admin")}
	if code, body := platforms.do("DELETE", path+"/workstation", ""); code != http.StatusOK {
		t.Errorf("as the platform's desk: %d %v", code, body)
	}
	for _, c := range []struct {
		node, body string
		code       int
		says       string
	}{
		{"nowhere", `{}`, http.StatusNotFound, "UNKNOWN_NODE"},
		{"workstation", `{"memoryMb": 512}`, http.StatusBadRequest, "INVALID_MEMORY"},
	} {
		if code, body := admin.do("PUT", path+"/"+c.node, c.body); code != c.code || body["code"] != c.says {
			t.Errorf("%s %s: %d %v", c.node, c.body, code, body)
		}
	}
	for _, c := range []struct {
		body string
		want float64
	}{{`{}`, 6144}, {`{"memoryMb": 8192}`, 8192}, {`{}`, 8192}} {
		code, body := admin.do("PUT", path+"/workstation", c.body)
		if code != http.StatusOK || len(builders(body)) != 1 {
			t.Fatalf("switched on: %d %v", code, body)
		}
		b := builders(body)[0].(map[string]any)
		if b["node"] != "workstation" || b["on"] != true || b["usable"] != false || b["memoryMb"] != c.want {
			t.Errorf("%s: %v", c.body, b)
		}
	}
	code, body = admin.do("DELETE", path+"/workstation", "")
	if code != http.StatusOK || fmt.Sprint(builders(body)[0].(map[string]any)["on"]) != "false" {
		t.Errorf("switched off: %d %v", code, body)
	}
}
