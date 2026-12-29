package queue_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/qits-release-service/internal/apigen"
	"qits.wohlben.eu/qits-release-service/internal/queue"
	"qits.wohlben.eu/qits-release-service/internal/store"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// The steps that wait for their lease are in qits-system's order: the
// higher priority first, then the run that started first, then the oldest
// turn (qits-3961).
func TestComputeOrdersNextByPriorityThenRunStart(t *testing.T) {
	waits := func(id int64, request string, priority, runStart, turn int) queue.Row {
		r := leased(row(id, request, id*10, 1, "test", "LEASED", turn), "t1", "Waiting: target ws has 0 of 10000 MB free")
		r.Priority, r.RunStart = priority, at(runStart)
		return r
	}
	rows := []queue.Row{
		waits(1, "a", 2, 10, 10),
		waits(2, "b", 4, 50, 90),
		waits(3, "c", 2, 5, 80),
		waits(4, "d", 2, 5, 70),
	}
	p := queue.Compute(rows, queue.Durations{}, at(100))
	if got, want := ids(p), []int64{2, 4, 3, 1}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
	if pos := p.Places[2].Position; pos == nil || *pos != 1 {
		t.Fatalf("the higher priority is not first: %v", pos)
	}
}

func facts(volumeTarget string) queue.Facts {
	f := queue.Facts{Names: map[string]string{"t1": "laptop", "t2": "server"}}
	f.Row = store.ListRequestPlacementsRow{RequestID: "a", WorkKey: ptr("rel-a"), VolumeState: ptr("HELD")}
	if volumeTarget != "" {
		f.Row.VolumeTargetID = ptr(volumeTarget)
	}
	return f
}

// A request a step of which runs shows its node, its container and the
// step, since it started.
func TestPlacementOfARunningRequest(t *testing.T) {
	f := facts("t1")
	f.Row.ContainerID = ptr("c1")
	f.Container = &system.Use{ID: "c1", TargetID: "t1", State: system.Running, MemoryMB: 6000}
	r := running(row(4, "a", 10, 1, "test", "RUNNING", 40), 45, "t1")
	p := queue.Compute([]queue.Row{r}, queue.Durations{}, at(100))
	got := queue.PlacementOf(f, p.Requests()["a"], true, queue.Wait{Kind: apigen.ReleasePlacementDtoWaitTurn.String()})
	if got.Node == nil || *got.Node != "laptop" || got.Volume.String() != "HELD" {
		t.Fatalf("placement %+v", got)
	}
	if *got.ContainerID != "c1" || *got.ContainerState != system.Running || *got.MemoryMb != 6000 || got.RequestedMb != nil {
		t.Fatalf("container %+v", got)
	}
	if *got.StepRunID != 4 || *got.Phase != "build" || *got.Step != "test" || !got.Since.Equal(at(45)) {
		t.Fatalf("step %+v", got)
	}
	if got.Wait != nil || got.Detail != nil {
		t.Fatalf("a running request waits: %+v", got)
	}
}

// waitsOnNode is r with its wait stored as one on its node.
func waitsOnNode(r queue.Row) queue.Row {
	r.Step.WaitOn = ptr(store.WaitOnNode)
	return r
}

