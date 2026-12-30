package contracts_test

import (
	"context"
	"encoding/json"
	"fmt"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
)

// nodeHomeRows are the reads and the changes of the release requests whose containers are
// nodes-control's (qits-5342, internal/nodehome), beside what the image builders use of the
// same calls: which nodes there are, how far a memory limit is in force, and why a container
// ended. The request for a container is internal/releasefiles'.
func nodeHomeRows(client string, auth map[string]string, on func(string, contracts.Operation) *nodescontrol.Client) []contracts.GoldenRow {
	pass, listed := contracts.OnSchedule("nodehome.Service.Pass"), contracts.OnOperation("putPlacementNodes")
	const (
		admins  = "a running container, asked by an admin"
		full    = "a running container on a node without free memory, asked by an admin"
		lowered = "a running container whose lower memory limit waits, asked by an admin"
		pulled  = "a container whose image is being pulled, asked by an admin"
		away    = "a running container on a node that is away, asked by an admin"
		ended   = "a container that ended by itself, asked by an admin"
	)
	get := func(state string, consumes []string, right func(c nodescontrol.Container) bool) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: pass, State: state, OperationID: "getContainer", Client: client, Variant: "a release request's", RequestHeaders: auth,
			Consumes: append([]string{"id", "generation", "state", "stateSince", "memoryMb", "memoryChange"}, consumes...), Exact: []string{"state"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c, found, err := on(base, op).Container(ctx, op.Params["container"])
				if err == nil && (!found || c.ID == "" || c.Generation < 1 || c.StateSince.IsZero() || c.MemoryChange < 1 || !right(c)) {
					err = fmt.Errorf("the container reads %v %+v", found, c)
				}
				return err
			}}
	}
	nodes := func(trigger contracts.Trigger) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: trigger, State: "nodes, asked by an admin", OperationID: "listNodes", Client: client, RequestHeaders: auth,
			Consumes: []string{"$[*].id", "$[*].target", "$[*].joinedAt", "$[*].capabilities.kvm"},
			// One that has not joined has no time.
			KeepsElements: []string{"$"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := on(base, op).Nodes(ctx)
				if err == nil && (len(got) != 3 || got[0].ID == "" || got[0].Target == "" || got[0].JoinedAt == nil || got[2].JoinedAt != nil) {
					err = fmt.Errorf("the nodes read %+v", got)
				}
				return err
			}}
	}
	// Such a node gets no new release (nodes-145); of a well one health is null.
	unwell := contracts.GoldenRow{Trigger: pass, State: "a node whose health check fails, asked by an admin", OperationID: "listNodes", Client: client, RequestHeaders: auth,
		Consumes: []string{"$[*].id", "$[*].health.reason"}, KeepsElements: []string{"$"},
		Call: func(ctx context.Context, base string, op contracts.Operation) error {
			got, err := on(base, op).Nodes(ctx)
			if err == nil && (len(got) < 2 || got[0].Health == nil || got[0].Health.Reason == "" || got[1].Health != nil) {
				err = fmt.Errorf("the nodes read %+v", got)
			}
			return err
		}}
	raw, _ := json.Marshal(map[string]int{"memoryMb": 4096})
	raise := func(state string, consumes, exact []string, right func(c nodescontrol.Container, err error) bool) contracts.GoldenRow {
		return contracts.GoldenRow{Trigger: pass, State: state, OperationID: "putContainerMemory", Client: client, Variant: "a release request's", RequestHeaders: auth,
			Body: raw, BodyType: "application/json", Consumes: consumes, Exact: exact,
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				if c, err := on(base, op).SetMemory(ctx, op.Params["container"], 4096); !right(c, err) {
					return fmt.Errorf("the memory reads %+v, %v", c, err)
				}
				return nil
			}}
	}
	inForce := []string{"memoryInForce.memoryMb", "memoryInForce.change"}
	return []contracts.GoldenRow{
		nodes(pass), nodes(listed), unwell,
		get(admins, inForce, func(c nodescontrol.Container) bool { return c.LimitMB() == 2048 }),
		get(lowered, append([]string{"memoryWaits.reason"}, inForce...), func(c nodescontrol.Container) bool {
			return c.MemoryMB == 128 && c.MemoryInForce != nil && c.MemoryInForce.MemoryMB == 2048 && c.MemoryWaits != nil
		}),
		get(pulled, nil, func(c nodescontrol.Container) bool { return c.State == nodescontrol.StatePulling }),
		get(away, []string{"lastState"}, func(c nodescontrol.Container) bool {
			return c.LastState != nil && *c.LastState == nodescontrol.StateRunning
		}),
		get(ended, []string{"exitCode", "outOfMemory"}, func(c nodescontrol.Container) bool { return c.ExitCode != nil && c.OutOfMemory }),
		// A raised limit is not in force yet: the step waits for its number.
		raise(admins, append([]string{"memoryMb", "memoryChange"}, inForce...), nil, func(c nodescontrol.Container, err error) bool {
			return err == nil && c.MemoryMB == 4096 && c.MemoryChange == 2 && c.LimitMB() < 4096
		}),
		raise(full, []string{"code", "message", "freeMemoryNeededMb"}, []string{"code"}, func(_ nodescontrol.Container, err error) bool {
			p, ok := nodescontrol.AsProblem(err)
			return ok && p.Code == nodescontrol.CodeNoSpace && p.FreeMemoryNeededMB != nil
		}),
	}
}
