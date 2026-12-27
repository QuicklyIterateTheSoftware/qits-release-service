package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"reflect"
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

// Every event goes out under its plain name, with its time and payload.
func TestPublish(t *testing.T) {
	at := time.Date(2026, 12, 7, 1, 2, 3, 0, time.UTC)
	b := &bus{}
	p := &Publisher{Bus: b}
	if err := p.Publish(context.Background(), NameChanged, at, Changed{ReleaseRequestID: "r"}); err != nil {
		t.Fatal(err)
	}
	_ = p.Publish(context.Background(), NameStateChanged, at, nil)
	_ = p.Publish(context.Background(), NameSourceMoved, at, nil)

	want := []string{"ReleaseRequestChanged", "ReleaseRequestStateChanged", "ReleaseRequestSourceMoved"}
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

// A bus failure is logged and returned.
func TestPublishFailures(t *testing.T) {
	var logs bytes.Buffer
	b := &bus{err: errors.New("outbox down")}
	p := &Publisher{Bus: b, Log: slog.New(slog.NewTextHandler(&logs, nil))}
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
	if err := (&Publisher{}).Publish(context.Background(), NameChanged, time.Now(), nil); err != nil {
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
// out under its plain name.
func TestEveryNameIsPublished(t *testing.T) {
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
	p := &Publisher{Bus: b}
	for _, name := range Names {
		if err := p.Publish(context.Background(), name, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	for i, e := range b.got {
		if e.Name != Names[i] {
			t.Errorf("published %q", e.Name)
		}
	}
	if unique := slices.Compact(slices.Sorted(slices.Values(Names))); len(unique) != len(Names) || len(b.got) != len(Names) {
		t.Fatalf("a name twice in %v, or %d published", Names, len(b.got))
	}
}

// Every name declares how long it is kept, and nothing else does; a name
// that declares nothing is not published (qits-5391). That Names holds every
// Name constant is TestEveryNameIsPublished's.
func TestEveryNameDeclaresAKeep(t *testing.T) {
	if len(keeps) != len(Names) {
		t.Errorf("%d names keep, %d are published", len(keeps), len(Names))
	}
	b := &bus{}
	p := &Publisher{Bus: b, Log: slog.New(slog.DiscardHandler)}
	for _, name := range Names {
		if !keeps[name].Declared() {
			t.Errorf("%s declares no keep", name)
		}
		if err := p.Publish(context.Background(), name, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range b.got {
		if e.Keep != keeps[e.Name] {
			t.Errorf("%s published with keep %s", e.Name, e.Keep)
		}
	}
	if err := p.Publish(context.Background(), "Unheard", time.Now(), nil); err == nil || len(b.got) != len(Names) {
		t.Errorf("an unknown name was published: %v", err)
	}
}

// payloads is one payload of every event, by name.
var payloads = map[string]any{
	NameChanged: Changed{}, NameStateChanged: StateChanged{}, NameSourceMoved: SourceMoved{},
	NameStepChanged: StepChanged{}, NamePhaseEnded: PhaseEnded{}, NameAutomationChanged: AutomationChanged{},
	NameApprovalRequirementChanged: ApprovalRequirementChanged{}, NameRelease: Release{}, NameSoftwareRelease: SoftwareRelease{},
	NameThreadCommented: ThreadCommented{}, NameThreadResolved: ThreadResolved{}, NameBranchDeliveryChanged: BranchDeliveryChanged{},
	NameStalled: Stalled{}, NameSigningKeyCreated: SigningKeyCreated{}, NameSigningKeyExported: SigningKeyExported{},
}

// Every event that names a project, repository, request or target by its
// technical id has a field for the readable one beside it (qits-4876).
func TestEveryEventHasTheReadableIDs(t *testing.T) {
	beside := map[string][]string{
		"projectId": {"projectSlug"}, "repoId": {"repoName", "repository"}, "targetId": {"targetName"},
		"releaseRequestId": {"releaseRequestQualifiedId"}, "requestId": {"releaseRequestQualifiedId", "qualifiedId"},
		"previousRequestId": {"previousQualifiedId"}, "fromRequestId": {"fromQualifiedId"}, "toRequestId": {"toQualifiedId"},
	}
	// Their projectId is itself the slug.
	slugs := []string{NameRelease, NameSoftwareRelease, NameApprovalRequirementChanged}
	for _, name := range Names {
		p, ok := payloads[name]
		if !ok {
			t.Errorf("%s has no payload in this test", name)
			continue
		}
		var fields []string
		for _, f := range reflect.VisibleFields(reflect.TypeOf(p)) {
			tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			fields = append(fields, tag)
		}
		for _, f := range fields {
			want := beside[f]
			if want == nil || f == "projectId" && slices.Contains(slugs, name) {
				continue
			}
			if !slices.ContainsFunc(want, func(w string) bool { return slices.Contains(fields, w) }) {
				t.Errorf("%s has %s and none of %v", name, f, want)
			}
		}
	}
}

// The technical ids no consumer reads stay out of the events, and the readable
// id of the same thing is sent always (qits-4928), but for two kinds:
// previousQualifiedId is there only when a branch moved, and the name of a
// repository without one is left out of the events whose consumers store it.
func TestTheDroppedIDsStayOut(t *testing.T) {
	for name, dropped := range map[string]map[string]string{
		NameStateChanged:               {"releaseRequestId": "releaseRequestQualifiedId", "repoId": "repoName"},
		NameStalled:                    {"releaseRequestId": "releaseRequestQualifiedId"},
		NameRelease:                    {"releaseRequestId": "releaseRequestQualifiedId", "repository": "repositoryName"},
		NameSoftwareRelease:            {"repository": "repoName"},
		NameThreadCommented:            {"repoId": "repoName", "requestId": "releaseRequestQualifiedId"},
		NameApprovalRequirementChanged: {"releaseRequestId": "releaseRequestQualifiedId"},
		NameBranchDeliveryChanged:      {"requestId": "qualifiedId", "previousRequestId": "previousQualifiedId", "repoId": "repository"},
	} {
		absent := []string{"previousQualifiedId"}
		if name == NameStateChanged || name == NameRelease || name == NameSoftwareRelease {
			absent = append(absent, "repoName", "repositoryName")
		}
		tags := map[string]string{}
		for _, f := range reflect.VisibleFields(reflect.TypeOf(payloads[name])) {
			tag, options, _ := strings.Cut(f.Tag.Get("json"), ",")
			tags[tag] = options
		}
		for technical, readable := range dropped {
			if _, ok := tags[technical]; ok {
				t.Errorf("%s has %s again", name, technical)
			}
			if options, ok := tags[readable]; !ok || (options != "") != slices.Contains(absent, readable) {
				t.Errorf("%s has %s with the options %q", name, readable, options)
			}
		}
	}
	// What stays, though it is a technical id.
	for name, kept := range map[string][]string{
		NameRelease: {"projectId"}, NameSoftwareRelease: {"projectId", "repoId"}, NameStalled: {"repoId"},
		NameApprovalRequirementChanged: {"projectId", "repoId"},
		NameSourceMoved:                {"projectId", "repoId", "fromRequestId", "toRequestId"},
		NameThreadResolved:             {"projectId", "repoId", "requestId"},
		NameChanged:                    {"projectId", "repoId", "releaseRequestId"},
		NameStepChanged:                {"projectId", "repoId", "releaseRequestId", "targetId"},
	} {
		for _, id := range kept {
			if !slices.ContainsFunc(reflect.VisibleFields(reflect.TypeOf(payloads[name])), func(f reflect.StructField) bool {
				tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
				return tag == id
			}) {
				t.Errorf("%s has %s no more", name, id)
			}
		}
	}
}

// The five events that name their project by its slug alone leave an empty
// projectId out; it is there for a project without a known slug (qits-4928).
func TestTheProjectIDStandsInForTheSlug(t *testing.T) {
	for _, name := range []string{NameStateChanged, NameStalled, NameThreadCommented, NameBranchDeliveryChanged, NamePhaseEnded} {
		if raw, err := json.Marshal(payloads[name]); err != nil || strings.Contains(string(raw), "projectId") {
			t.Errorf("%s: %s %v", name, raw, err)
		}
	}
	if with, without := IDWithoutSlug("p1", "qits"), IDWithoutSlug("p1", ""); with != "" || without != "p1" {
		t.Errorf("with a slug %q, without %q", with, without)
	}
}

// A readable id the service does not know is left out, not sent empty.
func TestAnUnknownReadableIDIsLeftOut(t *testing.T) {
	added := map[string][]string{
		NameChanged: {"projectSlug"}, NameStateChanged: {"projectSlug"}, NameStalled: {"projectSlug"}, NameSourceMoved: {"projectSlug"},
		NameThreadCommented: {"projectSlug"}, NameBranchDeliveryChanged: {"projectSlug"}, NameThreadResolved: {"projectSlug", "repoName"},
		NameStepChanged:       {"projectSlug", "repoName", "targetName"},
		NamePhaseEnded:        {"projectSlug", "repoName"},
		NameAutomationChanged: {"releaseRequestQualifiedId"},
	}
	for name, fields := range added {
		raw, err := json.Marshal(payloads[name])
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range fields {
			if strings.Contains(string(raw), `"`+f+`"`) {
				t.Errorf("%s: %s", name, raw)
			}
		}
	}
}
