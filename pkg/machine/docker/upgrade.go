package docker

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/discobox-ai/vm/pkg/machine"
)

// An upgrade (ADR 26-11-03-782) gives a VM a new container, of a committed
// VM's image or of one readied from the base, that mounts the VM's same
// directories and carries its labels. The new container is made under
// upgradeName, then the old one is removed, then the new one is renamed
// into place. Whatever step it stops at, the VM is found under its name: by
// its old container until that is removed, then by the new one, which Boot
// refuses until an Upgrade again with the same from renames it, and which
// Destroy removes with the VM's directories.

const (
	// upgradeSuffix ends the name of an upgrade's new container until it is
	// renamed into place. No VM's name has "--" in it.
	upgradeSuffix = "--upgrade"
	// labelReplaces is the IDs of the containers a VM's container replaced,
	// newest first, so an Instance from before an upgrade still names it.
	labelReplaces = "ai.discobox.vm.replaces"
	// labelReplacedImage is the image the container an upgrade replaced
	// ran, removed once nothing needs it, by whichever Upgrade finishes it.
	labelReplacedImage = "ai.discobox.vm.replaced-image"
)

// upgradeName is the name of an upgrade's new container.
func upgradeName(pool, name string) string { return containerName(pool, name) + upgradeSuffix }

// upgrading reports whether c is an upgrade's new container, not yet
// renamed into place.
func upgrading(c containerInfo) bool { return strings.HasSuffix(c.Name, upgradeSuffix) }

// replaces reports whether c replaced the container id in an upgrade.
func replaces(c containerInfo, id string) bool {
	return id != "" && slices.Contains(strings.Split(c.Config.Labels[labelReplaces], ","), id)
}

// vmContainers is the containers of the VM inst names, its own first and an
// upgrade's new one after: none where neither is inst's, by its ID or as
// one an upgrade replaced.
func (d *Driver) vmContainers(ctx context.Context, inst machine.Instance) ([]containerInfo, error) {
	var out []containerInfo
	for _, ref := range []string{containerName(d.pool, inst.Name), upgradeName(d.pool, inst.Name)} {
		c, err := d.api.inspectContainer(ctx, ref)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if d.managed(c.Config.Labels) && c.Config.Labels[labelInstance] == inst.Name {
			out = append(out, c)
		}
	}
	for _, c := range out {
		if c.ID == inst.ID || replaces(c, inst.ID) {
			return out, nil
		}
	}
	return nil, nil
}

// resolve is the container a VM runs as: its own, or, while an upgrade is
// caught between its containers, the new one. The daemon's not-found error
// is where it has none.
func (d *Driver) resolve(ctx context.Context, inst machine.Instance) (containerInfo, error) {
	if machine.ValidateName(inst.Name) != nil {
		return containerInfo{}, errNoContainer
	}
	cs, err := d.vmContainers(ctx, inst)
	if err != nil {
		return containerInfo{}, err
	}
	if len(cs) == 0 {
		return containerInfo{}, errNoContainer
	}
	return cs[0], nil
}

// whole is the container a VM runs as, refused while an upgrade of it is
// caught between its containers: from the moment the upgrade's new
// container is made, whether or not the old one is gone yet, until it is
// renamed into place. Nothing runs or commits the old container under an
// upgrade that would remove it.
func (d *Driver) whole(ctx context.Context, inst machine.Instance) (containerInfo, error) {
	if machine.ValidateName(inst.Name) != nil {
		return containerInfo{}, errNoContainer
	}
	cs, err := d.vmContainers(ctx, inst)
	if err != nil {
		return containerInfo{}, err
	}
	if len(cs) == 0 {
		return containerInfo{}, errNoContainer
	}
	if slices.ContainsFunc(cs, upgrading) {
		return containerInfo{}, fmt.Errorf("docker: an upgrade of %s is unfinished; export its workspace using the previous release", inst.Name)
	}
	if err := requireRoot(cs[0]); err != nil {
		return containerInfo{}, err
	}
	return cs[0], nil
}

var errNoContainer = &apiError{Status: 404, Message: "no such container"}

// Upgrade refuses to replace the workspace root.
func (*Driver) Upgrade(context.Context, machine.Instance, *machine.Instance) (machine.Instance, error) {
	return machine.Instance{}, fmt.Errorf("docker: replacing the root would discard the workspace; rebuild it in place: %w", machine.ErrUnsupported)
}

// These legacy labels and mount destinations identify VMs that need migration.
const (
	labelData       = "ai.discobox.vm.data"
	labelCache      = "ai.discobox.vm.cache"
	labelCacheBytes = "ai.discobox.vm.cache-bytes"
	labelGeneration = "ai.discobox.vm.generation"
)

func requireRoot(c containerInfo) error {
	legacy := upgrading(c) || c.Config.Labels[labelData] != "" || c.Config.Labels[labelCache] != ""
	for _, m := range c.Mounts {
		legacy = legacy || m.Destination == "/.discobox/data" || m.Destination == "/.discobox/cache"
	}
	if legacy {
		return fmt.Errorf("docker: VM %s has legacy storage; export its workspace and migrate to a root-backed VM: %w", c.Name, machine.ErrUnsupported)
	}
	return nil
}
