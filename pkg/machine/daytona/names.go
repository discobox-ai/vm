package daytona

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A VM is the live sandbox its labels name: its region's, its pool's, and
// its own. Daytona keeps no sandbox's labels or name unique, so more than
// one sandbox may be labeled for a VM (a second create racing the first, or
// a commit's forks): resolve says which is the VM. Its sandbox is named dvm-<pool>--<name>, for a
// person reading Daytona's dashboard. Nothing else is kept: Daytona holds
// every fact the driver reports.

const (
	namePrefix = "dvm-"
	// maxSandboxName keeps a sandbox's name a DNS label. Daytona took a
	// 70-character name (Dec 5, 2026) and documents no limit.
	maxSandboxName = 63
)

// A sandbox the driver makes carries labels naming its region, as
// configured, its pool, its VM, and the VM it was copied from, and whether its ingress URL was asked off,
// which Daytona's preview URL has no setting for (edge.go).
const (
	labelRegion   = "ai.discobox.vm.region"
	labelPool     = "ai.discobox.vm.pool"
	labelInstance = "ai.discobox.vm.instance"
	labelFrom     = "ai.discobox.vm.from"
	labelIngress  = "ai.discobox.vm.ingress"
	// labelCommit is where a commit's fork is in its publication (Commit):
	// candidate, then publishing, and published, yielded, or abandoned. A
	// VM no commit made has none.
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
	labels := map[string]string{labelRegion: d.region, labelPool: d.pool, labelInstance: spec.Name}
	if spec.From != nil {
		labels[labelFrom] = spec.From.Name
	}
	if spec.URLs.Ingress.Mode == machine.URLOff {
		labels[labelIngress] = "off"
	}
	return labels
}

// poolLabels find the pool's sandboxes in the region; with a name, that
// VM's.
func (d *Driver) poolLabels(name string) map[string]string {
	labels := map[string]string{labelRegion: d.region, labelPool: d.pool}
	if name != "" {
		labels[labelInstance] = name
	}
	return labels
}

// ours is a sandbox labeled as the pool's, in the region.
func (d *Driver) ours(sb sandbox) bool {
	return sb.Labels[labelPool] == d.pool && sb.Labels[labelRegion] == d.region
}

// unlabeled is the VM name of a sandbox of the pool with no labels: a fork
// whose labels were never written, since Daytona takes none with a fork. A
// create sends its labels, so only a fork is one. Its region is not told by
// a label, so every region of the pool finds it.
func (d *Driver) unlabeled(sb sandbox) (string, bool) {
	name, ok := strings.CutPrefix(sb.Name, d.prefix())
	if !ok || !live(sb) || sb.ForkedFrom == "" || sb.Labels[labelPool] != "" || machine.ValidateName(name) != nil {
		return "", false
	}
	return name, true
}

// vms picks the sandbox that is each VM of the pool from sandboxes Daytona
// listed (resolve), leaving out a VM whose commit was interrupted.
func (d *Driver) vms(all []sandbox) map[string]sandbox {
	vms, _ := d.resolve(all)
	return vms
}

// resolve picks the sandbox that is each VM of the pool, of the live ones
// labeled for it. A yielded fork never is, nor a candidate, which a commit
// may still be preparing and may yet remove. A publishing fork, which its
// commit has fully prepared and no longer removes unless the sandbox it
// forked is there, counts once that sandbox is gone. Of what counts, the
// latest generation holds the VM's disk, and the VM is its oldest settled
// sandbox (made, or a published fork). So a published fork a failed
// cleanup left is not the VM once a later commit has published, and of two
// published forks of one sandbox the VM is the one Commit returned, the
// older. A latest generation with nothing settled is a commit cut short
// after it deleted the old sandbox: the VM is in interrupted, with its
// publishing forks, oldest first, and not in vms, as no settled sandbox
// there may be taken for it, an older generation's least of all (Commit
// recovers it).
func (d *Driver) resolve(all []sandbox) (vms map[string]sandbox, interrupted map[string][]sandbox) {
	livePool := map[string]bool{}
	byName := map[string][]sandbox{}
	for _, sb := range all {
		name := sb.Labels[labelInstance]
		if !live(sb) || !d.ours(sb) || machine.ValidateName(name) != nil {
			continue
		}
		livePool[sb.ID] = true
		if sb.Labels[labelCommit] != phaseYielded {
			byName[name] = append(byName[name], sb)
		}
	}
	vms, interrupted = map[string]sandbox{}, map[string][]sandbox{}
	for name, sbs := range byName {
		var counted []sandbox
		top := -1
		for _, sb := range sbs {
			// A publishing or abandoned fork was fully prepared, so it counts
			// once the sandbox it forked is gone: it may be the VM's only
			// disk, published by a recovery.
			phase := sb.Labels[labelCommit]
			prepared := phase == phasePublishing || phase == phaseAbandoned
			if !settled(sb) && (!prepared || livePool[sb.ForkedFrom]) {
				continue
			}
			counted = append(counted, sb)
			top = max(top, generation(sb))
		}
		var vm *sandbox
		var cut []sandbox
		for i, sb := range counted {
			if generation(sb) != top {
				continue
			}
			if !settled(sb) {
				cut = append(cut, sb)
			} else if vm == nil || older(sb, *vm) {
				vm = &counted[i]
			}
		}
		switch {
		case vm != nil:
			vms[name] = *vm
		case len(cut) > 0:
			slices.SortFunc(cut, func(a, b sandbox) int {
				if older(a, b) {
					return -1
				}
				return 1
			})
			interrupted[name] = cut
		}
	}
	return vms, interrupted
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
