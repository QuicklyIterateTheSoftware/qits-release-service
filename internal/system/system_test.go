package system_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/system"
	"qits.wohlben.eu/qits-system-golib/leases"
)

var ctx = context.Background()

// fake is qits-system's lease and work-volume APIs, as far as the client
// asks them, with what each call sent.
type fake struct {
	mu     sync.Mutex
	asked  []string
	bodies []string
	answer map[string]func(w http.ResponseWriter)
}

func (f *fake) serve(t *testing.T) *system.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		key := r.Method + " " + r.URL.Path
		f.mu.Lock()
		f.asked = append(f.asked, key+"?"+r.URL.RawQuery)
		f.bodies = append(f.bodies, string(b))
		a := f.answer[key]
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if a == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		a(w)
	}))
	t.Cleanup(srv.Close)
	c, err := system.New(leases.Options{URL: srv.URL, Client: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func reply(status int, body string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

const exited = `{"id":"l1","ownerRef":"step-1-1","state":"EXITED","targetId":"t1","exitCode":137,"oomKilled":true,"detail":"killed"}`

// Every call reaches its API with what it sends, and reads the answer.
func TestTheClientCallsQitsSystem(t *testing.T) {
	f := &fake{answer: map[string]func(http.ResponseWriter){
		"PUT /system/api/work-volumes/rel-a-rr-1":    reply(201, `{"workKey":"rel-a-rr-1","targetId":"unread","targetName":"one","volumeName":"vol-1"}`),
		"GET /system/api/targets":                    reply(200, `[{"id":"t0","name":"other"},{"id":"t1","name":"one"}]`),
		"DELETE /system/api/work-volumes/rel-a-rr-1": reply(202, ``),
		"POST /system/api/leases":                    reply(201, `{"id":"l1","ownerRef":"step-1-1","state":"QUEUED"}`),
		"GET /system/api/leases": reply(200, `[{"id":"l0","ownerRef":"step-1-1","state":"ENDED"},`+
			`{"id":"l2","ownerRef":"other","state":"RUNNING"},{"id":"l1","ownerRef":"step-1-1","state":"RUNNING",`+
			`"workKey":"rel-a-rr-1","slotType":"RELEASE"}]`),
		"GET /system/api/leases/l1":    reply(200, exited),
		"DELETE /system/api/leases/l1": reply(200, exited),
		// What qits-system says of a lease and a volume it does not hold (qits-4385).
		"GET /system/api/leases/gone":              reply(404, `{"code":"NO_SUCH_LEASE","message":"No lease gone"}`),
		"DELETE /system/api/leases/gone":           reply(404, `{"code":"NO_SUCH_LEASE","message":"No lease gone"}`),
		"DELETE /system/api/work-volumes/rel-gone": reply(404, `{"code":"NO_SUCH_WORK_VOLUME","message":"No work volume rel-gone"}`),
		"GET /system/api/leases/l1/log-page":       reply(200, `{"leaseId":"l1","text":"2026-12-08T10:00:00Z hello\n","truncated":true,"next":"2026-12-08T10:00:00Z"}`),
	}}
	c := f.serve(t)
	v, err := c.HoldVolume(ctx, "rel-a-rr-1", nil)
	if err != nil || v != (system.Volume{WorkKey: "rel-a-rr-1", TargetID: "t1", VolumeName: "vol-1"}) {
		t.Fatalf("%v %+v", err, v)
	}
	l, err := c.StartStep(ctx, system.StepLease{OwnerRef: "step-1-1", WorkKey: "rel-a-rr-1", ProjectID: "p1", Repository: "qits-x",
		Image: "registry.qits.example/qits/build-images/ci-slot:latest", User: "build", Env: map[string]string{"QITS_RELEASE_STEP": "true"}})
	if err != nil || l.ID != "l1" || l.State != system.Queued {
		t.Fatalf("%v %+v", err, l)
	}
	var sent leases.CreateLease
	if err := json.Unmarshal([]byte(f.bodies[2]), &sent); err != nil {
		t.Fatal(err)
	}
	if sent.SlotType != leases.SlotRelease || sent.WorkKey != "rel-a-rr-1" || sent.ReleaseMemory == nil || *sent.ReleaseMemory != 0 ||
		sent.Spec.User != "build" || sent.Spec.Env["QITS_RELEASE_STEP"] != "true" || sent.ProjectID != "p1" ||
		sent.Repository == nil || *sent.Repository != (leases.LeaseRepository{ProjectID: "p1", Name: "qits-x"}) {
		t.Fatalf("sent %s", f.bodies[2])
	}
	found, ok, err := c.FindStep(ctx, "step-1-1")
	if err != nil || !ok || found.ID != "l1" {
		t.Fatalf("%v %v %+v", err, ok, found)
	}
	if _, ok, err := c.FindStep(ctx, "nobody"); err != nil || ok {
		t.Fatalf("%v %v", err, ok)
	}
	own, err := c.OwnLeases(ctx)
	if err != nil || len(own) != 3 || own[2].WorkKey != "rel-a-rr-1" || own[2].SlotType != "RELEASE" || own[2].OwnerRef != "step-1-1" {
		t.Fatalf("%v %+v", err, own)
	}
	got, ok, err := c.Step(ctx, "l1")
	if err != nil || !ok || got.State != system.Exited || *got.ExitCode != 137 || !got.OOMKilled || got.Detail != "killed" || got.TargetID != "t1" {
		t.Fatalf("%v %+v", err, got)
	}
	if _, ok, err := c.Step(ctx, "gone"); err != nil || ok {
		t.Fatalf("a lease qits-system does not hold: %v %v", err, ok)
	}
	if err := c.EndStep(ctx, "l1", "superseded"); err != nil {
		t.Fatal(err)
	}
	if err := c.EndStep(ctx, "gone", "superseded"); err != nil {
		t.Fatalf("ending a lease that is gone: %v", err)
	}
	if err := c.ReleaseVolume(ctx, "rel-a-rr-1"); err != nil {
		t.Fatal(err)
	}
	if err := c.ReleaseVolume(ctx, "rel-gone"); err != nil {
		t.Fatalf("releasing a volume not held: %v", err)
	}
	page, err := c.LogPage(ctx, "l1", "2026-12-08T09:00:00Z")
	if err != nil || page.Text != "2026-12-08T10:00:00Z hello\n" || !page.Truncated || page.Next != "2026-12-08T10:00:00Z" {
		t.Fatalf("%v %+v", err, page)
	}
	want := []string{
		"PUT /system/api/work-volumes/rel-a-rr-1?", "GET /system/api/targets?", "POST /system/api/leases?", "GET /system/api/leases?",
		"GET /system/api/leases?", "GET /system/api/leases?", "GET /system/api/leases/l1?", "GET /system/api/leases/gone?",
		"DELETE /system/api/leases/l1?reason=superseded", "DELETE /system/api/leases/gone?reason=superseded",
		"DELETE /system/api/work-volumes/rel-a-rr-1?", "DELETE /system/api/work-volumes/rel-gone?",
		"GET /system/api/leases/l1/log-page?after=2026-12-08T09%3A00%3A00Z",
	}
	if strings.Join(f.asked, "\n") != strings.Join(want, "\n") {
		t.Fatalf("asked:\n%s", strings.Join(f.asked, "\n"))
	}
}

// Every refusal comes back as qits-system's, and the helpers tell them apart.
func TestRefusals(t *testing.T) {
	f := &fake{answer: map[string]func(http.ResponseWriter){
		"PUT /system/api/work-volumes/rel-x":    reply(409, `{"code":"NO_RELEASE_TARGET","message":"no target"}`),
		"DELETE /system/api/work-volumes/rel-x": reply(409, `{"code":"WORK_VOLUME_IN_USE","message":"in use"}`),
		"POST /system/api/leases":               reply(409, `{"code":"LEASE_EXISTS","message":"exists"}`),
		"GET /system/api/leases":                reply(503, ``),
		"GET /system/api/leases/l1":             reply(500, ``),
		"DELETE /system/api/leases/l1":          reply(403, `{"code":"NOT_YOUR_LEASE"}`),
		"GET /system/api/leases/l2/log-page":    reply(409, `{"code":"TARGET_UNAVAILABLE"}`),
	}}
	c := f.serve(t)
	if _, err := c.HoldVolume(ctx, "rel-x", nil); err == nil || system.Permanent(err) || system.Exists(err) {
		t.Fatalf("%v", err)
	}
	if err := c.ReleaseVolume(ctx, "rel-x"); !system.InUse(err) {
		t.Fatalf("%v", err)
	}
	if _, err := c.StartStep(ctx, system.StepLease{WorkKey: "rel-x"}); !system.Exists(err) || system.Permanent(err) {
		t.Fatalf("%v", err)
	}
	if _, _, err := c.FindStep(ctx, "o"); err == nil {
		t.Fatal("a list qits-system refused")
	}
	if _, err := c.OwnLeases(ctx); err == nil {
		t.Fatal("a list qits-system refused")
	}
	if _, _, err := c.Step(ctx, "l1"); err == nil || system.Permanent(err) {
		t.Fatalf("%v", err)
	}
	if err := c.EndStep(ctx, "l1", ""); !system.Permanent(err) {
		t.Fatalf("%v", err)
	}
	// The log page's 404 is "no log", whatever its four meanings; other refusals stay themselves.
	if _, err := c.LogPage(ctx, "l1", ""); !errors.Is(err, system.ErrNoLog) {
		t.Fatalf("%v", err)
	}
	if _, err := c.LogPage(ctx, "l2", ""); err == nil || errors.Is(err, system.ErrNoLog) {
		t.Fatalf("%v", err)
	}
	if system.Permanent(errors.New("plain")) || system.Exists(nil) {
		t.Fatal("only qits-system's refusals are classified")
	}
	if !system.Permanent(system.Refusal("x", 400, "IMAGE_NOT_ALLOWED")) || system.Permanent(system.Unreachable("x")) {
		t.Fatal("the fakes' refusals")
	}
}

// Without an address there is no client.
func TestNewNeedsAnAddress(t *testing.T) {
	t.Setenv("QITS_SYSTEM_URL", "")
	t.Setenv("QITS_DOMAIN", "")
	if _, err := system.New(leases.Options{}); err == nil {
		t.Fatal("a client without an address")
	}
}

// Log reads wait longer than the other calls: qits-system asks the
// target's runner, which may be slow.
func TestLogReadsHaveALongerTimeout(t *testing.T) {
	c, err := system.New(leases.Options{URL: "http://system.example", Client: &http.Client{Timeout: 30 * time.Second}})
	if err != nil || c.Logs == nil || c.Leases == nil {
		t.Fatalf("%v %+v", err, c)
	}
	d, err := system.New(leases.Options{URL: "http://system.example"})
	if err != nil || d.Logs == nil {
		t.Fatal(err)
	}
	// Without a log client, the log is read through the other one.
	f := &fake{answer: map[string]func(http.ResponseWriter){
		"GET /system/api/leases/l1/log-page": reply(200, `{"leaseId":"l1","text":"x\n"}`),
	}}
	e := f.serve(t)
	e.Logs = nil
	if p, err := e.LogPage(ctx, "l1", ""); err != nil || p.Text != "x\n" {
		t.Fatalf("%v %+v", err, p)
	}
}

// qits-4173: release.yml's requires: goes on a step's RELEASE lease, and
// never on an IMAGE_BUILD lease of the node's shared builder.
func TestAStepLeaseCarriesRequires(t *testing.T) {
	f := &fake{answer: map[string]func(http.ResponseWriter){
		"POST /system/api/leases": reply(201, `{"id":"l1","ownerRef":"step-1-1","state":"QUEUED"}`),
	}}
	c := f.serve(t)
	img := "registry.qits.example/qits/build-images/ci-slot:latest"
	if _, err := c.StartStep(ctx, system.StepLease{OwnerRef: "step-1-1", WorkKey: "rel-a-rr-1", Image: img, Requires: []string{"kvm"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.StartStep(ctx, system.StepLease{OwnerRef: "step-2-1", WorkKey: "rel-a-rr-1", Image: img}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.StartStep(ctx, system.StepLease{OwnerRef: "step-3-1", WorkKey: "rel-a-rr-1", Image: img, Requires: []string{"kvm"},
		ImageBuild: &leases.ImageBuild{Worktree: "fold", Context: ".", DockerfileDir: "docker", Dockerfile: "Dockerfile"}}); err != nil {
		t.Fatal(err)
	}
	if len(f.bodies) != 3 || !strings.Contains(f.bodies[0], `"requires":["kvm"]`) ||
		strings.Contains(f.bodies[1], "requires") || strings.Contains(f.bodies[2], "requires") {
		t.Fatalf("sent:\n%s", strings.Join(f.bodies, "\n"))
	}
}

// qits-4173: a hold sends the request's requires, and qits-system's
// refusals of them come back as what the request waits for.
func TestAHoldCarriesRequires(t *testing.T) {
	t.Run("sent", func(t *testing.T) {
		f := &fake{answer: map[string]func(http.ResponseWriter){
			"PUT /system/api/work-volumes/rel-a-rr-1": reply(201, `{"workKey":"rel-a-rr-1","targetId":"unread","targetName":"one","volumeName":"vol-1"}`),
			"GET /system/api/targets":                 reply(200, `[{"id":"t0","name":"other"},{"id":"t1","name":"one"}]`),
		}}
		c := f.serve(t)
		if _, err := c.HoldVolume(ctx, "rel-a-rr-1", []string{"kvm"}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.HoldVolumeOn(ctx, "rel-a-rr-1", "t2", true, []string{"kvm"}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.HoldVolume(ctx, "rel-a-rr-1", nil); err != nil {
			t.Fatal(err)
		}
		want := []string{
			"PUT /system/api/work-volumes/rel-a-rr-1?requires=kvm", "GET /system/api/targets?",
			"PUT /system/api/work-volumes/rel-a-rr-1?force=true&requires=kvm&targetId=t2", "GET /system/api/targets?",
			"PUT /system/api/work-volumes/rel-a-rr-1?", "GET /system/api/targets?",
		}
		if strings.Join(f.asked, "\n") != strings.Join(want, "\n") {
			t.Fatalf("asked:\n%s", strings.Join(f.asked, "\n"))
		}
	})
	t.Run("a named target without it", func(t *testing.T) {
		f := &fake{answer: map[string]func(http.ResponseWriter){
			"PUT /system/api/work-volumes/rel-a-rr-1": reply(409, `{"code":"CAPABILITY_UNSUPPORTED","message":"t2 does not report kvm"}`),
		}}
		_, err := f.serve(t).HoldVolumeOn(ctx, "rel-a-rr-1", "t2", false, []string{"kvm"})
		var c *system.CapabilityError
		if !errors.Is(err, system.ErrCapabilityUnavailable) || !errors.As(err, &c) || c.Target != "t2" ||
			err.Error() != "target t2 does not report kvm, which .config/qits/release.yml requires" {
			t.Fatalf("%v", err)
		}
	})
	t.Run("no connected target reports it", func(t *testing.T) {
		f := &fake{answer: map[string]func(http.ResponseWriter){
			"PUT /system/api/work-volumes/rel-a-rr-1": reply(409, `{"code":"RELEASE_TARGETS_BUSY","message":"Waits for a target with kvm"}`),
			"GET /system/api/targets": reply(200, `[{"id":"t1","connected":true,"releaseMemory":{"total":8000,"free":8000}},`+
				`{"id":"t2","connected":false,"capabilities":{"kvm":true},"releaseMemory":{"total":8000,"free":8000}},`+
				`{"id":"t3","connected":true,"capabilities":{"kvm":false},"releaseMemory":{"total":8000,"free":8000}}]`),
		}}
		_, err := f.serve(t).HoldVolume(ctx, "rel-a-rr-1", []string{"kvm"})
		var c *system.CapabilityError
		if !errors.Is(err, system.ErrCapabilityUnavailable) || errors.Is(err, system.ErrTargetsBusy) || !errors.As(err, &c) ||
			c.Target != "" || err.Error() != "no connected release target reports kvm, which .config/qits/release.yml requires" {
			t.Fatalf("%v", err)
		}
	})
	t.Run("one reports it but is full", func(t *testing.T) {
		f := &fake{answer: map[string]func(http.ResponseWriter){
			"PUT /system/api/work-volumes/rel-a-rr-1": reply(409, `{"code":"RELEASE_TARGETS_BUSY"}`),
			"GET /system/api/targets":                 reply(200, `[{"id":"t1","connected":true,"capabilities":{"kvm":true},"releaseMemory":{"total":8000,"free":0}}]`),
		}}
		if _, err := f.serve(t).HoldVolume(ctx, "rel-a-rr-1", []string{"kvm"}); !errors.Is(err, system.ErrTargetsBusy) {
			t.Fatalf("%v", err)
		}
	})
	t.Run("none required is busy", func(t *testing.T) {
		f := &fake{answer: map[string]func(http.ResponseWriter){
			"PUT /system/api/work-volumes/rel-a-rr-1": reply(409, `{"code":"RELEASE_TARGETS_BUSY"}`),
		}}
		if _, err := f.serve(t).HoldVolume(ctx, "rel-a-rr-1", nil); !errors.Is(err, system.ErrTargetsBusy) || len(f.asked) != 1 {
			t.Fatalf("%v %v", err, f.asked)
		}
	})
	t.Run("an unknown capability", func(t *testing.T) {
		f := &fake{answer: map[string]func(http.ResponseWriter){
			"PUT /system/api/work-volumes/rel-a-rr-1": reply(400, `{"code":"UNKNOWN_CAPABILITY","message":"unknown"}`),
		}}
		_, err := f.serve(t).HoldVolume(ctx, "rel-a-rr-1", []string{"kvm"})
		if err == nil || errors.Is(err, system.ErrCapabilityUnavailable) || !system.Permanent(err) {
			t.Fatalf("%v", err)
		}
	})
}

// qits-4173: Room says what each target reports.
func TestRoomSaysWhatATargetReports(t *testing.T) {
	f := &fake{answer: map[string]func(http.ResponseWriter){
		"GET /system/api/targets/capacity": reply(200, `{"slotType":"RELEASE","targets":[{"name":"one","grantable":4000},{"name":"two","grantable":4000}]}`),
		"GET /system/api/targets":          reply(200, `[{"id":"t2","name":"two","connected":true,"capabilities":{"kvm":false}},{"id":"t1","name":"one","connected":true,"capabilities":{"kvm":true}}]`),
	}}
	rooms, err := f.serve(t).Room(ctx, false)
	if err != nil || len(rooms) != 2 {
		t.Fatalf("%v %+v", err, rooms)
	}
	if !rooms[0].Reports([]string{"kvm"}) || rooms[0].TargetID != "t1" || rooms[1].TargetID != "t2" || rooms[1].Reports([]string{"kvm"}) || !rooms[1].Reports(nil) {
		t.Fatalf("%+v", rooms)
	}
}

// qits-4373: qits-system counts free places on a target that takes no
// request at all too. Room says it is away, with none free; one that is only
// full or busy is not.
func TestRoomOfATargetThatIsAwayHasNoPlace(t *testing.T) {
	f := &fake{answer: map[string]func(http.ResponseWriter){
		"GET /system/api/targets/capacity": reply(200, `{"slotType":"RELEASE","targets":[{"id":"unread","name":"off","grantable":0,"detail":"target off is not connected"},
			{"id":"unread","name":"bad","grantable":0,"detail":"target bad is quarantined"},
			{"id":"unread","name":"care","grantable":0,"detail":"target care is in maintenance until 18:00Z (kernel upgrade)"},
			{"id":"unread","name":"full","grantable":0,"detail":"target full has 0 of 8000 MB of release memory free, not 1"}]}`),
		"GET /system/api/targets": reply(200, `[{"id":"t-off","name":"off","connected":false,"releaseMemory":{"requestsFree":2}},
			{"id":"t-bad","name":"bad","connected":true,"quarantined":true,"releaseMemory":{"requestsFree":2}},
			{"id":"t-care","name":"care","connected":true,"maintenance":{"active":true},"releaseMemory":{"requestsFree":2}},
			{"id":"t-full","name":"full","connected":true,"releaseMemory":{"requestsFree":2}}]`),
	}}
	rooms, err := f.serve(t).Room(ctx, false)
	if err != nil || len(rooms) != 4 {
		t.Fatalf("%v %+v", err, rooms)
	}
	for _, r := range rooms {
		if away := r.TargetID != "t-full"; (r.Away != "") != away || (r.RequestsFree == 0) != away {
			t.Errorf("%+v", r)
		}
		if held := r.TargetID == "t-bad" || r.TargetID == "t-care"; r.Held != held {
			t.Errorf("held: %+v", r)
		}
	}
}

// qits-5200, qits-5207: Room reads a maintenance window and its end from the
// target's fields. The words it is said in, read a moment before, are only
// handed on; they may still be of before the window.
func TestRoomSaysWhenMaintenanceEnds(t *testing.T) {
	const words = "target care is in maintenance until 18:00Z (upgrade)"
	for _, tc := range []struct{ detail, target, until, away string }{
		{words, `"maintenance":{"active":true,"until":"2026-12-25T06:00:00Z"}`, "2026-12-25T06:00:00Z", words},
		{words, `"maintenance":{"active":true,"until":null}`, "", words},
		{"", `"maintenance":{"active":true,"until":"2026-12-25T06:00:00Z"}`, "2026-12-25T06:00:00Z", "it is in maintenance"},
		{words, `"maintenance":{"active":false,"until":null}`, "", ""},
		{words, `"maintenance":null`, "", ""},
	} {
		f := &fake{answer: map[string]func(http.ResponseWriter){
			"GET /system/api/targets/capacity": reply(200, `{"targets":[{"name":"care","grantable":0,"detail":"`+tc.detail+`"}]}`),
			"GET /system/api/targets":          reply(200, `[{"id":"t-care","name":"care","connected":true,`+tc.target+`}]`),
		}}
		rooms, err := f.serve(t).Room(ctx, false)
		if err != nil || len(rooms) != 1 {
			t.Fatalf("%v %+v", err, rooms)
		}
		until := ""
		if u := rooms[0].MaintenanceUntil; u != nil {
			until = u.Format(time.RFC3339)
		}
		if until != tc.until || rooms[0].Away != tc.away || rooms[0].Held != (tc.away != "") {
			t.Errorf("%q %s: %+v", tc.detail, tc.target, rooms[0])
		}
	}
}

// An answer that names no target, or one nobody lists, is an error to ask
// again after, never a target or none (qits-4940).
func TestATargetWithoutAName(t *testing.T) {
	hold := func(volume string, targets func(http.ResponseWriter)) error {
		f := &fake{answer: map[string]func(http.ResponseWriter){
			"PUT /system/api/work-volumes/rel-a-rr-1": reply(200, volume), "GET /system/api/targets": targets}}
		v, err := f.serve(t).HoldVolumeOn(ctx, "rel-a-rr-1", "t1", false, nil)
		if v != (system.Volume{}) {
			t.Errorf("%+v", v)
		}
		return err
	}
	listed := reply(200, `[{"id":"t1","name":"one"}]`)
	for name, err := range map[string]error{
		"null":         hold(`{"workKey":"rel-a-rr-1","targetId":"t1","targetName":null,"volumeName":"v"}`, listed),
		"an older one": hold(`{"workKey":"rel-a-rr-1","targetId":"t1","volumeName":"v"}`, listed),
		"renamed":      hold(`{"workKey":"rel-a-rr-1","targetId":"t1","targetName":"was","volumeName":"v"}`, listed),
		"no list":      hold(`{"workKey":"rel-a-rr-1","targetId":"t1","targetName":"one","volumeName":"v"}`, reply(404, `{}`)),
	} {
		if !errors.Is(err, system.ErrUnnamed) || system.NoTarget(err) || system.Permanent(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, capacity := range []string{`{"id":"t1","name":"was"}`, `{"id":"t1"}`} {
		f := &fake{answer: map[string]func(http.ResponseWriter){
			"GET /system/api/targets/capacity": reply(200, `{"targets":[{"id":"t1","name":"one"},`+capacity+`]}`), "GET /system/api/targets": listed}}
		if rooms, err := f.serve(t).Room(ctx, false); !errors.Is(err, system.ErrUnnamed) || rooms != nil {
			t.Errorf("%s: %+v %v", capacity, rooms, err)
		}
	}
}

// The preparers are read without their spec; one that waits holds nothing,
// and is on the target it is pinned to.
func TestPreparers(t *testing.T) {
	f := &fake{answer: map[string]func(http.ResponseWriter){
		"GET /system/api/release-preparer": reply(200, `{"ownerApp":"qits-release","spec":{"image":"i","env":{"QITS_TOKEN":"<redacted>"}},"leases":[
			{"id":"l1","role":"PREPARER","state":"RUNNING","targetId":"t1","pinTargetId":"t1","releaseMemory":320,"releaseMemoryRequested":640,
			 "memoryLimitBytes":134217728,"startedAt":"2026-12-17T15:06:00Z"},
			{"id":"l2","role":"PREPARER","state":"QUEUED","targetId":null,"pinTargetId":"unread","pinTargetName":"two","releaseMemory":128,"detail":"no room"},
			{"id":"l3","role":"PREPARER","state":"QUEUED","targetId":null,"pinTargetId":"t3","pinTargetName":null,"detail":"the target it is pinned to is gone"}]}`),
		"GET /system/api/targets": reply(200, `[{"id":"t2","name":"two"}]`),
	}}
	got, err := f.serve(t).Preparers(ctx)
	if err != nil || len(got) != 3 {
		t.Fatalf("%+v, %v", got, err)
	}
	a, b := got[0], got[1]
	if a.LeaseID != "l1" || a.TargetID != "t1" || a.State != system.Running || a.HeldMB != 320 || a.AskedMB != 640 ||
		a.LimitMB == nil || *a.LimitMB != 128 || a.StartedAt == nil {
		t.Errorf("the running preparer %+v", a)
	}
	if b.LeaseID != "l2" || b.TargetID != "t2" || b.State != system.Queued || b.HeldMB != 0 || b.AskedMB != 128 || b.LimitMB != nil ||
		b.StartedAt != nil || b.Detail != "no room" {
		t.Errorf("the queued preparer %+v", b)
	}
	// One whose target has no name is still listed, on no target.
	if c := got[2]; c.LeaseID != "l3" || c.TargetID != "" || c.State != system.Queued || c.Detail != "the target it is pinned to is gone" {
		t.Errorf("the preparer without a target %+v", c)
	}
	down := &fake{answer: map[string]func(http.ResponseWriter){"GET /system/api/release-preparer": reply(503, `{}`)}}
	if got, err := down.serve(t).Preparers(ctx); err == nil {
		t.Errorf("qits-system is down, and the preparers read %+v", got)
	}
}

// The nodes and their release requests are one read of qits-system, whatever the
// number of nodes (qits-5764).
func TestReleaseTargets(t *testing.T) {
	f := &fake{answer: map[string]func(http.ResponseWriter){
		"GET /system/api/targets": reply(200, `[{"id":"t1","name":"one","connected":true,"maintenance":{"active":false},`+
			`"releaseMemory":{"total":8000,"requestsAtOnce":3,"provisioned":2,"requestsFree":1}},`+
			`{"id":"t2","name":"two","quarantined":true,"maintenance":{"active":true,"reason":"new disk"},"releaseMemory":null}]`),
	}}
	c := f.serve(t)
	got, err := c.ReleaseTargets(ctx)
	if err != nil || len(got) != 2 || len(f.asked) != 1 {
		t.Fatalf("%+v, %v, asked %v", got, err, f.asked)
	}
	if want := (system.ReleaseTarget{ID: "t1", Name: "one", Connected: true, AtOnce: 3, Provisioned: 2, Free: 1}); got[0] != want {
		t.Errorf("%+v, want %+v", got[0], want)
	}
	if two := got[1]; two.Connected || !two.Quarantined || two.Maintenance == nil || two.Maintenance.Reason != "new disk" || two.AtOnce != 0 {
		t.Errorf("%+v", two)
	}
	f.answer["GET /system/api/targets"] = reply(503, `{}`)
	if _, err := c.ReleaseTargets(ctx); err == nil {
		t.Error("qits-system refused, and there was no error")
	}
}
