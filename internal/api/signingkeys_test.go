package api_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"software.sslmate.com/src/go-pkcs12"

	"qits.wohlben.eu/qits-release-service/internal/events"
	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

const keyPath = "/release/api/signing-keys/android"

func smallKey(t *testing.T) signingkeys.Keystore {
	t.Helper()
	ks, err := signingkeys.Generate("wohlben.eu", 2048, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return ks
}

func importBody(t *testing.T, ks signingkeys.Keystore) string {
	b, _ := json.Marshal(map[string]string{"keystore": base64.StdEncoding.EncodeToString(ks.PKCS12), "password": ks.Password})
	return string(b)
}

// The signing key's doors (qits-4180): read by the request reads' roles,
// written and exported by a person's admin sign-in or an admin agent
// (qits-5558); generated once, imported once, exported on its fingerprint,
// each export an event naming the admin. No event holds the key.
func TestSigningKeyDoors(t *testing.T) {
	t.Run("a person", func(t *testing.T) {
		env := testkit.Start(t)
		signingKeyDoors(t, env, client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice", "credential_type": "cli"}, "qits:admin")}, "alice")
	})
	t.Run("an admin agent", func(t *testing.T) {
		env := testkit.Start(t)
		signingKeyDoors(t, env, adminAgent(t, env, "p1"), "agent:"+foxID)
	})
}

func signingKeyDoors(t *testing.T, env *testkit.Env, admin client, name string) {
	generated, other := smallKey(t), smallKey(t)
	env.Deps.SigningKeys.Generate = func(string, time.Time) (signingkeys.Keystore, error) { return generated, nil }
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "*"}, "qits:agent")}

	if code, body := agent.do("GET", keyPath, ""); code != http.StatusNotFound || body["code"] != "no-signing-key" {
		t.Fatalf("before a key: %d %v", code, body)
	}
	// Agents, the desk and the desk admin never write or export the key.
	for _, role := range []string{"qits:agent", "qits:desk", "qits:desk-admin"} {
		c := client{t, env, env.Idp.Mint(t, role)}
		for _, call := range [][2]string{{"POST", keyPath}, {"PUT", keyPath + "/keystore"}, {"POST", keyPath + "/export"}} {
			if code, body := c.do(call[0], call[1], `{}`); code != http.StatusForbidden {
				t.Errorf("%s %s as %s: %d %v", call[0], call[1], role, code, body)
			}
		}
	}

	code, body := admin.do("POST", keyPath, "")
	if code != http.StatusCreated || body["certificateSha256"] != generated.Fingerprint || body["source"] != "generated" ||
		body["createdBy"] != name || body["kind"] != "android" || body["createdAt"] == nil {
		t.Fatalf("generate: %d %v", code, body)
	}
	if got := env.Bus.Of(events.NameSigningKeyCreated); len(got) != 1 || got[0].Payload != (events.SigningKeyCreated{
		Kind: "android", CertificateSha256: generated.Fingerprint, Source: "generated", CreatedBy: name}) {
		t.Fatalf("created events: %+v", got)
	}
	if code, body = agent.do("GET", keyPath, ""); code != http.StatusOK || body["certificateSha256"] != generated.Fingerprint {
		t.Fatalf("read: %d %v", code, body)
	}
	if code, body = admin.do("POST", keyPath, ""); code != http.StatusConflict || body["code"] != "signing-key-exists" {
		t.Fatalf("a second generate: %d %v", code, body)
	}

	if code, body = admin.do("PUT", keyPath+"/keystore", importBody(t, generated)); code != http.StatusOK ||
		body["certificateSha256"] != generated.Fingerprint || body["source"] != "generated" {
		t.Fatalf("the same key imported: %d %v", code, body)
	}
	code, body = admin.do("PUT", keyPath+"/keystore", importBody(t, other))
	if msg, _ := body["message"].(string); code != http.StatusConflict || body["code"] != "signing-key-differs" ||
		!strings.Contains(msg, generated.Fingerprint) || !strings.Contains(msg, other.Fingerprint) {
		t.Fatalf("another key imported: %d %v", code, body)
	}
	if code, body = admin.do("PUT", keyPath+"/keystore", `{"keystore":"!!","password":"x"}`); code != http.StatusBadRequest ||
		body["code"] != "invalid-keystore" {
		t.Fatalf("no base64: %d %v", code, body)
	}

	if code, body = admin.do("POST", keyPath+"/export", `{"confirm":"`+other.Fingerprint+`"}`); code != http.StatusBadRequest ||
		body["code"] != "confirm-mismatch" {
		t.Fatalf("export on another fingerprint: %d %v", code, body)
	}
	code, body = admin.do("POST", keyPath+"/export", `{"confirm":"`+generated.Fingerprint+`"}`)
	if code != http.StatusOK || body["alias"] != "qits-release" || body["password"] != generated.Password ||
		body["certificateSha256"] != generated.Fingerprint {
		t.Fatalf("export: %d %v", code, body)
	}
	raw, _ := base64.StdEncoding.DecodeString(body["keystore"].(string))
	if _, cert, err := pkcs12.Decode(raw, body["password"].(string)); err != nil || signingkeys.Fingerprint(cert.Raw) != generated.Fingerprint {
		t.Fatalf("the exported keystore: %v", err)
	}
	exported := env.Bus.Of(events.NameSigningKeyExported)
	if len(exported) != 1 {
		t.Fatalf("exported events: %+v", exported)
	}
	if e := exported[0].Payload.(events.SigningKeyExported); e.ExportedBy != name || e.CertificateSha256 != generated.Fingerprint || e.Kind != "android" {
		t.Fatalf("exported: %+v", e)
	}
	for _, event := range env.Bus.Names() {
		all, _ := json.Marshal(env.Bus.Of(event))
		if strings.Contains(string(all), generated.Password) || strings.Contains(string(all), body["keystore"].(string)) {
			t.Fatalf("the event %s holds the key", event)
		}
	}
}

