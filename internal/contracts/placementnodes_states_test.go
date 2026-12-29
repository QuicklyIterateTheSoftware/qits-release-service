package contracts_test

import (
	"context"

	"qits.wohlben.eu/qits-release-service/internal/nodehome/nodehometest"
	"qits.wohlben.eu/qits-release-service/internal/room"
)

// The provider states of the nodes whose release requests have their containers at
// nodes-control (qits-5342): the doors of the list, and what a listed node takes, as
// qits-maintenance reads it.
const (
	stateListed      = "a node listed for release containers at nodes-control"
	stateNotListed   = "no node listed for release containers at nodes-control"
	stateNodesOfBoth = "nodes that take release requests, one of them at nodes-control"
)

func (s *states) placementNodesStates() map[string]func() params {
	listed := func(id, name string) {
		s.exec(`insert into release_node (node_id, node_name, position, added_at, added_by) values ($1, $2, 0, $3, $4)`, id, name, at, person)
	}
	return map[string]func() params{
		stateNotListed: func() params { return params{} },
		stateListed:    func() params { listed("node-1", "workstation"); return params{} },
		stateNodesOfBoth: func() params {
			s.queue()
			listed(otherTargetID, "laptop")
			// One request is there.
			s.exec(`insert into release_node_volume (work_key, node_id, node_name, requires, held_at) values ('rel-csa-rr-9', $1, 'laptop', '{}', $2)`, otherTargetID, at)
			s.exec(`insert into release_node_container (container_id, volume_id, owner_ref, request, created_at, requested_at, generation)
				select '00000000-0000-4000-8000-0000000000c1', id, 'step-900-1', '{}', $1, $1, 1 from release_node_volume`, at)
			s.useQueueClock()
			q := s.env.Deps.Requests.Queue
			q.Nodes = recordedNodes{
				{ID: targetID, Name: targetName, Connected: true, AtOnce: 2, Provisioned: 1, Free: 1},
				{ID: otherTargetID, Name: "laptop", Connected: true},
			}
			nodes := nodehometest.New()
			nodes.Node(otherTargetID, "laptop", 20000)
			q.Containers = &room.Containers{API: nodes, Placed: s.env.Deps.Nodes.Placed,
				Service: func(context.Context) (string, error) { return nodehometest.Service, nil }}
			return params{"projectId": projectID}
		},
	}
}
