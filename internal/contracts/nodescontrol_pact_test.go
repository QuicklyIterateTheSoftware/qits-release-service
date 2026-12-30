package contracts_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	nodescontrolgm "qits.wohlben.eu/qits-release-service/internal/contracts/foreign/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/imagebuilder"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/releasefiles"
	"qits.wohlben.eu/qits-release-service/internal/target"
)

// stateBearer is a provider state's Authorization value as the client's token source.
type stateBearer string

func (b stateBearer) Token(context.Context) (string, error) {
	return strings.TrimPrefix(string(b), "Bearer "), nil
}

// nodesControlPact is what listReleaseNodes reads of nodes-control for a node whose
// release requests have their containers there (qits-5764): how loaded the node is,
// and what this service may still use of its memory.
func nodesControlPact(t *testing.T) contracts.ConsumerPact {
	const client = "internal/nodescontrol.Client.do"
	trigger := contracts.OnOperation("listReleaseNodes")
	auth := map[string]string{"Authorization": "{authorization}"}
	on := func(base string, op contracts.Operation) *nodescontrol.Client {
		return nodescontrol.New(base, stateBearer(op.Params["authorization"]))
	}
	rows := slices.Concat(imageBuilderRows(t, client, auth, on), releaseFileRows(t, client, auth, on), nodeHomeRows(client, auth, on))
	return contracts.MustReadGoldenMasters(t, nodescontrolgm.FS, "nodes-control-goservice").Pact(t, "qits-release-service", nil, append(rows,
		contracts.GoldenRow{
			Trigger: trigger, State: "the resources of nodes, asked by an agent of the platform", OperationID: "listNodeResources", Client: client,
			RequestHeaders: auth,
			Consumes: []string{"$[*].nodeId", "$[*].target", "$[*].state", "$[*].containerMemory.freeBytes", "$[*].load.seconds",
				"$[*].load.average.oneMinute", "$[*].load.average.cpus", "$[*].load.busy.percent"},
			// A node whose report is out of date or missing has no figures: each element as it is.
			KeepsElements: []string{"$"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := on(base, op).Resources(ctx)
				if err != nil {
					return err
				}
				if len(got) != 3 || got[0].NodeID == "" || got[0].Target == "" || got[0].State != nodescontrol.StateCurrent ||
					got[0].ContainerMemory == nil || got[0].ContainerMemory.FreeBytes <= 0 || got[0].Load == nil || got[0].Load.Seconds == nil ||
					got[0].Load.Average == nil || got[0].Load.Average.CPUs == nil || got[0].Load.Busy == nil {
					return fmt.Errorf("the resources read %+v", got)
				}
				if got[1].State == nodescontrol.StateCurrent || got[1].Load != nil || got[2].ContainerMemory != nil {
					return fmt.Errorf("the resources of the nodes that are away read %+v", got[1:])
				}
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger: trigger, State: "a node with allotments, asked by an admin", OperationID: "listAllotments", Client: client,
			RequestHeaders: auth, Query: map[string]string{"service": "dev-qits-release"},
			Consumes: []string{"$[*].node.id", "$[*].service", "$[*].applies", "$[*].allottedMb", "$[*].usedMb", "$[*].newJobMb"},
			// Recorded for two services; asked for one, it answers a row for each node.
			AnyLength: []string{"$"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := on(base, op).Allotments(ctx, "dev-qits-release")
				if err == nil && (len(got) == 0 || got[0].Node.ID == "" || got[0].Service == "" || !got[0].Applies || got[0].AllottedMB == nil || got[0].NewJobMB == nil) {
					err = fmt.Errorf("the allotments read %+v", got)
				}
				return err
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("getReleaseRequestUsage"), State: "a container with usage series, asked by an admin", OperationID: "getContainerUsage", Client: client,
			RequestHeaders: auth,
			Consumes: []string{"containerId", "node", "cores", "nodeMemoryBytes", "diskMeasured", "endedAt", "everySeconds",
				"points[].at", "points[].cpuMs", "points[].memoryBytes", "points[].readBytes", "points[].writeBytes",
				"points[].waitCpuMs", "points[].waitDiskMs", "points[].waitMemoryMs",
				"points[].nodeCpuMs", "points[].nodeMemoryBytes", "points[].nodeReadBytes", "points[].nodeWriteBytes",
				"points[].nodeWaitCpuMs", "points[].nodeWaitDiskMs", "points[].nodeWaitMemoryMs"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, found, err := on(base, op).ContainerUsage(ctx, op.Params["container"], nil, nil)
				if err != nil {
					return err
				}
				if !found || got.ContainerID == "" || got.Node == "" || got.Cores == nil || got.EverySeconds < 1 || len(got.Points) == 0 {
					return fmt.Errorf("the container usage read %v %+v", found, got)
				}
				if len(got.Samples()) != len(got.Points) {
					return fmt.Errorf("mapped %d samples for %d points", len(got.Samples()), len(got.Points))
				}
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger: contracts.OnOperation("getReleaseRequestUsage"), State: "no such container, asked by an admin", OperationID: "getContainerUsage", Client: client,
			RequestHeaders: auth, Consumes: []string{"code", "message"}, Exact: []string{"code"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, found, err := on(base, op).ContainerUsage(ctx, op.Params["container"], nil, nil)
				if err == nil && found {
					return fmt.Errorf("unknown container usage was found")
				}
				return err
			},
		},
	)...)
}

// releaseFileRows are the calls that give releases on a node what they need beside their
// container (qits-5342, internal/releasefiles). What its standing containers are asked
// for beside these requests is what imageBuilderRows asks.
func releaseFileRows(t *testing.T, client string, auth map[string]string, on func(string, contracts.Operation) *nodescontrol.Client) []contracts.GoldenRow {
	pass := contracts.OnSchedule("releasefiles.Service.Converge")
	const (
		image   = "registry.qits.example.test/qits/build-images/release-tools"
		node    = "0198c0de-0000-4000-8000-000000000001"
		mine    = "a node whose mirror its agent has, asked by an admin"
		sandbox = "a node whose agent knows the process sandbox, asked by a service of the project qits"
	)
	pinned := image + "@sha256:" + strings.Repeat("a", 64)
	var m nodescontrol.ReportedMirror
	if err := json.Unmarshal([]byte(`{"manager":"agent","addresses":{"git":"http://172.20.0.1:47380/git/","packages":"http://172.20.0.1:47380/artifacts/registry/","images":"http://172.21.0.1:47381"},
		"statusVolume":"qits-system-runner-node-git-0198c0de","directory":"/srv/qits/qits-workspaces/node-work/mirror/githost"}`), &m); err != nil {
		t.Fatal(err)
	}
	put := func(variant string, r nodescontrol.Request) contracts.GoldenRow {
		r.Node = "laptop"
		if r.Secrets == nil {
			r.Secrets = map[string]string{}
		}
		r.Secrets["QITS_RELEASE_DAEMON_TOKEN"] = "qits_tok_contract"
		r.RegistryLogin = &nodescontrol.RegistryLogin{Username: "token", Password: "qits_tok_contract"}
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return contracts.GoldenRow{Trigger: pass, State: sandbox, OperationID: "putContainer", Client: client, Variant: variant, RequestHeaders: auth,
			Body: raw, BodyType: "application/json", Consumes: []string{"id", "generation", "state", "problem"}, Exact: []string{"state"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				_, err := on(base, op).Put(ctx, op.Params["container"], r)
				return err
			}}
	}
	release, err := releasefiles.RequestOf(releasefiles.Ask{NodeID: node, ContainerID: node, WorkKey: "rel-qrels-rr-12", OwnerRef: "rel-qrels-rr-12-c1",
		Spec: target.Spec{Image: pinned, User: "1001", Env: map[string]string{"QITS_RELEASE_IMAGE_BUILDER": "rootless-buildkit"}, ProjectID: node, Repository: "repo", GitReadOnly: true}},
		m, "registry.qits.example.test", true, true, 0)
	if err != nil {
		t.Fatal(err)
	}
	release.MemoryMB = 2048 // what internal/nodehome asks with: no tmpfs may be larger
	return []contracts.GoldenRow{
		put("a request", release),
		put("preparer", releasefiles.PreparerOf(node, node, pinned, nil, m)),
		put("keeper", releasefiles.KeeperOf(node, pinned, m.StatusVolume)),
		{Trigger: pass, State: mine, OperationID: "listMirrors", Client: client, RequestHeaders: auth,
			Consumes: []string{"$[*].node.id", "$[*].serves", "$[*].reported.addresses.git", "$[*].reported.addresses.packages", "$[*].reported.addresses.images",
				"$[*].reported.statusVolume", "$[*].reported.directory", "$[*].reported.manager"},
			KeepsElements: []string{"$"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := on(base, op).Mirrors(ctx)
				if err == nil && (len(got) == 0 || !got[0].Serves || got[0].Reported == nil || got[0].Reported.Manager != nodescontrol.ManagerAgent || got[0].Node.ID == "" || got[0].Reported.Addresses == nil ||
					got[0].Reported.Addresses.Git == "" || got[0].Reported.StatusVolume == "" || got[0].Reported.Directory == "") {
					err = fmt.Errorf("the mirrors read %+v", got)
				}
				return err
			}},
	}
}

// imageBuilderRows are the calls that keep the shared image builder of a node
// (qits-5760, internal/imagebuilder).
func imageBuilderRows(t *testing.T, client string, auth map[string]string, on func(string, contracts.Operation) *nodescontrol.Client) []contracts.GoldenRow {
	var (
		pass     = contracts.OnSchedule("imagebuilder.Service.Converge")
		begin    = contracts.OnSchedule("daemontarget.Target.Run")
		reads    = []string{"id", "memoryMb", "generation", "wanted", "state", "problem"}
		problems = []string{"code", "message"}
		// The request as a builder has it. 2048 MiB, as the states record, so there is room.
		request = imagebuilder.Spec{Node: "laptop", MemoryMB: 2048, Image: "registry.qits.example.test/qits/build-images/release-tools@sha256:" + strings.Repeat("a", 64),
			Registry: "registry.qits.example.test", Cache: "http://172.21.0.1:47381", Network: "qits-system-runner-shared-00000000",
			Env: map[string]string{"QITS_RELEASE_DAEMON_URL": "wss://release.qits.example.test/release/daemon"}, Secrets: map[string]string{"QITS_RELEASE_DAEMON_TOKEN": "qits_tok_contract"}}.Request()
	)
	request.RegistryLogin = &nodescontrol.RegistryLogin{Username: "token", Password: "qits_tok_contract"}
	const (
		sandbox = "a node whose agent knows the process sandbox, asked by a service of the project qits"
		running = "a running container, asked by an admin"
		full    = "a running container on a node without free memory, asked by an admin"
		ended   = "a container that ended by itself, asked by an admin"
		givenUp = "a container that was given up, asked by an admin"
		away    = "a running container on a node that is away, asked by an admin"
		stopped = "a stopped container on a node without free memory, asked by an admin"
		none    = "no such container, asked by an admin"
	)
	row := func(state, operation, refusal string, body any, call func(context.Context, *nodescontrol.Client, string) error) contracts.GoldenRow {
		r := contracts.GoldenRow{Trigger: pass, State: state, OperationID: operation, Client: client, RequestHeaders: auth, Consumes: reads, Exact: []string{"state"}}
		if operation == "giveUpContainer" {
			r.Consumes, r.Exact = nil, nil
		}
		if refusal != "" {
			r.Consumes, r.Exact = problems, []string{"code"}
		}
		if body != nil {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			r.Body, r.BodyType = raw, "application/json"
		}
		r.Call = func(ctx context.Context, base string, op contracts.Operation) error {
			id := op.Params["container"]
			if state == full && operation == "putContainer" {
				id = op.Params["other"]
			}
			err := call(ctx, on(base, op), id)
			switch {
			case refusal != "" && !nodescontrol.Is(err, refusal):
				return fmt.Errorf("the call answered %v, want the refusal %s", err, refusal)
			case refusal != "":
				return nil
			}
			return err
		}
		return r
	}
	put := func(state, refusal string) contracts.GoldenRow {
		return row(state, "putContainer", refusal, request, func(ctx context.Context, c *nodescontrol.Client, id string) error {
			got, err := c.Put(ctx, id, request)
			if err == nil && (got.ID != id || got.Generation < 1) {
				err = fmt.Errorf("the container reads %+v", got)
			}
			return err
		})
	}
	get := func(state, want string) contracts.GoldenRow {
		return row(state, "getContainer", "", nil, func(ctx context.Context, c *nodescontrol.Client, id string) error {
			got, found, err := c.Container(ctx, id)
			if err == nil && (!found || got.State != want) {
				err = fmt.Errorf("the container reads %v %+v, want it %s", found, got, want)
			}
			return err
		})
	}
	// The name on its network is what builds connect to.
	named := get(running, nodescontrol.StateRunning)
	named.Consumes = append([]string{"inspect.Name"}, named.Consumes...)
	named.Call = func(ctx context.Context, base string, op contracts.Operation) error {
		got, _, err := on(base, op).Container(ctx, op.Params["container"])
		if err == nil && got.DockerName() != "nodes-"+op.Params["container"] {
			err = fmt.Errorf("the container's name reads %q", got.DockerName())
		}
		return err
	}
	unknown := row(none, "getContainer", "", nil, func(ctx context.Context, c *nodescontrol.Client, id string) error {
		_, found, err := c.Container(ctx, id)
		if err == nil && found {
			err = fmt.Errorf("a container that is not there was found")
		}
		return err
	})
	unknown.Consumes, unknown.Exact = problems, []string{"code"}
	memory := func(state, refusal string) contracts.GoldenRow {
		return row(state, "putContainerMemory", refusal, map[string]int{"memoryMb": 2048}, func(ctx context.Context, c *nodescontrol.Client, id string) error {
			_, err := c.SetMemory(ctx, id, 2048)
			return err
		})
	}
	start := func(state, refusal string) contracts.GoldenRow {
		return row(state, "startContainer", refusal, nil, func(ctx context.Context, c *nodescontrol.Client, id string) error {
			_, err := c.Start(ctx, id)
			return err
		})
	}
	giveUp := func(state string, want bool) contracts.GoldenRow {
		r := row(state, "giveUpContainer", "", nil, func(ctx context.Context, c *nodescontrol.Client, id string) error {
			found, err := c.GiveUp(ctx, id)
			if err == nil && found != want {
				err = fmt.Errorf("the give-up answered found %v, want %v", found, want)
			}
			return err
		})
		if !want {
			r.Consumes, r.Exact = problems, []string{"code"}
		}
		return r
	}
	// Before the give-up: the store goes with the builder.
	stop := func(state, refusal string) contracts.GoldenRow {
		return row(state, "stopContainer", refusal, nil, func(ctx context.Context, c *nodescontrol.Client, id string) error { return c.Stop(ctx, id) })
	}
	remove := func(state, refusal string) contracts.GoldenRow {
		return row(state, "removeContainerVolume", refusal, nil, func(ctx context.Context, c *nodescontrol.Client, id string) error {
			err := c.RemoveVolume(ctx, id, "work")
			if refusal == nodescontrol.CodeUnknownVolume && err == nil {
				err = &nodescontrol.Problem{Status: 404, Code: refusal}
			}
			return err
		})
	}
	const halted, bare = "a stopped container, asked by an admin", "a container without volumes, asked by an admin"
	return []contracts.GoldenRow{
		stop(running, ""), stop(none, nodescontrol.CodeUnknownContainer), stop(givenUp, nodescontrol.CodeEnded),
		remove(halted, ""), remove(bare, nodescontrol.CodeUnknownVolume),
		put(sandbox, ""), put(givenUp, nodescontrol.CodeEnded), put(full, nodescontrol.CodeNoSpace),
		named, get(ended, nodescontrol.StateExited), get(away, nodescontrol.StateNodeAway), unknown,
		memory(running, ""), memory(full, nodescontrol.CodeNoSpace),
		start(ended, ""), start(stopped, nodescontrol.CodeNoSpace),
		giveUp(running, true), giveUp(none, false),
		{Trigger: pass, State: "a node whose mirror the runner of qits-system has, asked by an admin", OperationID: "getNodeMirror", Client: client,
			RequestHeaders: auth, Consumes: []string{"reported.addresses.images"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := on(base, op).ImageCache(ctx, op.Params["node"])
				if err == nil && got == "" {
					err = fmt.Errorf("the mirror has no address for images")
				}
				return err
			}},
		// Whether a build may start in a builder: the free space of its disk.
		{Trigger: begin, State: "the resources of nodes, asked by an agent of the platform", OperationID: "listNodeResources", Client: client,
			Variant: "disk", RequestHeaders: auth, Consumes: []string{"$[*].nodeId", "$[*].state", "$[*].fileSystems[].sizeBytes", "$[*].fileSystems[].availableBytes"},
			KeepsElements: []string{"$"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := on(base, op).Resources(ctx)
				if err == nil && (len(got) == 0 || len(got[0].FileSystems) == 0 || got[0].FileSystems[0].SizeBytes <= 0 || got[0].FileSystems[0].AvailableBytes <= 0) {
					err = fmt.Errorf("the file systems read %+v", got)
				}
				return err
			}},
	}
}
