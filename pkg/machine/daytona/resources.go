package daytona

import (
	"context"
	"fmt"

	"github.com/discobox-ai/vm/pkg/machine"
)

// PoolResources lists the pool's sandboxes: every VM, a committed one
// included (a committed VM is its stopped sandbox), and one still being
// made, forked, stopped, or deleted, and a fork whose labels were never
// written, found by its name. The images a base is pulled into
// are the Daytona project's, shared by every pool, and are not listed.
func (d *Driver) PoolResources(ctx context.Context) ([]machine.PoolResource, error) {
	sandboxes, err := d.api.sandboxes(ctx, d.poolLabels(""))
	if err != nil {
		return nil, fmt.Errorf("daytona: list sandboxes: %w", err)
	}
	var out []machine.PoolResource
	add := func(name string, sb sandbox) {
		out = append(out, machine.PoolResource{Kind: machine.ResourceSandbox, ID: sb.ID,
			Name: name, ProviderName: sb.Name, Status: sb.Status})
	}
	for _, sb := range sandboxes {
		name := sb.Labels[labelInstance]
		if !d.ours(sb) || sb.ID == "" || sb.Status == statusDeleted || machine.ValidateName(name) != nil {
			continue
		}
		add(name, sb)
	}
	unlabeled, err := d.leftovers(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("daytona: list sandboxes: %w", err)
	}
	for _, sb := range unlabeled {
		name, _ := d.unlabeled(sb)
		add(name, sb)
	}
	return out, nil
}