// A fresh import is 201; without a sealing key every door but the read is
// 503 sealing-key-missing.
func TestSigningKeyImportAndNoSealingKey(t *testing.T) {
	env := testkit.Start(t)
	ks := smallKey(t)
	admin := client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice"}, "qits:admin")}
	code, body := admin.do("PUT", keyPath+"/keystore", importBody(t, ks))
	if code != http.StatusCreated || body["source"] != "imported" || body["certificateSha256"] != ks.Fingerprint {
		t.Fatalf("import: %d %v", code, body)
	}
	env.Deps.SigningKeys.Sealer = nil
	if code, body = admin.do("GET", keyPath, ""); code != http.StatusOK {
		t.Fatalf("read without a sealing key: %d %v", code, body)
	}
	for _, call := range [][3]string{{"POST", keyPath, ""}, {"PUT", keyPath + "/keystore", importBody(t, ks)},
		{"POST", keyPath + "/export", `{"confirm":"` + ks.Fingerprint + `"}`}} {
		if code, body := admin.do(call[0], call[1], call[2]); code != http.StatusServiceUnavailable || body["code"] != "sealing-key-missing" {
			t.Errorf("%s %s: %d %v", call[0], call[1], code, body)
		}
	}
}

const daemonKeyPath = "/release/api/signing-keys/daemon"

func TestDaemonSigningKeyDoors(t *testing.T) {
	t.Run("a person", func(t *testing.T) {
		env := testkit.Start(t)
		daemonSigningKeyDoors(t, env, client{t, env, env.Idp.MintWith(t, map[string]any{"preferred_username": "alice", "credential_type": "cli"}, "qits:admin")}, "alice")
	})
	t.Run("an admin agent", func(t *testing.T) {
		env := testkit.Start(t)
		daemonSigningKeyDoors(t, env, adminAgent(t, env, "p1"), "agent:"+foxID)
	})
}

