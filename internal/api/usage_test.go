package api_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/daemonproto"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/testkit"
	"qits.wohlben.eu/qits-release-service/internal/usage"
)

// usageSample is min minutes in: the container uses one core and writes 1 MB
// each minute, on a node that is full.
func usageSample(from time.Time, min int64) daemonproto.UsageSample {
	bytes, node := min*1_000_000, min*5_000_000
	return daemonproto.UsageSample{At: from.Add(time.Duration(min) * time.Minute), Cores: 12, MemoryBytes: 1000,
		Own:  daemonproto.Counters{CPUMs: min * 60_000, WaitCPUMs: min * 30_000, ReadBytes: &bytes, WriteBytes: &bytes, MemoryBytes: 10 + min},
		Node: daemonproto.Counters{CPUMs: min * 12 * 60_000, ReadBytes: &node, WriteBytes: &node, MemoryBytes: 500}}
}

// qits-5539: what the step daemon measured is answered over time and by
// step, with the other requests of the node, and a failed step says that its
// node was short.
func TestTheUsageOfARequestIsServed(t *testing.T) {
	ctx := context.Background()
	env := testkit.Start(t)
	env.Githost.AddRepository(testkit.Repo{ID: "r1", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-ci-service", ShortSlug: "ci"})
	env.Githost.AddRepository(testkit.Repo{ID: "r2", ProjectID: "p1", ProjectSlug: "qits", Name: "qits-dns-service", ShortSlug: "dns"})
	sys := client{t, env, env.Idp.Mint(t, "qits:system")}
	q := store.New(env.Deps.DB)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := env.Deps.DB.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	from := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	// measured opens a request of repo and stores what its container did.
	measured := func(repo, lease string) (name string) {
		t.Helper()
		env.Githost.Push(repo, "ticket/qits-1")
		code, body := sys.do("POST", "/release/api/repositories/"+repo+"/release-requests", `{"branch":"ticket/qits-1"}`)
		if code != http.StatusOK {
			t.Fatalf("open: %d %v", code, body)
		}
		id := field(body, "request", "id").(string)
		exec(`insert into release_container (request_id, owner_ref, container_id, image, fold_generation, state, created_at, updated_at)
			values ($1, $2, $2, 'i', 1, 'ENDED', now(), now())`, id, lease)
		run := stepRun(t, env, id, "FAILED", "")
		// A step's lease is its command, as a real run stores it: never the container's id.
		exec(`update release_step_run set lease_id = $2, target_id = 't1', attempt = 1, detail = 'Exit 1.', started_at = $3, finished_at = $4 where id = $1`,
			run, "step-"+strconv.FormatInt(run, 10)+"-1", from.Add(time.Minute), from.Add(3*time.Minute))
		if err := usage.Store(ctx, q, lease, []daemonproto.UsageSample{usageSample(from, 0), usageSample(from, 1)}); err != nil {
			t.Fatal(err)
		}
		if err := usage.Store(ctx, q, lease, []daemonproto.UsageSample{usageSample(from, 3)}); err != nil {
			t.Fatal(err)
		}
		exec("update release_usage set started_at = $2, updated_at = $3 where lease_id = $1", lease, from, from.Add(3*time.Minute))
		if err := usage.StoreStep(ctx, q, lease, daemonproto.Step{Key: "step-" + strconv.FormatInt(run, 10) + "-1",
			Usage: &daemonproto.StepUsage{Start: usageSample(from, 1), End: usageSample(from, 3), Shared: true}}); err != nil {
			t.Fatal(err)
		}
		// A report of the step by another request's container changes nothing.
		exec(`insert into release_container (request_id, owner_ref, container_id, image, fold_generation, state, created_at, updated_at)
			select id, $2, $2, 'i', 1, 'ENDED', now(), now() from release_request where id <> $1 limit 1`, id, "stranger-of-"+lease)
		if err := usage.StoreStep(ctx, q, "stranger-of-"+lease, daemonproto.Step{Key: "step-" + strconv.FormatInt(run, 10) + "-1",
			Usage: &daemonproto.StepUsage{Start: usageSample(from, 0), End: usageSample(from, 9)}}); err != nil {
			t.Fatal(err)
		}
		return field(body, "request", "qualifiedId").(string)
	}
	mine, other := measured("r1", "lease-a"), measured("r2", "lease-b")

	code, body := sys.do("GET", "/release/api/repositories/-/release-requests/"+mine+"/usage", "")
	if code != http.StatusOK {
		t.Fatalf("%d %v", code, body)
	}
	if v := field(body, "totals"); v.(map[string]any)["writtenBytes"] != 3e6 || field(body, "totals", "cpuSeconds") != 180.0 || field(body, "totals", "peakMemoryBytes") != 13.0 {
		t.Fatalf("totals = %v", v)
	}
	containers := field(body, "containers").([]any)
	if len(containers) != 1 {
		t.Fatalf("containers = %v", containers)
	}
	c := containers[0].(map[string]any)
	points := c["points"].([]any)
	if len(points) != 2 || c["cores"] != 12.0 || len(c["others"].([]any)) != 1 || c["others"].([]any)[0] != other {
		t.Fatalf("container = %v", c)
	}
	if p := points[1].(map[string]any); p["writtenBytes"] != 3e6 || p["cores"] != 1.0 || p["nodeCores"] != 12.0 || p["waitCpu"] != 0.5 || p["seconds"] != 120.0 {
		t.Fatalf("point = %v", p)
	}
	steps := field(body, "steps").([]any)
	if len(steps) != 1 {
		t.Fatalf("steps = %v", steps)
	}
	short := "the node was short of CPU: the step waited for it 50% of the time, and other work used 11 of 12 cores"
	if s := steps[0].(map[string]any); s["writtenBytes"] != 2e6 || s["otherCores"] != 11.0 || s["shared"] != true || s["shortage"] != short {
		t.Fatalf("step = %v", s)
	}
	_, body = sys.do("GET", "/release/api/repositories/-/release-requests/"+mine+"/steps", "")
	if d := field(body, "steps").([]any)[0].(map[string]any)["detail"]; d != "Exit 1. The"+short[3:]+"." {
		t.Fatalf("detail = %v", d)
	}

	// A preparer's container belongs to no request: nothing is kept.
	if err := usage.Store(ctx, q, "preparer", []daemonproto.UsageSample{usageSample(from, 0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.ReadUsage(ctx, "preparer"); err == nil {
		t.Fatal("a preparer's usage was stored")
	}
}
