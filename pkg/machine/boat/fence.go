package boat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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

// errMode is a policy of a mode that isn't a knownMode.
var errMode = errors.New("a mode the driver doesn't know")

// lasting is an error of a read of a policy that another read gives too: one
// Boat refuses, but for its request rate, and a mode the driver doesn't know.
func lasting(err error) bool {
	s, _ := statusOf(err)
	return refused(err) && s != http.StatusTooManyRequests || errors.Is(err, errMode)
}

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
// refused at once, and only Boat's enforced counts for a fence; any other
// status is waited out, then refused.
func (d *Driver) enforced(ctx context.Context, id string, want *machine.Egress) (sandboxNetwork, error) {
	return d.awaitPolicy(ctx, id, func(sandboxNetwork) *machine.Egress { return want }, false)
}

// enforcedAsSaved waits until a sandbox just started enforces the policy
// Boat has saved for it, whatever it is: one saved while it was stopped
// is applied as it starts. A SetEgress may replace it during the wait, so
// each read is held to the policy that read has.
func (d *Driver) enforcedAsSaved(ctx context.Context, id string) error {
	_, err := d.awaitPolicy(ctx, id, fenceOf, false)
	return err
}

// awaitPolicy reads the sandbox's policy until it is the fence want gives
// for that read, and is enforced. With savedIsEnough, so is one Boat has
// saved for a sandbox read stopped, which its next start applies. A read
// Boat refuses (a sandbox gone, a key that may not) is an error at once,
// and any other failed read is tried again.
func (d *Driver) awaitPolicy(ctx context.Context, id string, want func(sandboxNetwork) *machine.Egress, savedIsEnough bool) (sandboxNetwork, error) {
	ctx, cancel := context.WithTimeout(ctx, fenceLimit)
	defer cancel()
	for {
		n, err := d.api.network(ctx, id)
		switch {
		case lasting(err):
			return n, fmt.Errorf("boat: the fence of sandbox %s: %w", id, err)
		case err != nil:
		case !knownMode(n.Mode):
			return n, fmt.Errorf("boat: sandbox %s holds a policy of %w: %q", id, errMode, n.Mode)
		case !holds(n, want(n)):
			return n, fmt.Errorf("boat: sandbox %s holds the policy %s %v (%s), not the fence asked", id, n.Mode, n.Allow, n.Source)
		case n.Status == netEnforced || n.Status == netNone && n.Mode == netOpen:
			// An open policy limits nothing, so Boat's none counts for it too.
			return n, nil
		case savedIsEnough:
			sb, serr := d.api.sandbox(ctx, id)
			if refused(serr) {
				return n, fmt.Errorf("boat: the fence of sandbox %s: %w", id, serr)
			}
			if serr == nil && (sb.State == stateArchived || sb.State == stateError) {
				return n, nil
			}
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

// policyReads is how often a read of a policy that Boat fails for a moment is
// made in all.
const policyReads = 3

// policy reads a sandbox's policy, again where Boat could not serve it.
func (d *Driver) policy(ctx context.Context, id string) (n sandboxNetwork, err error) {
	for i := range policyReads {
		if i > 0 {
			select {
			case <-ctx.Done():
				return n, err
			case <-time.After(d.poll):
			}
		}
		if n, err = d.api.network(ctx, id); err == nil || lasting(err) {
			break
		}
	}
	return n, err
}

// fenced is inst with the fence Boat has saved for its sandbox, as daytona
// reports the one it asked for. It is read with networkControls off too: a
// fence set before still holds, since Boat keeps enforcing it. A change is
// saved about a second before the host of a running VM enforces it, and this
// doesn't say which: a caller knows a fence holds by the Create, Start or
// SetEgress that returned without an error, each of which waits for it.
func (d *Driver) fenced(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	n, err := d.policy(ctx, inst.ID)
	if err == nil && !knownMode(n.Mode) {
		err = fmt.Errorf("a policy of %w: %q", errMode, n.Mode)
	}
	if err != nil {
		return inst, fmt.Errorf("boat: the fence of %s: %w", inst.Name, err)
	}
	inst.Egress = fenceOf(n)
	return inst, nil
}

// SetEgress replaces the fence of a VM's sandbox in place, running or
// stopped, and returns the fence Boat reports, once it is the one asked. A
// running VM's is enforced before it returns, and one starting or stopping
// is let finish first; a stopped one's, or one's that stops meanwhile, is applied
// before its next start, as Boat does, and Start waits for it. inst must be this pool's VM as it is now:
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
		sb, err = d.steady(ctx, sb)
	}
	switch {
	case isNotFound(err):
		return machine.Egress{}, fmt.Errorf("boat: fence %s: its sandbox went: %w: %w", inst.Name, machine.ErrNotFound, err)
	case err != nil:
		return machine.Egress{}, err
	case sb.ID != inst.ID:
		return machine.Egress{}, fmt.Errorf("boat: VM %s is no longer sandbox %s: %w", inst.Name, inst.ID, machine.ErrNotFound)
	}
	// The VM may start, stop, or be committed while this runs: the wait goes
	// by its state then, and a commit that deletes its sandbox leaves a VM
	// of another ID, as a stale handle's.
	var n sandboxNetwork
	_, err = d.putFence(ctx, sb, egress)
	if err == nil {
		err = d.fenceForks(ctx, sb, egress)
	}
	if err == nil {
		n, err = d.awaitPolicy(ctx, sb.ID, func(sandboxNetwork) *machine.Egress { return &egress }, true)
	}
	switch {
	case isNotFound(err):
		return machine.Egress{}, fmt.Errorf("boat: fence %s: sandbox %s went meanwhile: %w: %w", inst.Name, sb.ID, machine.ErrNotFound, err)
	case err != nil:
		return machine.Egress{}, fmt.Errorf("boat: fence %s: %w", inst.Name, err)
	}
	return *egressOf(n), nil
}

// putFence saves the fence on sandbox sb once it is neither starting nor
// stopping, again where it began to since it was read (409), and where Boat
// could not take it for a moment, as a repeat changes nothing. failed is
// whether Boat refused it for a sandbox read failed, which may take none.
func (d *Driver) putFence(ctx context.Context, sb sandbox, egress machine.Egress) (failed bool, err error) {
	deadline := time.Now().Add(fenceLimit)
	for {
		now, err := d.steady(ctx, sb)
		dead := now.State == stateError || now.State == stateCancelled
		if err != nil && !dead {
			return false, err
		}
		_, err = d.api.setNetwork(ctx, sb.ID, *policyOf(&egress))
		switch {
		case err == nil:
			return false, nil
		case dead && lasting(err) && !isNotFound(err):
			return true, err
		case lasting(err) && !isConflict(err) || time.Now().After(deadline):
			return false, err
		}
		select {
		case <-ctx.Done():
			return false, err
		case <-time.After(d.poll):
		}
		next, err := d.api.sandbox(ctx, sb.ID)
		switch {
		case err == nil:
			sb = next
		case lasting(err):
			return false, err
		}
	}
}

// fenceForks saves the fence on every fork a commit made of the VM vm
// (labelForkOf), whose own was just written: a commit's fork becomes the VM once the old
// sandbox goes, and keeps the fence it was forked with. A commit deletes the
// old sandbox only once its fork is listed and both are read to hold the same
// fence (heirsFence), so one whose fork this misses is refused.
func (d *Driver) fenceForks(ctx context.Context, vm sandbox, egress machine.Egress) error {
	name := vm.Labels[labelInstance]
	all, err := d.listed(ctx, d.poolLabels(name))
	if err != nil {
		return err
	}
	for _, sb := range all {
		if sb.ID == vm.ID || sb.Labels[labelPool] != d.pool || sb.Labels[labelInstance] != name || sb.Labels[labelForkOf] != vm.ID {
			continue
		}
		// One deleted since the listing can't become the VM, and a commit
		// never leaves a failed one the VM (heirsFence).
		if failed, err := d.putFence(ctx, sb, egress); err != nil && !failed && !isNotFound(err) {
			return fmt.Errorf("its fence is set, but not on sandbox %s, which a commit made: %w", sb.ID, err)
		}
	}
	return nil
}
