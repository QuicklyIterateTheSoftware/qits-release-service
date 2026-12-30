package contracts_test

import (
	"fmt"

	"qits.wohlben.eu/qits-release-service/internal/nodehome/nodehometest"
	"qits.wohlben.eu/qits-release-service/internal/system"
)

// The provider states of the nodes for release requests (qits-5342): the doors of the list, and what a listed node takes, as
// qits-maintenance reads it.
const (
	stateListed      = "a node listed for release containers at nodes-control"
	stateNotListed   = "no node listed for release containers at nodes-control"
	stateNodesOfBoth = "nodes that take release requests, one of them at nodes-control"
)

func (s *states) placementNodesStates() map[string]func() params {
	position := 0
	listed := func(id, name string) {
		s.exec(`insert into release_node (node_id, node_name, position, added_at, added_by) values ($1, $2, $3, $4, $5)`, id, name, position, at, person)
		position++
	}
	return map[string]func() params{
		stateNotListed: func() params { return params{} },
		stateListed:    func() params { listed("node-1", "workstation"); return params{} },
		stateNodesOfBoth: func() params {
			s.queue()
			// One request is on each.
			for i, n := range []system.Node{{ID: targetID, Name: targetName}, {ID: otherTargetID, Name: "laptop"}} {
				listed(n.ID, n.Name)
				key := fmt.Sprint("rel-csa-rr-", 8+i)
				s.exec(`insert into release_node_volume (work_key, node_id, node_name, requires, held_at) values ($1, $2, $3, '{}', $4)`, key, n.ID, n.Name, at)
				s.exec(`insert into release_node_container (container_id, volume_id, owner_ref, request, created_at, requested_at, generation)
					select $1, id, $2, '{}', $3, $3, 1 from release_node_volume where work_key = $4`,
					fmt.Sprintf("00000000-0000-4000-8000-0000000000c%d", i), fmt.Sprintf("step-90%d-1", i), at, key)
			}
			s.useQueueClock()
			nodes := nodehometest.New()
			nodes.Node(targetID, targetName, 8000)
			nodes.Node(otherTargetID, "laptop", 20000)
			s.takes(nodes, s.env.Deps.Nodes.Placed, system.Node{ID: targetID, Name: targetName}, system.Node{ID: otherTargetID, Name: "laptop"})
			return params{"projectId": projectID}
		},
	}
}
