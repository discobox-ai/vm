package boat

import (
	"context"
	"fmt"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// maxAllow is the most entries Boat takes in a policy's allow list
// (NetworkPolicyRequest.allow, maxItems 100).
const maxAllow = 100

// fenceLimit bounds a wait for a running sandbox's host to enforce a policy
// Boat has saved: live, a change read enforced within about a second (Dec
// 9, 2026).
var fenceLimit = 2 * time.Minute

// policyOf is the policy that holds a fence: nil for none, deny for an
// empty Allow, and allow with its entries for any other. Boat takes the
// entries Egress.Allow does (hosts, wildcards, public addresses and
// ranges), and refuses a private address (400 invalid_network_policy).
func policyOf(e *machine.Egress) *networkPolicy {
	switch {
	case e == nil:
		return nil
	case len(e.Allow) == 0:
		return &networkPolicy{Mode: netDeny}
	default:
		return &networkPolicy{Mode: netAllow, Allow: e.Allow}
	}
}

// unfenced is the policy of a sandbox that holds no fence: its
// environment's, which is open where the account sets none. A fork is sent
// it where it must not keep its source's fence.
var unfenced = &networkPolicy{Mode: netEnvironment}

// egressOf is the fence a policy Boat reports holds: nil for open, an empty
// Allow for deny, and the entries Boat keeps for allow.
func egressOf(n sandboxNetwork) *machine.Egress {
	switch n.Mode {
	case netDeny:
		return &machine.Egress{}
	case netAllow:
		return &machine.Egress{Allow: n.Allow}
	default:
		return nil
	}
}

// checkFence refuses a fence Boat would refuse for its size, before
// anything is made.
func checkFence(e *machine.Egress) error {
	if e != nil && len(e.Allow) > maxAllow {
		return fmt.Errorf("boat: a fence of %d entries; Boat's policy takes up to %d: %w", len(e.Allow), maxAllow, machine.ErrUnsupported)
	}
	return nil
}

// enforced waits until a running sandbox's host enforces the policy Boat
// has for it, so a guest is never reached unfenced: Boat saves a policy at
// once and its host applies it after.
func (d *Driver) enforced(ctx context.Context, id string) (sandboxNetwork, error) {
	ctx, cancel := context.WithTimeout(ctx, fenceLimit)
	defer cancel()
	for {
		n, err := d.api.network(ctx, id)
		if err == nil && n.Status != netPending {
			return n, nil
		}
		select {
		case <-ctx.Done():
			if err == nil {
				err = fmt.Errorf("its policy still reads %s", n.Status)
			}
			return n, fmt.Errorf("boat: the fence of sandbox %s was not enforced within %s: %w", id, fenceLimit, err)
		case <-time.After(d.poll):
		}
	}
}

// fenced is inst with the fence its sandbox holds, read from Boat where the
// driver holds fences. Without them it holds none it could report.
func (d *Driver) fenced(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	if !d.fences {
		return inst, nil
	}
	n, err := d.api.network(ctx, inst.ID)
	if err != nil {
		return inst, fmt.Errorf("boat: the fence of %s: %w", inst.Name, err)
	}
	inst.Egress = egressOf(n)
	return inst, nil
}

// SetEgress replaces the fence of a VM's sandbox in place, running or
// stopped, and returns the fence Boat reports. A running VM's is enforced
// before it returns; a stopped one's is applied before its next start, as
// Boat does, and Start waits for it. Without Config.NetworkControls it is
// ErrUnsupported.
func (d *Driver) SetEgress(ctx context.Context, inst machine.Instance, egress machine.Egress) (machine.Egress, error) {
	if !d.fences {
		return machine.Egress{}, fmt.Errorf("boat: a fence needs networkControls: %w", machine.ErrUnsupported)
	}
	if !d.Capabilities().Fences(&egress) {
		return machine.Egress{}, fmt.Errorf("boat: a fence of %+v: %w", egress, machine.ErrUnsupported)
	}
	if err := checkFence(&egress); err != nil {
		return machine.Egress{}, err
	}
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Egress{}, err
	}
	n, err := d.api.setNetwork(ctx, sb.ID, *policyOf(&egress))
	if err != nil {
		return machine.Egress{}, fmt.Errorf("boat: fence %s: %w", inst.Name, err)
	}
	if up(sb.State) {
		if n, err = d.enforced(ctx, sb.ID); err != nil {
			return machine.Egress{}, err
		}
	}
	got := egressOf(n)
	if got == nil {
		return machine.Egress{}, fmt.Errorf("boat: fence %s: Boat reports its policy %s", inst.Name, n.Mode)
	}
	return *got, nil
}
