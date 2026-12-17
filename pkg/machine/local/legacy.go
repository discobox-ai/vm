package local

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/discobox-ai/vm/pkg/machine"
)

// upgradeTarget reads an old unfinished upgrade, including its source
// dependency. New records never write one.
type upgradeTarget struct {
	FromID string `json:"fromID,omitempty"`
}

func (d *Driver) whole(rec instanceRecord) error {
	if rec.Interrupted {
		return fmt.Errorf("instance %s is an install that was interrupted, and no VM; remove it and install again", rec.Name)
	}
	return d.requireRoot(rec)
}

// Upgrade refuses to replace the root that holds the VM's workspace.
func (d *Driver) Upgrade(ctx context.Context, inst machine.Instance, from *machine.Instance) (machine.Instance, error) {
	if err := d.authorizeInstance(ctx, inst); err != nil {
		return machine.Instance{}, err
	}
	// Without Commit, an upgrade from a committed VM is refused before
	// the VM is looked up, as Commit and a copy are (Capabilities.Commit).
	if from != nil && !d.hv.Capabilities().Commit {
		return machine.Instance{}, fmt.Errorf("%s cannot upgrade a VM from a committed one: %w", d.Name(), machine.ErrUnsupported)
	}
	rec, err := d.readPool(inst.ID)
	if err == nil {
		err = d.whole(rec)
	}
	if err != nil {
		return machine.Instance{}, err
	}
	return machine.Instance{}, fmt.Errorf("%s: replacing the root would discard the workspace; rebuild it in place: %w", d.Name(), machine.ErrUnsupported)
}

func (d *Driver) requireRoot(rec instanceRecord) error {
	if (len(rec.LegacyData) > 0 && string(rec.LegacyData) != "null") ||
		(len(rec.LegacyCache) > 0 && string(rec.LegacyCache) != "null") || rec.Upgrading != nil {
		return fmt.Errorf("instance %s has legacy storage; export its workspace and migrate to a root-backed VM: %w", rec.Name, machine.ErrUnsupported)
	}
	dir := d.instanceDir(rec.ID)
	for _, name := range []string{"machine.next", "machine.old", "next.ready"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return fmt.Errorf("instance %s has unfinished legacy root replacement files; export its workspace before migrating it: %w", rec.Name, machine.ErrUnsupported)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
