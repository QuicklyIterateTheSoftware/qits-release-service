package nodescontrol

import "context"

// Mirror is the mirror of a node for git, packages and images (contract, section 23).
type Mirror struct {
	Node struct {
		ID     string `json:"id"`
		Target string `json:"target"`
	} `json:"node"`
	// Serves: all parts are ready, and the agent said so within the last minute.
	Serves   bool            `json:"serves"`
	Reported *ReportedMirror `json:"reported"`
}

// ManagerAgent runs a mirror that waits for the steps of nodes-control's containers
// before it is replaced.
const ManagerAgent = "agent"

// ReportedMirror is what the node's agent last said of it.
type ReportedMirror struct {
	// Manager is who runs it: ManagerAgent, "runner" (qits-system's), "foreign" or "none".
	Manager   string `json:"manager"`
	Addresses *struct {
		Git      string `json:"git"`
		Packages string `json:"packages"`
		Images   string `json:"images"`
	} `json:"addresses"`
	// StatusVolume is where steps are told to wait for a replacement (section 23.3).
	StatusVolume string `json:"statusVolume"`
	// Directory is where the machine has the repositories.
	Directory string `json:"directory"`
}

// Mirrors is the mirror of every node.
func (c *Client) Mirrors(ctx context.Context) ([]Mirror, error) {
	var out []Mirror
	err := c.get(ctx, "/nodes/api/mirrors", nil, &out)
	return out, err
}
