package boat

import (
	"context"
	"fmt"

	"github.com/discobox-ai/vm/pkg/machine"
)

// PoolResources lists the pool's sandboxes: every VM, and one still being
// made or stopped.
func (d *Driver) PoolResources(ctx context.Context) ([]machine.PoolResource, error) {
	sandboxes, err := d.api.sandboxes(ctx, d.poolLabels(""))
	if err != nil {
		return nil, fmt.Errorf("boat: list sandboxes: %w", err)
	}
	var out []machine.PoolResource
	for _, sb := range sandboxes {
		name := sb.Labels[labelInstance]
		if sb.Labels[labelPool] != d.pool || !live(sb) || machine.ValidateName(name) != nil {
			continue
		}
		out = append(out, machine.PoolResource{Kind: machine.ResourceSandbox, ID: sb.ID,
			Name: name, ProviderName: sb.Name, Status: sb.State})
	}
	return out, nil
}