// What a request whose next step does not run waits for, by what its
// leases and its step say.
func TestPlacementOfAWaitingRequest(t *testing.T) {
	next := leased(row(2, "a", 20, 1, "test", "LEASED", 90), "t1", "Waiting: target laptop has 0 of 10000 MB free")
	behind := row(3, "a", 20, 2, "report", "QUEUED", 90)
	cases := []struct {
		name string
		rows []queue.Row
		edit func(*queue.Facts)
		kind string
		node bool
	}{
		{name: "its container grows and waits for memory", rows: []queue.Row{row(2, "a", 20, 1, "test", "LEASED", 90)},
			edit: func(f *queue.Facts) {
				f.Row.ContainerID = ptr("c1")
				f.Container = &system.Use{ID: "c1", TargetID: "t1", State: system.Running, MemoryMB: 1000, RequestedMB: 6000}
			}, kind: apigen.ReleasePlacementDtoWaitMemory.String(), node: true},
		{name: "its container waits for a node", rows: []queue.Row{row(2, "a", 20, 1, "test", "LEASED", 90)},
			edit: func(f *queue.Facts) {
				f.Row.ContainerID = ptr("c1")
				f.Container = &system.Use{ID: "c1", State: system.Queued, RequestedMB: 1000, Detail: "target laptop is not connected"}
			}, kind: apigen.ReleasePlacementDtoWaitNode.String()},
		{name: "its container waits for a node in maintenance, whatever the reason says", rows: []queue.Row{row(2, "a", 20, 1, "test", "LEASED", 90)},
			edit: func(f *queue.Facts) {
				f.Row.ContainerID = ptr("c1")
				f.Container = &system.Use{ID: "c1", State: system.Queued, RequestedMB: 1000,
					Detail: "target laptop is in maintenance until 2026-12-25 06:00Z (memory and builder upgrade)"}
			}, kind: apigen.ReleasePlacementDtoWaitNode.String()},
		{name: "its step waits for a node in maintenance", rows: []queue.Row{leased(row(2, "a", 20, 1, "test", "LEASED", 90), "t1",
			"Waiting: target laptop is in maintenance until 18:00Z")}, kind: apigen.ReleasePlacementDtoWaitNode.String()},
		{name: "an image build waits for a builder", rows: []queue.Row{next},
			edit: func(f *queue.Facts) {
				f.Builds = []system.Use{{ID: "b1", SlotType: "IMAGE_BUILD", State: system.Queued, Detail: "no builder is free"}}
			}, kind: apigen.ReleasePlacementDtoWaitBuilder.String()},
		{name: "its step's lease waits for memory", rows: []queue.Row{next}, kind: apigen.ReleasePlacementDtoWaitMemory.String(), node: true},
		{name: "its container at nodes-control waits for memory, whoever's turn it is", rows: []queue.Row{func() queue.Row {
			r := leased(row(2, "a", 20, 1, "test", "LEASED", 90), "t1", "Waiting: no space available: 2048 MiB were asked for. It is the turn of dev-qits-image-builder")
			r.Step.WaitRoomMb = ptr(int32(2048))
			return r
		}()}, kind: apigen.ReleasePlacementDtoWaitMemory.String(), node: true},
		{name: "its step waits for the preparer", rows: []queue.Row{leased(row(2, "a", 20, 1, "test", "LEASED", 90), "t1",
			"the preparer runs 2 commands; this one waits for its turn")}, kind: apigen.ReleasePlacementDtoWaitPreparer.String(), node: true},
		{name: "its step waits for a node to hold its work volume", rows: []queue.Row{leased(row(2, "a", 20, 1, "test", "LEASED", 90), "t1",
			"the target cannot start the command yet; it waits: target: the command cannot start yet: "+
				"the step daemon refused step-2-1: the work volume of rel-a is not held on this target")}, kind: apigen.ReleasePlacementDtoWaitNode.String()},
		{name: "its step waits for its container's step daemon", rows: []queue.Row{leased(row(2, "a", 20, 1, "test", "LEASED", 90), "t1",
			"Waiting: the target cannot start the command yet; it waits: target: the command cannot start yet: "+
				"the step daemon of c1 is not connected; step-2-1 waits for it")}, kind: apigen.ReleasePlacementDtoWaitNode.String()},
		{name: "its node did not start its command, whatever the words say", rows: []queue.Row{waitsOnNode(leased(row(2, "a", 20, 1, "test", "LEASED", 90), "t1",
			"Waiting: its node did not start the command: the builder's preparer has no memory for it"))},
			edit: func(f *queue.Facts) {
				f.Row.ContainerID = ptr("c1")
				f.Container = &system.Use{ID: "c1", TargetID: "t1", State: system.Running, MemoryMB: 1000, RequestedMB: 6000}
			}, kind: apigen.ReleasePlacementDtoWaitNode.String()},
		{name: "its node's mirror does not serve yet", rows: []queue.Row{waitsOnNode(leased(row(2, "a", 20, 1, "test", "LEASED", 90), "t1",
			"Waiting: the target cannot start the command yet; it waits: the node mirror does not serve its artifacts, git yet"))}, kind: apigen.ReleasePlacementDtoWaitNode.String()},
		{name: "its node downloads the image of its container", rows: []queue.Row{leased(row(2, "a", 20, 1, "test", "LEASED", 90), "t1",
			"Waiting: its node downloads the image release-tools since 2026-12-22T15:30:13Z")}, kind: apigen.ReleasePlacementDtoWaitNode.String(), node: true},
		{name: "its step waits for its turn", rows: []queue.Row{row(2, "a", 20, 1, "test", "STARTING", 90)}, kind: apigen.ReleasePlacementDtoWaitTurn.String()},
		{name: "its step waits for the one before it", rows: []queue.Row{behind}, kind: apigen.ReleasePlacementDtoWaitStep.String()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := facts("t1")
			if c.edit != nil {
				c.edit(&f)
			}
			p := queue.Compute(c.rows, queue.Durations{}, at(100))
			got := queue.PlacementOf(f, p.Requests()["a"], true, queue.Wait{Kind: apigen.ReleasePlacementDtoWaitTurn.String()})
			if got.Since != nil || got.Wait == nil || got.Step == nil || got.Detail == nil || *got.Detail == "" {
				t.Fatalf("placement %+v", got)
			}
			if got.Wait.String() != c.kind {
				t.Fatalf("wait %s, want %s: %s", *got.Wait, c.kind, *got.Detail)
			}
			if c.node != (got.WaitNode != nil) || c.node && *got.WaitNode != "laptop" {
				t.Fatalf("wait node %v, want one: %t", got.WaitNode, c.node)
			}
		})
	}
}

