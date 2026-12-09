package local

import (
	"context"
	"fmt"

	"github.com/discobox-ai/vm/pkg/machine"
)

// upgradeTarget reads an old unfinished upgrade, including its source
// dependency. New records never write one.
type upgradeTarget struct {
	FromID string `json:"fromID,omitempty"`
}

func (rec instanceRecord) whole() error {
	if rec.Interrupted {
		return fmt.Errorf("instance %s is an install that was interrupted, and no VM; remove it and install again", rec.Name)
	}
	return rec.requireRoot()
}

// Upgrade refuses to replace the root that holds the VM's workspace.
func (d *Driver) Upgrade(ctx context.Context, inst machine.Instance, _ *machine.Instance) (machine.Instance, error) {
	if err := d.authorizeInstance(ctx, inst); err != nil {
		return machine.Instance{}, err
	}
	rec, err := d.readPool(inst.ID)
	if err == nil {
		err = rec.whole()
	}
	if err != nil {
		return machine.Instance{}, err
	}
	return machine.Instance{}, fmt.Errorf("%s: replacing the root would discard the workspace; rebuild it in place: %w", d.Name(), machine.ErrUnsupported)
}

func (rec instanceRecord) requireRoot() error {
	if (len(rec.LegacyData) > 0 && string(rec.LegacyData) != "null") ||
		(len(rec.LegacyCache) > 0 && string(rec.LegacyCache) != "null") || rec.Upgrading != nil {
		return fmt.Errorf("instance %s has legacy storage; export its workspace and migrate to a root-backed VM: %w", rec.Name, machine.ErrUnsupported)
	}
	return nil
}
