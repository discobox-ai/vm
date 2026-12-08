package daytona

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"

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
	// candidate, then publishing, and published or yielded. A VM no commit
	// made has none.
	labelCommit = "ai.discobox.vm.commit"
	// labelGeneration counts the commits a VM's disk has been through: a
	// commit's fork is one past the sandbox it forked, a VM made has none
	// (0).
	labelGeneration = "ai.discobox.vm.generation"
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
// listed, of the live ones labeled for it: a settled one (made, or a
// commit's published fork) before one a commit has yet to settle, then
// the latest generation, then the oldest, by creation, then ID. So a
// commit's candidate is not the VM while the sandbox it forked stands, a
// published fork a failed cleanup left is not once a later commit has
// published, and of two published forks of one sandbox the VM is the one
// Commit returned, the older. A yielded fork is never the VM.
func (d *Driver) vms(all []sandbox) map[string]sandbox {
	vms := map[string]sandbox{}
	for _, sb := range all {
		name := sb.Labels[labelInstance]
		if !live(sb) || sb.Labels[labelPool] != d.pool || machine.ValidateName(name) != nil || sb.Labels[labelCommit] == phaseYielded {
			continue
		}
		if cur, ok := vms[name]; !ok || ahead(sb, cur) {
			vms[name] = sb
		}
	}
	return vms
}

// settled is a sandbox that is a VM in its own right: one made, or a
// commit's fork once published.
func settled(sb sandbox) bool {
	phase := sb.Labels[labelCommit]
	return phase == "" || phase == phasePublished
}

// generation is the sandbox's labelGeneration, 0 for none or one not read.
func generation(sb sandbox) int {
	n, err := strconv.Atoi(sb.Labels[labelGeneration])
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// ahead reports whether a is the VM before b, as vms picks.
func ahead(a, b sandbox) bool {
	if sa, sb := settled(a), settled(b); sa != sb {
		return sa
	}
	if ga, gb := generation(a), generation(b); ga != gb {
		return ga > gb
	}
	return older(a, b)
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
