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
	"maps"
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
	if err := p.Publish(context.Background(), NameChanged, at, Changed{ReleaseRequestQualifiedID: "x-rr-1"}); err != nil {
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
	if c, ok := b.got[0].Payload.(Changed); !ok || c.ReleaseRequestQualifiedID != "x-rr-1" {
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

// readable is, by the name of a field with a technical id, the fields that name
// the same thing by its readable one.
var readable = map[string][]string{
	"projectId": {"projectSlug"}, "repoId": {"repoName", "repository"}, "repositoryId": {"repositoryName", "repoName"}, "targetId": {"targetName"},
	"releaseRequestId": {"releaseRequestQualifiedId"}, "requestId": {"releaseRequestQualifiedId", "qualifiedId"},
	"previousRequestId": {"previousQualifiedId"}, "fromRequestId": {"fromQualifiedId"}, "toRequestId": {"toQualifiedId"},
}

// onlyID are the ids of things that have no other name.
var onlyID = []string{"stepRunId", "pipelineId", "jobId", "worktreeId", "leaseId", "runId", "automationId", "requirementId", "threadId", "commentId"}

// standsIn are, by event, the technical ids sent only where the readable one is
// not known (IDUnnamed), so that the event still names the thing.
var standsIn = map[string][]string{
	NameChanged: {"projectId"}, NameStateChanged: {"projectId"}, NameStalled: {"projectId"}, NameSourceMoved: {"projectId"},
	NameThreadCommented: {"projectId"}, NameThreadResolved: {"projectId"}, NameBranchDeliveryChanged: {"projectId"}, NamePhaseEnded: {"projectId"},
	NameStepChanged: {"projectId", "releaseRequestId", "targetId"}, NameAutomationChanged: {"releaseRequestId"},
}

// stays are the fields sent always though they are named as a technical id: the
// projectId that is itself the slug, and what somebody still reads.
var stays = map[string][]string{
	NameRelease: {"projectId"},
	// The terminal of qits-bootstrap shows repoId as what an event is about, until
	// it knows repoName (subjects in its internal/ui/eventfeed.go).
	NameChanged: {"repoId"}, NameSourceMoved: {"repoId"}, NameStepChanged: {"repoId"}, NameThreadResolved: {"repoId"},
	NameStalled: {"repoId"}, NameApprovalRequirementChanged: {"projectId", "repoId"},
	// qits-artifacts checks the owner of a package with repoId (qits-5191).
	NameSoftwareRelease: {"projectId", "repoId"},
}

// fieldsOf are the JSON names of t's fields and of those inside them, with
// their options.
func fieldsOf(t reflect.Type) map[string]string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	fields := map[string]string{}
	if t.Kind() != reflect.Struct {
		return fields
	}
	for _, f := range reflect.VisibleFields(t) {
		maps.Copy(fields, fieldsOf(f.Type))
		tag, options, _ := strings.Cut(f.Tag.Get("json"), ",")
		fields[tag] = options
	}
	return fields
}

// An event names a thing by its readable id and sends no technical one beside it
// (qits-4928). A field called …Id is one, unless it is a qualified id or the only
// id there is: a new one is refused here until it is in one of the lists above.
func TestNoEventNamesAThingByItsTechnicalID(t *testing.T) {
	for _, name := range Names {
		p, ok := payloads[name]
		if !ok {
			t.Errorf("%s has no payload in this test", name)
			continue
		}
		fields := fieldsOf(reflect.TypeOf(p))
		for f, options := range fields {
			if !strings.HasSuffix(f, "Id") || strings.HasSuffix(f, "ualifiedId") || slices.Contains(onlyID, f) || slices.Contains(stays[name], f) {
				continue
			}
			if !slices.Contains(standsIn[name], f) {
				t.Errorf("%s has %s: name the thing by its readable id, one of %v", name, f, readable[f])
				continue
			}
			if options != "omitempty" || !slices.ContainsFunc(readable[f], func(r string) bool { _, ok := fields[r]; return ok }) {
				t.Errorf("%s has %s with the options %q, and needs one of %v", name, f, options, readable[f])
			}
		}
		for _, f := range slices.Concat(standsIn[name], stays[name]) {
			if _, ok := fields[f]; !ok {
				t.Errorf("%s has %s no more; take it off the list", name, f)
			}
		}
	}
	// It was the repository's id under another name.
	for _, name := range []string{NameRelease, NameSoftwareRelease} {
		if _, ok := fieldsOf(reflect.TypeOf(payloads[name]))["repository"]; ok {
			t.Errorf("%s has repository again", name)
		}
	}
}

// The qualified id of the request is sent always.
func TestARequestsQualifiedIDIsAlwaysSent(t *testing.T) {
	// An event whose request could not be read (NameStepChanged,
	// NameAutomationChanged) names it by its id; an artifact may have none.
	for _, name := range Names {
		fields := fieldsOf(reflect.TypeOf(payloads[name]))
		for _, f := range []string{"releaseRequestQualifiedId", "qualifiedId", "fromQualifiedId", "toQualifiedId"} {
			options, ok := fields[f]
			may := slices.Contains([]string{NameStepChanged, NameAutomationChanged, NameSoftwareRelease}, name)
			if ok && (options != "") != may {
				t.Errorf("%s has %s with the options %q", name, f, options)
			}
		}
	}
}

// What stands in for a readable id is left out when empty, as IDUnnamed answers it
// beside a readable one (qits-4928).
func TestATechnicalIDStandsInForAReadableOne(t *testing.T) {
	for name, ids := range standsIn {
		raw, err := json.Marshal(payloads[name])
		for _, id := range ids {
			if err != nil || strings.Contains(string(raw), `"`+id+`"`) {
				t.Errorf("%s: %s %v", name, raw, err)
			}
		}
	}
	if with, without := IDUnnamed("p1", "qits"), IDUnnamed("p1", ""); with != "" || without != "p1" {
		t.Errorf("with a readable id %q, without %q", with, without)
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
