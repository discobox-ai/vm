package boxd

import (
	"context"
	"fmt"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
)

// PoolResources lists the pool's machines and snapshots separately, even if
// a commit is in progress or a machine is being destroyed. Use IssuedKeys
// for the pool's account-level keys.
func (d *Driver) PoolResources(ctx context.Context) ([]machine.PoolResource, error) {
	api, err := d.api.API(ctx)
	if err != nil {
		return nil, err
	}
	vms, err := api.ListVms(ctx, &boxdapi.ListVmsRequest{})
	if err != nil {
		return nil, fmt.Errorf("boxd: list machines: %w", err)
	}
	snaps, err := d.snapshots(ctx, api)
	if err != nil {
		return nil, err
	}

	var out []machine.PoolResource
	for _, vm := range vms.GetVms() {
		if name, ok := d.instanceName(vm.GetName()); ok && vm.GetVmId() != "" {
			out = append(out, machine.PoolResource{Kind: machine.ResourceMachine, ID: vm.GetVmId(),
				Name: name, ProviderName: vm.GetName(), Status: vm.GetStatus()})
		}
	}
	for _, snap := range snaps {
		if name, ok := d.instanceName(snap.GetName()); ok && snap.GetSnapshotId() != "" {
			out = append(out, machine.PoolResource{Kind: machine.ResourceSnapshot, ID: snap.GetSnapshotId(),
				Name: name, ProviderName: snap.GetName(), Status: snap.GetStatus()})
		}
	}
	return out, nil
}
