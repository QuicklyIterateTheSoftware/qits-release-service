package events

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
)

type bus struct {
	got []eventstream.Event
	err error
}

func (b *bus) Publish(_ context.Context, e eventstream.Event) (string, error) {
	if b.err != nil {
		return "", b.err
	}
	b.got = append(b.got, e)
	return "id", nil
}

func TestCheckPrefix(t *testing.T) {
	for p, ok := range map[string]bool{
		"": true, "shadow.": true, "a": true, "A1_b-c.": true,
		"1shadow.": false, ".shadow": false, "sha dow.": false, "shadow/": false, "schatten.ü": false,
	} {
		if err := CheckPrefix(p); (err == nil) != ok {
			t.Errorf("CheckPrefix(%q) = %v, want ok %v", p, err, ok)
		}
	}
}

// Every event goes out under the prefix of its publish, with its time and
// payload; a nil prefix function or an empty prefix is none.
func TestPublishPutsThePrefixFirst(t *testing.T) {
	at := time.Date(2026, 12, 7, 1, 2, 3, 0, time.UTC)
	b := &bus{}
	p := &Publisher{Bus: b, Prefix: Fixed("shadow.")}
	if err := p.Publish(context.Background(), NameChanged, at, Changed{ReleaseRequestID: "r"}); err != nil {
		t.Fatal(err)
	}
	p.Prefix = Fixed("")
	_ = p.Publish(context.Background(), NameStateChanged, at, nil)
	p.Prefix = nil
	_ = p.Publish(context.Background(), NameSourceMoved, at, nil)
	// The prefix is asked per publish, so a toggle can move it.
	type key struct{}
	p.Prefix = func(ctx context.Context) string { s, _ := ctx.Value(key{}).(string); return s }
	_ = p.Publish(context.WithValue(context.Background(), key{}, "x."), NameChanged, at, nil)

	want := []string{"shadow.ReleaseRequestChanged", "ReleaseRequestStateChanged", "ReleaseRequestSourceMoved", "x.ReleaseRequestChanged"}
	if len(b.got) != len(want) {
		t.Fatalf("published %d, want %d", len(b.got), len(want))
	}
	for i, e := range b.got {
		if e.Name != want[i] || !e.OccurredAt.Equal(at) {
			t.Errorf("event %d: %s at %v", i, e.Name, e.OccurredAt)
		}
	}
	if c, ok := b.got[0].Payload.(Changed); !ok || c.ReleaseRequestID != "r" {
		t.Errorf("payload %#v", b.got[0].Payload)
	}
}

// A bad prefix publishes nothing and says why; a bus failure is logged and
// returned.
func TestPublishFailures(t *testing.T) {
	var logs bytes.Buffer
	b := &bus{}
	p := &Publisher{Bus: b, Prefix: Fixed("bad prefix"), Log: slog.New(slog.NewTextHandler(&logs, nil))}
	if err := p.Publish(context.Background(), NameChanged, time.Now(), nil); err == nil || len(b.got) != 0 {
		t.Fatalf("bad prefix: %v, %d published", err, len(b.got))
	}
	if !strings.Contains(logs.String(), "an event was not published") {
		t.Errorf("log: %s", logs.String())
	}
	b.err = errors.New("outbox down")
	p.Prefix = nil
	if err := p.Publish(context.Background(), NameChanged, time.Now(), nil); !errors.Is(err, b.err) {
		t.Fatalf("bus error: %v", err)
	}
	if !strings.Contains(logs.String(), "neither delivered nor stored") {
		t.Errorf("log: %s", logs.String())
	}
	// Without a logger the default one is used.
	p.Log = nil
	if err := p.Publish(context.Background(), NameChanged, time.Now(), nil); !errors.Is(err, b.err) {
		t.Fatalf("bus error, default log: %v", err)
	}
}

// Without a bus there is nothing to publish to, and nothing fails.
func TestPublishWithoutABus(t *testing.T) {
	var p *Publisher
	if err := p.Publish(context.Background(), NameChanged, time.Now(), nil); err != nil {
		t.Error(err)
	}
	if err := (&Publisher{Prefix: Fixed("bad prefix")}).Publish(context.Background(), NameChanged, time.Now(), nil); err != nil {
		t.Error(err)
	}
}

// Instant writes Java's Instant.toString.
func TestInstant(t *testing.T) {
	base := time.Date(2026, 12, 7, 10, 11, 12, 0, time.FixedZone("CET", 3600))
	for ns, want := range map[int]string{
		0:           "2026-12-07T09:11:12Z",
		120_000_000: "2026-12-07T09:11:12.120Z",
		123_456_000: "2026-12-07T09:11:12.123456Z",
		123_456_789: "2026-12-07T09:11:12.123456789Z",
		1:           "2026-12-07T09:11:12.000000001Z",
	} {
		if got := Instant(base.Add(time.Duration(ns))); got != want {
			t.Errorf("Instant(+%dns) = %s, want %s", ns, got, want)
		}
	}
}

// Names holds every Name constant of this package, and each of them goes
// out under the prefix while one is set: no event of this service reaches
// a listener of the Java flow in a shadow run (qits-3380).
func TestEveryNameGoesOutPrefixed(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "events.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var declared []string
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, spec := range g.Specs {
			for _, n := range spec.(*ast.ValueSpec).Names {
				if strings.HasPrefix(n.Name, "Name") {
					declared = append(declared, n.Name)
				}
			}
		}
	}
	if len(declared) == 0 || len(declared) != len(Names) {
		t.Fatalf("Names has %d names, the package declares %d: %v", len(Names), len(declared), declared)
	}
	b := &bus{}
	p := &Publisher{Bus: b, Prefix: Fixed("shadow.")}
	for _, name := range Names {
		if strings.HasPrefix(name, "shadow.") {
			t.Fatalf("%s carries the prefix already", name)
		}
		if err := p.Publish(context.Background(), name, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	for i, e := range b.got {
		if e.Name != "shadow."+Names[i] {
			t.Errorf("published %q", e.Name)
		}
	}
	if unique := slices.Compact(slices.Sorted(slices.Values(Names))); len(unique) != len(Names) || len(b.got) != len(Names) {
		t.Fatalf("a name twice in %v, or %d published", Names, len(b.got))
	}
}
