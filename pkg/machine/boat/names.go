package boat

import (
	"fmt"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A VM is the live sandbox its labels name: its pool's and its own. Boat
// documents no unique sandbox name, so two sandboxes may be labeled for one
// VM (a second create racing the first): the oldest is the VM (vms), as on
// archil. A fresh VM's sandbox is named dvm-<pool>--<name>, for a person
// reading Boat's dashboard; a fork takes no name (Boat names it), so a VM
// copied from a committed VM is known by its labels alone.
// Nothing else is kept: Boat holds every fact the driver reports.

const (
	namePrefix = "dvm-"
	// maxSandboxName is Boat's longest sandbox name (CreateSandboxRequest's
	// name, maxLength 120).
	maxSandboxName = 120
)

// A sandbox the driver makes carries labels naming its pool, its VM, and
// the committed VM it was copied from, if any, whether its ingress URL was
// asked off, and the call that made it: a token of that create or fork
// alone, by which a sandbox whose answer was lost is found (Driver.made).
const (
	labelPool     = "ai.discobox.vm.pool"
	labelInstance = "ai.discobox.vm.instance"
	labelFrom     = "ai.discobox.vm.from"
	labelMadeBy   = "ai.discobox.vm.made-by"
	labelIngress  = "ai.discobox.vm.ingress"
)

// labels are the labels of the sandbox of a VM spec makes: all from spec,
// so a copy takes its ingress from its own spec, never its source's.
func (d *Driver) labels(spec machine.InstanceSpec) map[string]string {
	labels := d.poolLabels(spec.Name)
	if spec.From != nil {
		labels[labelFrom] = spec.From.Name
	}
	if spec.URLs.Ingress.Mode == machine.URLOff {
		labels[labelIngress] = "off"
	}
	return labels
}

// prefix starts the name of each of the pool's sandboxes.
func (d *Driver) prefix() string { return machine.ResourcePrefix(namePrefix, d.pool) }

// sandboxName is the sandbox of a VM.
func (d *Driver) sandboxName(name string) string { return d.prefix() + name }

// checkName refuses a VM name whose sandbox's name would be longer than
// Boat takes.
func (d *Driver) checkName(name string) error {
	if n := len(d.sandboxName(name)); n > maxSandboxName {
		return fmt.Errorf("boat: VM name %q is too long for pool %s: its sandbox's name would be %d characters, at most %d", name, d.pool, n, maxSandboxName)
	}
	return nil
}

// poolLabels find the pool's sandboxes; with a name, that VM's.
func (d *Driver) poolLabels(name string) map[string]string {
	labels := map[string]string{labelPool: d.pool}
	if name != "" {
		labels[labelInstance] = name
	}
	return labels
}

// vms picks the sandbox that is each VM of the pool: of the live sandboxes
// labeled for a name, the oldest, by when Boat made it and then by ID, so
// every reader picks the same one.
func (d *Driver) vms(all []sandbox) map[string]sandbox {
	vms := map[string]sandbox{}
	for _, sb := range all {
		name := sb.Labels[labelInstance]
		if !live(sb) || sb.Labels[labelPool] != d.pool || machine.ValidateName(name) != nil {
			continue
		}
		if vm, ok := vms[name]; !ok || older(sb, vm) {
			vms[name] = sb
		}
	}
	return vms
}

// older is whether a was made before b; of two made at once, the lower ID.
func older(a, b sandbox) bool {
	if c := a.created().Compare(b.created()); c != 0 {
		return c < 0
	}
	return a.ID < b.ID
}
