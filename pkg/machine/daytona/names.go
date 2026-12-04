package daytona

import "github.com/discobox-ai/vm/pkg/machine"

// A VM is the sandbox labeled with its pool and its name, which the driver
// names dvm-<pool>--<name> when it makes it, so a second create of the name
// is refused. Nothing else is kept: Daytona holds every fact the driver
// reports.

const (
	namePrefix = "dvm-"
	// labelPool and labelInstance are a VM's sandbox's labels, as archil's
	// are.
	labelPool     = "ai.discobox.vm.pool"
	labelInstance = "ai.discobox.vm.instance"
	// labelFrom names the committed VM a VM was created from
	// (Instance.From).
	labelFrom = "ai.discobox.vm.from"
	// maxSandboxName keeps a sandbox's name a DNS label. Daytona's documents
	// give no limit; this is an assumption until one is seen.
	maxSandboxName = 63
)

// sandboxName is the sandbox of a VM.
func (d *Driver) sandboxName(name string) string {
	return machine.ResourcePrefix(namePrefix, d.pool) + name
}

// labels are a VM's sandbox's labels.
func (d *Driver) labels(name string) map[string]string {
	return map[string]string{labelPool: d.pool, labelInstance: name}
}

// poolLabels find the pool's sandboxes.
func (d *Driver) poolLabels() map[string]string { return map[string]string{labelPool: d.pool} }

// ours reports whether sb is the pool's VM of name.
func (d *Driver) ours(sb sandbox, name string) bool {
	return name != "" && machine.ValidateName(name) == nil &&
		sb.Labels[labelPool] == d.pool && sb.Labels[labelInstance] == name
}
