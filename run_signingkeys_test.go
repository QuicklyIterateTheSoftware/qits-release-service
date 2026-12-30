package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"net"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/db"
	"qits.wohlben.eu/qits-release-service/internal/signingkeys"
)

// The sealing key (qits-4180): the service starts without one, and with the
// one that sealed the stored key; another stops the start, saying so, and
// leaves the stored key as it was.
func TestRunChecksTheSealingKey(t *testing.T) {
	environment(t)
	first, second := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	t.Setenv("QITS_RELEASE_SEALING_KEY", base64.StdEncoding.EncodeToString(first))
	_, stop := serve(t)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	// A key is stored under the first sealing key.
	ctx := context.Background()
	cfg, err := db.ConfigFromPrefix("QITS_RESOURCE_DB")
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	sealer, _ := signingkeys.NewSealer(first)
	keys := &signingkeys.Service{DB: pool, Sealer: sealer, Generate: func(d string, now time.Time) (signingkeys.Keystore, error) {
		return signingkeys.Generate(d, 2048, now)
	}}
	k, err := keys.Create(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("QITS_RELEASE_SEALING_KEY", base64.StdEncoding.EncodeToString(second))
	err = run(ctx, func(_, _ net.Addr) { t.Error("it listened under another sealing key") })
	if err == nil || !strings.Contains(err.Error(), "QITS_RELEASE_SEALING_KEY does not open the stored sealing check") {
		t.Fatalf("another sealing key: %v", err)
	}
	if _, _, fingerprint, err := keys.Unseal(ctx); err != nil || fingerprint != k.CertificateSha256 {
		t.Fatalf("the stored key changed: %v", err)
	}
	// Startup with a sealing key also auto-bootstrapped an active Ed25519 daemon signing key.
	daemonKeys, err := keys.ListDaemonKeys(ctx)
	if err != nil || len(daemonKeys.Keys) != 1 || !daemonKeys.Keys[0].Active || daemonKeys.Keys[0].CreatedBy != "system" {
		t.Fatalf("auto-bootstrapped daemon key: %+v, %v", daemonKeys, err)
	}

	t.Setenv("QITS_RELEASE_SEALING_KEY", "")
	_, stop = serve(t)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QITS_RELEASE_SEALING_KEY", base64.StdEncoding.EncodeToString(first))
	_, stop = serve(t)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}