func daemonSigningKeyDoors(t *testing.T, env *testkit.Env, admin client, name string) {
	agent := client{t, env, env.Idp.MintWith(t, map[string]any{"project": "*"}, "qits:agent")}
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}

	// Empty list before any key exists; readable by agent and system.
	for _, reader := range []client{admin, agent, sys} {
		code, body := reader.do("GET", daemonKeyPath, "")
		keys, _ := body["keys"].([]any)
		if code != http.StatusOK || len(keys) != 0 {
			t.Fatalf("empty GET: %d %v", code, body)
		}
	}
	// Desk and desk-admin are refused on GET; agent, desk, desk-admin are refused on POST/DELETE.
	for _, role := range []string{"qits:desk", "qits:desk-admin"} {
		c := client{t, env, env.Idp.Mint(t, role)}
		if code, body := c.do("GET", daemonKeyPath, ""); code != http.StatusForbidden {
			t.Errorf("GET %s as %s: %d %v", daemonKeyPath, role, code, body)
		}
	}
	for _, role := range []string{"qits:agent", "qits:desk", "qits:desk-admin"} {
		c := client{t, env, env.Idp.Mint(t, role)}
		for _, call := range [][2]string{{"POST", daemonKeyPath}, {"DELETE", daemonKeyPath + "/0000"}} {
			if code, body := c.do(call[0], call[1], ""); code != http.StatusForbidden {
				t.Errorf("%s %s as %s: %d %v", call[0], call[1], role, code, body)
			}
		}
	}

	// First rotation creates active key k1.
	code, k1 := admin.do("POST", daemonKeyPath, "")
	if code != http.StatusCreated || k1["active"] != true || k1["createdBy"] != name {
		t.Fatalf("rotate 1: %d %v", code, k1)
	}
	fp1, _ := k1["fingerprint"].(string)
	pub1, _ := k1["publicKey"].(string)
	if len(fp1) != 64 || len(pub1) != 44 {
		t.Fatalf("unexpected fp/pub: %q / %q", fp1, pub1)
	}
	if got := env.Bus.Of(events.NameSigningKeyCreated); len(got) != 1 || got[0].Payload != (events.SigningKeyCreated{
		Kind: "daemon", CertificateSha256: fp1, Source: "generated", CreatedBy: name}) {
		t.Fatalf("created events: %+v", got)
	}

	// Second rotation creates active key k2 and keeps k1 as verify-only.
	code, k2 := admin.do("POST", daemonKeyPath, "")
	if code != http.StatusCreated || k2["active"] != true {
		t.Fatalf("rotate 2: %d %v", code, k2)
	}
	fp2, _ := k2["fingerprint"].(string)
	if fp2 == fp1 {
		t.Fatal("rotation returned the same fingerprint")
	}

	// GET returns active key first, then non-active trusted key.
	code, body := sys.do("GET", daemonKeyPath, "")
	keys, _ := body["keys"].([]any)
	if code != http.StatusOK || len(keys) != 2 {
		t.Fatalf("GET after rotate: %d %v", code, body)
	}
	first := keys[0].(map[string]any)
	second := keys[1].(map[string]any)
	if first["fingerprint"] != fp2 || first["active"] != true || second["fingerprint"] != fp1 || second["active"] != false {
		t.Fatalf("unexpected key order: %v", keys)
	}

	// Retiring the active key is refused with 409 active-signing-key.
	if code, body := admin.do("DELETE", daemonKeyPath+"/"+fp2, ""); code != http.StatusConflict || body["code"] != "active-signing-key" {
		t.Fatalf("retire active: %d %v", code, body)
	}
	// Retiring the non-active key succeeds with 204.
	if code, body := admin.do("DELETE", daemonKeyPath+"/"+fp1, ""); code != http.StatusNoContent {
		t.Fatalf("retire non-active: %d %v", code, body)
	}
	// Retiring again or unknown returns 404 no-signing-key.
	if code, body := admin.do("DELETE", daemonKeyPath+"/"+fp1, ""); code != http.StatusNotFound || body["code"] != "no-signing-key" {
		t.Fatalf("retire again: %d %v", code, body)
	}
	if code, body := admin.do("DELETE", daemonKeyPath+"/deadbeef", ""); code != http.StatusNotFound || body["code"] != "no-signing-key" {
		t.Fatalf("retire unknown: %d %v", code, body)
	}

	// Without sealing key: GET still works; POST returns 503 sealing-key-missing.
	env.Deps.SigningKeys.Sealer = nil
	if code, body := sys.do("GET", daemonKeyPath, ""); code != http.StatusOK {
		t.Fatalf("GET without sealer: %d %v", code, body)
	}
	if code, body := admin.do("POST", daemonKeyPath, ""); code != http.StatusServiceUnavailable || body["code"] != "sealing-key-missing" {
		t.Fatalf("POST without sealer: %d %v", code, body)
	}
}
