package docker

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/discobox-ai/vm/pkg/machine"
)

// An upgrade, which an older release made (ADR 26-11-03-782) and this one
// does not (ADR 26-12-17-654), gave a VM a new container under upgradeName,
// removed the old one, and renamed the new one into place. A VM it left
// behind is still found under its name: by its old container until that was
// removed, then by the new one, which whole refuses and Destroy removes with
// the VM's directories.

const (
	// upgradeSuffix ends the name of an upgrade's new container until it is
	// renamed into place. No VM's name has "--" in it.
	upgradeSuffix = "--upgrade"
	// labelReplaces is the IDs of the containers a VM's container replaced,
	// newest first, so an Instance from before an upgrade still names it.
	labelReplaces = "ai.discobox.vm.replaces"
	// labelReplacedImage is the image the container an upgrade replaced
	// ran, which Destroy removes once nothing needs it.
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
// renamed into place. Nothing runs or commits a VM an upgrade left
// unfinished.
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
