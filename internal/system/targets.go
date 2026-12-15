package system

import "context"

// TargetNames names qits-system's targets by id (GET /targets): the step
// reads show a step's target by its name (qits-3953).
func (c *Client) TargetNames(ctx context.Context) (map[string]string, error) {
	list, err := c.Leases.ListTargets(ctx)
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(list))
	for _, t := range list {
		names[t.ID] = t.Name
	}
	return names, nil
}
