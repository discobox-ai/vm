package archil

import (
	"context"
	"fmt"

	"github.com/discobox-ai/vm/pkg/machine"
)

// PoolResources lists the pool's sandboxes and data disks separately,
// including replacement sandboxes and disks with no sandbox.
func (d *Driver) PoolResources(ctx context.Context) ([]machine.PoolResource, error) {
	sandboxes, err := d.api.sandboxes(ctx, d.filter(""))
	if err != nil {
		return nil, fmt.Errorf("archil: list sandboxes: %w", err)
	}
	disks, err := d.api.disks(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("archil: list disks: %w", err)
	}

	var out []machine.PoolResource
	for _, sb := range sandboxes {
		name := sb.Labels[labelInstance]
		if sb.Labels[labelPool] != d.pool || sb.ID == "" || sb.Status == "deleted" || machine.ValidateName(name) != nil {
			continue
		}
		out = append(out, machine.PoolResource{Kind: machine.ResourceSandbox, ID: sb.ID,
			Name: name, ProviderName: sb.Name, Status: sb.Status})
	}
	for _, disk := range disks {
		if name := d.nameOfDisk(disk.Name); name != "" && disk.ID != "" {
			out = append(out, machine.PoolResource{Kind: machine.ResourceDisk, ID: disk.ID,
				Name: name, ProviderName: disk.Name})
		}
	}
	return out, nil
}
