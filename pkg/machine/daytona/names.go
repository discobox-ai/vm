package daytona

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A VM is the live sandbox its labels name: its pool's and its own. Daytona
// keeps a sandbox's labels but not its name unique, so two sandboxes may be
// labeled for one VM (a second create racing the first): the oldest is the
// VM (vms), as on archil. Its sandbox is named dvm-<pool>--<name>, for a
// person reading Daytona's dashboard. Nothing else is kept: Daytona holds
// every fact the driver reports.

const (
	namePrefix = "dvm-"
	// maxSandboxName keeps a sandbox's name a DNS label. Daytona took a
	// 70-character name (Dec 5, 2026) and documents no limit.
	maxSandboxName = 63
)

// A sandbox the driver makes carries labels naming its pool, its VM, and
// the VM it was copied from, and whether its ingress URL was asked off,
// which Daytona's preview URL has no setting for (edge.go).
const (
	labelPool     = "ai.discobox.vm.pool"
	labelInstance = "ai.discobox.vm.instance"
	labelFrom     = "ai.discobox.vm.from"
	labelIngress  = "ai.discobox.vm.ingress"
	// labelCommit is where a commit's fork is in its publication (Commit):
	// absent while a candidate, then publishing, and published or yielded.
	labelCommit = "ai.discobox.vm.commit"
)

// prefix starts the name of each of the pool's sandboxes.
func (d *Driver) prefix() string { return machine.ResourcePrefix(namePrefix, d.pool) }

// sandboxName is the sandbox of a VM.
func (d *Driver) sandboxName(name string) string { return d.prefix() + name }

// checkName refuses a VM name whose sandbox's name would be longer than a
// DNS label.
func (d *Driver) checkName(name string) error {
	if n := len(d.sandboxName(name)); n > maxSandboxName {
		return fmt.Errorf("daytona: VM name %q is too long for pool %s: its sandbox's name would be %d characters, at most %d", name, d.pool, n, maxSandboxName)
	}
	return nil
}

// labels are the labels of the sandbox of a VM spec makes.
func (d *Driver) labels(spec machine.InstanceSpec) map[string]string {
	labels := map[string]string{labelPool: d.pool, labelInstance: spec.Name}
	if spec.From != nil {
		labels[labelFrom] = spec.From.Name
	}
	if spec.URLs.Ingress.Mode == machine.URLOff {
		labels[labelIngress] = "off"
	}
	return labels
}

// poolLabels find the pool's sandboxes; with a name, that VM's.
func (d *Driver) poolLabels(name string) map[string]string {
	labels := map[string]string{labelPool: d.pool}
	if name != "" {
		labels[labelInstance] = name
	}
	return labels
}

// vms picks the sandbox that is each VM of the pool from sandboxes Daytona
// listed: of the live ones labeled for it, the oldest, by creation, then
// ID. A commit's fork that yielded is never the VM: it is about to be
// removed.
func (d *Driver) vms(all []sandbox) map[string]sandbox {
	vms := map[string]sandbox{}
	for _, sb := range all {
		name := sb.Labels[labelInstance]
		if !live(sb) || sb.Labels[labelPool] != d.pool || machine.ValidateName(name) != nil || sb.Labels[labelCommit] == phaseYielded {
			continue
		}
		if cur, ok := vms[name]; !ok || older(sb, cur) {
			vms[name] = sb
		}
	}
	return vms
}

// older reports whether a was made before b, or with b and an ID before it.
func older(a, b sandbox) bool {
	if c := a.Created.Compare(b.Created); c != 0 {
		return c < 0
	}
	return a.ID < b.ID
}

// baseImageName is the name of the project image a base is pulled into:
// one per reference, so every pool of the project shares it, and a second
// pull of the reference is Daytona's replay of the first.
func baseImageName(ref string) string {
	sum := sha256.Sum256([]byte(ref))
	return namePrefix + "base-" + hex.EncodeToString(sum[:])[:20]
}
