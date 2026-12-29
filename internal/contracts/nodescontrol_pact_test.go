package contracts_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/contracts"
	nodescontrolgm "qits.wohlben.eu/qits-release-service/internal/contracts/foreign/nodescontrol"
	"qits.wohlben.eu/qits-release-service/internal/nodescontrol"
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
	const client = "internal/nodescontrol.Client.get"
	trigger := contracts.OnOperation("listReleaseNodes")
	auth := map[string]string{"Authorization": "{authorization}"}
	on := func(base string, op contracts.Operation) *nodescontrol.Client {
		return nodescontrol.New(base, stateBearer(op.Params["authorization"]))
	}
	return contracts.MustReadGoldenMasters(t, nodescontrolgm.FS, "nodes-control-goservice").Pact(t, "qits-release-service", nil,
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
	)
}
