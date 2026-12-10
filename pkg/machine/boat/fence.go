package boat

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"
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
// it only where its source holds a fence it must not keep: writing a
// policy needs network.write and Boat's plan, so none is written where
// none is needed.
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

// fenceOf is the fence a sandbox holds as its own: none where it follows
// its environment's policy, whatever that is, since a VM's fence is its
// spec's (InstanceSpec.Egress), never its environment's.
func fenceOf(n sandboxNetwork) *machine.Egress {
	if !n.own() {
		return nil
	}
	return egressOf(n)
}

// knownMode is a mode Boat reports (SandboxNetwork.mode). Any other is
// refused, never read as unfenced.
func knownMode(m string) bool { return m == netOpen || m == netDeny || m == netAllow }

// canonical is a fence's entries as Boat keeps them, to compare what was
// asked with what Boat reports: hosts lowercase without a final dot,
// addresses and ranges in their canonical form, sorted, each once.
func canonical(entries []string) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		e = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(e)), ".")
		if a, err := netip.ParseAddr(e); err == nil {
			e = a.String()
		} else if p, err := netip.ParsePrefix(e); err == nil {
			if p.IsSingleIP() {
				e = p.Addr().String()
			} else {
				e = p.Masked().String()
			}
		}
		out = append(out, e)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// holds is whether the policy Boat reports is the fence asked. No fence
// (nil) is the provider's default, whatever the sandbox's environment
// applies, or an open policy of the sandbox's own (set on Boat to lift an
// environment's from one VM), which limits nothing. A fence is the
// sandbox's own policy: deny for an empty fence, allow with the same
// entries for any other.
func holds(n sandboxNetwork, want *machine.Egress) bool {
	if want == nil {
		return !n.own() || n.Mode == netOpen
	}
	if !n.own() {
		return false
	}
	if len(want.Allow) == 0 {
		return n.Mode == netDeny
	}
	return n.Mode == netAllow && slices.Equal(canonical(n.Allow), canonical(want.Allow))
}

// enforced waits until a running sandbox's host enforces the fence want,
// so a guest is never reached unfenced: Boat saves a policy at once and
// its host applies it after. It fails closed: a policy other than want is
// refused at once, and only Boat's enforced counts for a fence, and its
// none for no fence; any other status is waited out, then refused.
func (d *Driver) enforced(ctx context.Context, id string, want *machine.Egress) (sandboxNetwork, error) {
	ctx, cancel := context.WithTimeout(ctx, fenceLimit)
	defer cancel()
	for {
		n, err := d.api.network(ctx, id)
		if err == nil && !knownMode(n.Mode) {
			return n, fmt.Errorf("boat: sandbox %s holds a policy of mode %q, which the driver doesn't know", id, n.Mode)
		}
		if err == nil && !holds(n, want) {
			return n, fmt.Errorf("boat: sandbox %s holds the policy %s %v (%s), not the fence asked", id, n.Mode, n.Allow, n.Source)
		}
		// A policy that limits anything counts once enforced; an open one,
		// which Boat has nothing to enforce for, reads none.
		ready := netEnforced
		if n.Mode == netOpen {
			ready = netNone
		}
		if err == nil && n.Status == ready {
			return n, nil
		}
		select {
		case <-ctx.Done():
			if err == nil {
				err = fmt.Errorf("its policy reads %q", n.Status)
			}
			return n, fmt.Errorf("boat: the fence of sandbox %s was not enforced within %s: %w", id, fenceLimit, err)
		case <-time.After(d.poll):
		}
	}
}

// enforcedAsSaved waits until a sandbox just started enforces the policy
// Boat has saved for it, whatever it is: one saved while it was stopped
// is applied as it starts.
func (d *Driver) enforcedAsSaved(ctx context.Context, id string) error {
	n, err := d.api.network(ctx, id)
	if err != nil {
		return fmt.Errorf("boat: the fence of sandbox %s: %w", id, err)
	}
	_, err = d.enforced(ctx, id, fenceOf(n))
	return err
}

// fenced is inst with the fence its sandbox holds, as Boat reports it. It
// is read with networkControls off too: a fence set before still holds,
// since Boat keeps enforcing it, and a VM must not read unfenced while it
// is fenced, nor fenced while it is not.
func (d *Driver) fenced(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	n, err := d.api.network(ctx, inst.ID)
	if err == nil && !knownMode(n.Mode) {
		err = fmt.Errorf("a policy of mode %q, which the driver doesn't know", n.Mode)
	}
	if err != nil {
		return inst, fmt.Errorf("boat: the fence of %s: %w", inst.Name, err)
	}
	inst.Egress = fenceOf(n)
	return inst, nil
}

// SetEgress replaces the fence of a VM's sandbox in place, running or
// stopped, and returns the fence Boat reports, once it is the one asked. A
// running VM's is enforced before it returns, and one starting is let
// start first; a stopped one's is applied before its next start, as Boat
// does, and Start waits for it. inst must be this pool's VM as it is now:
// another pool's, or one whose sandbox has since changed, is ErrNotFound,
// so a stale handle never fences another sandbox. Without
// Config.NetworkControls it is ErrUnsupported.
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
	if inst.Pool != d.pool || machine.ValidateName(inst.Name) != nil {
		return machine.Egress{}, fmt.Errorf("boat: VM %s: %w", inst.Name, machine.ErrNotFound)
	}
	sb, err := d.sandboxOf(ctx, inst)
	if err == nil {
		sb, err = d.settled(ctx, sb)
	}
	switch {
	case err != nil:
		return machine.Egress{}, err
	case sb.ID != inst.ID:
		return machine.Egress{}, fmt.Errorf("boat: VM %s is no longer sandbox %s: %w", inst.Name, inst.ID, machine.ErrNotFound)
	}
	n, err := d.api.setNetwork(ctx, sb.ID, *policyOf(&egress))
	if err != nil {
		return machine.Egress{}, fmt.Errorf("boat: fence %s: %w", inst.Name, err)
	}
	if up(sb.State) {
		n, err = d.enforced(ctx, sb.ID, &egress)
	} else if !holds(n, &egress) {
		err = fmt.Errorf("boat: fence %s: Boat saved the policy %s %v, not the fence asked", inst.Name, n.Mode, n.Allow)
	}
	if err != nil {
		return machine.Egress{}, err
	}
	return *egressOf(n), nil
}