// A request with no live step waits for what the request says, and for a
// node to hold its volume when it would build.
func TestPlacementOfARequestWithNoLiveStep(t *testing.T) {
	f := facts("")
	f.Row.VolumeState, f.Row.VolumeDetail = ptr("COMMISSIONING"), ptr("every release target holds as many requests as it runs at once")
	got := queue.PlacementOf(f, queue.Summary{}, false, queue.Wait{Kind: apigen.ReleasePlacementDtoWaitBuild.String(), Detail: "Waits for Build."})
	if got.Wait.String() != apigen.ReleasePlacementDtoWaitNode.String() || got.Node != nil || got.Step != nil {
		t.Fatalf("placement %+v", got)
	}
	got = queue.PlacementOf(f, queue.Summary{}, false, queue.Wait{Kind: apigen.ReleasePlacementDtoWaitApproval.String(), Detail: "Waits for approval."})
	if got.Wait.String() != apigen.ReleasePlacementDtoWaitApproval.String() || *got.Detail != "Waits for approval." {
		t.Fatalf("placement %+v", got)
	}
}

// A request whose release image is actively building or pushing shows as
// RUNNING (not WAITING on publish artifacts) unless its container or shared
// builder is still queued.
func TestPlacementOfActiveImageBuild(t *testing.T) {
	publishHold := row(9, "a", 30, 1, "publish artifacts", "QUEUED", 90)
	publishHold.Step.Phase = "publish"
	p := queue.Compute([]queue.Row{publishHold}, queue.Durations{}, at(100))
	sum := p.Requests()["a"]
	started := at(80)

	t.Run("own build running in container", func(t *testing.T) {
		f := facts("t1")
		f.Row.ContainerID = ptr("c1")
		f.Container = &system.Use{ID: "c1", TargetID: "t1", State: system.Running, MemoryMB: 4000}
		f.ImageBuild = &store.ReleaseImageBuild{Name: "qits/app", State: "BUILDING", LeaseID: ptr("imgr-0123456789abcdef-4000"), UpdatedAt: started}
		place, ok := queue.ImageBuildPlace(f)
		if !ok || place.Group != queue.Running || place.Reason != nil {
			t.Fatalf("place = %+v, ok = %t", place, ok)
		}
		got := queue.PlacementOf(f, sum, true, queue.Wait{Kind: apigen.ReleasePlacementDtoWaitDeploy.String()})
		if got.Wait != nil || got.Detail != nil {
			t.Fatalf("running image build waits: %+v", got)
		}
		// qits-5234: the step that waits for it, whose log is the build's.
		if got.StepRunID == nil || *got.StepRunID != 9 {
			t.Fatalf("the image build does not name the step that waits: %+v", got)
		}
		// No other step is named, and none when none is live.
		other := row(8, "a", 30, 1, "stage artifacts", "QUEUED", 90)
		other.Step.Phase = "publish"
		if got := queue.PlacementOf(f, queue.Compute([]queue.Row{other}, queue.Durations{}, at(100)).Requests()["a"], true, queue.Wait{}); got.StepRunID != nil {
			t.Fatalf("another step is named: %+v", got)
		}
		if got := queue.PlacementOf(f, sum, false, queue.Wait{}); got.StepRunID != nil {
			t.Fatalf("a step that is not live is named: %+v", got)
		}
		if got.Phase == nil || *got.Phase != "publish" || got.Step == nil || *got.Step != "build image qits/app" {
			t.Fatalf("phase/step = %v/%v", got.Phase, got.Step)
		}
		if got.Since == nil || !got.Since.Equal(started) {
			t.Fatalf("since = %v, want %v", got.Since, started)
		}
	})

	t.Run("preparer push running", func(t *testing.T) {
		f := facts("t1")
		f.ImageBuild = &store.ReleaseImageBuild{Name: "qits/app", State: "BUILDING", LeaseID: ptr("imgp-0123456789abcdef-deadbeef"), UpdatedAt: started}
		place, ok := queue.ImageBuildPlace(f)
		if !ok || place.Group != queue.Running {
			t.Fatalf("place = %+v, ok = %t", place, ok)
		}
		got := queue.PlacementOf(f, sum, true, queue.Wait{Kind: apigen.ReleasePlacementDtoWaitDeploy.String()})
		if got.Wait != nil || got.Step == nil || *got.Step != "push image qits/app" || got.Since == nil || !got.Since.Equal(started) {
			t.Fatalf("placement = %+v", got)
		}
	})

	t.Run("own build waiting for container memory", func(t *testing.T) {
		f := facts("t1")
		f.Row.ContainerID = ptr("c1")
		f.Container = &system.Use{ID: "c1", TargetID: "t1", State: system.Running, MemoryMB: 1000, RequestedMB: 4000}
		f.ImageBuild = &store.ReleaseImageBuild{Name: "qits/app", State: "BUILDING", LeaseID: ptr("imgr-0123456789abcdef-4000"), UpdatedAt: started}
		place, ok := queue.ImageBuildPlace(f)
		if !ok || place.Group != queue.Waiting || place.Reason == nil {
			t.Fatalf("place = %+v, ok = %t", place, ok)
		}
		got := queue.PlacementOf(f, sum, true, queue.Wait{Kind: apigen.ReleasePlacementDtoWaitDeploy.String()})
		if got.Wait == nil || got.Wait.String() != apigen.ReleasePlacementDtoWaitMemory.String() || got.WaitNode == nil || *got.WaitNode != "laptop" || got.Since != nil {
			t.Fatalf("placement = %+v", got)
		}
	})

	t.Run("shared builder queued vs running", func(t *testing.T) {
		f := facts("t1")
		f.ImageBuild = &store.ReleaseImageBuild{Name: "qits/app", State: "BUILDING", LeaseID: ptr("lease-b1"), UpdatedAt: started}
		f.Builds = []system.Use{{ID: "lease-b1", SlotType: "IMAGE_BUILD", State: system.Queued, Detail: "no builder is free"}}
		place, ok := queue.ImageBuildPlace(f)
		if !ok || place.Group != queue.Waiting {
			t.Fatalf("queued builder place = %+v, ok = %t", place, ok)
		}
		got := queue.PlacementOf(f, sum, true, queue.Wait{Kind: apigen.ReleasePlacementDtoWaitDeploy.String()})
		if got.Wait == nil || got.Wait.String() != apigen.ReleasePlacementDtoWaitBuilder.String() || got.Since != nil {
			t.Fatalf("queued builder placement = %+v", got)
		}

		f.Builds = []system.Use{{ID: "lease-b1", SlotType: "IMAGE_BUILD", State: system.Running}}
		place, ok = queue.ImageBuildPlace(f)
		if !ok || place.Group != queue.Running {
			t.Fatalf("running builder place = %+v, ok = %t", place, ok)
		}
		got = queue.PlacementOf(f, sum, true, queue.Wait{Kind: apigen.ReleasePlacementDtoWaitDeploy.String()})
		if got.Wait != nil || got.Step == nil || *got.Step != "build image qits/app" || got.Since == nil {
			t.Fatalf("running builder placement = %+v", got)
		}
	})
}

type uses struct {
	calls int
	err   error
}

func (u *uses) Uses(context.Context) ([]system.Use, error) {
	u.calls++
	if u.err != nil {
		return nil, u.err
	}
	return []system.Use{{ID: "c1", WorkKey: "rel-a", State: system.Running}}, nil
}

// qits-system's leases are read once for many reads, and a failed read
// keeps what was read before.
func TestReaderKeepsTheLeasesForAWhile(t *testing.T) {
	now := at(0)
	u := &uses{}
	r := &queue.Reader{Leases: u, Now: func() time.Time { return now }}
	for range 3 {
		if got := queue.UsesOf(r); len(got) != 1 {
			t.Fatalf("uses %v", got)
		}
	}
	if u.calls != 1 {
		t.Fatalf("qits-system asked %d times, want once", u.calls)
	}
	now = now.Add(10 * time.Second)
	u.err = errors.New("down")
	if got := queue.UsesOf(r); len(got) != 1 || u.calls != 2 {
		t.Fatalf("uses %v after %d calls", got, u.calls)
	}
}
