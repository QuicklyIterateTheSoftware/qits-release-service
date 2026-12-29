package contracts_test

import (
	"qits.wohlben.eu/qits-release-service/internal/testkit"
)

// The provider states of the image builders' doors (qits-5760), as `qits
// release-request image-builders` reads them.
const (
	stateBuilder   = "a node with a shared image builder"
	stateNoBuilder = "no node with a shared image builder"
)

func (s *states) imageBuilderStates() map[string]func() params {
	return map[string]func() params{
		stateNoBuilder: func() params { return params{"node": "workstation"} },
		stateBuilder: func() params {
			s.exec(`insert into release_image_builder (node_id, node_name, enabled, memory_mb, changed_at, changed_by, container_id, request_hash,
				state, address, cleaned_at, clean_result)
				values ($1, 'workstation', true, 6144, $2, $3, '00000000-0000-4000-8000-0000000000b2', 'h', 'running', 'tcp://nodes-b2:1234', $2,
				'kept 120 layers, deleted 14 (2.1 GiB)')`, testkit.BuilderNodeID, at, person)
			return params{"node": "workstation"}
		},
	}
}
