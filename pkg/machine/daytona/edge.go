package daytona

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// What the driver holds at Daytona's edge, outside the guest (ADR
// 26-11-17-311): the fence, Daytona's network policy, which the guest's
// root cannot loosen, and the tokens that alone reach the VM's service.

// maxAllow is the most hosts and ranges Daytona's policy takes.
const maxAllow = 128

// rulesOf is the network policy of an egress fence; nil is none. Daytona
// keeps names and ranges apart: a hostname or wildcard is an allowed
// domain, and an IPv4 address or range an allowed CIDR. Allowed CIDRs need
// a policy that blocks the rest, which every fence is.
func rulesOf(e *machine.Egress) *networkRules {
	if e == nil {
		return nil
	}
	r := &networkRules{BlockAll: true}
	for _, a := range e.Allow {
		if isAddress(a) {
			r.AllowCIDRs = append(r.AllowCIDRs, a)
		} else {
			r.AllowDomains = append(r.AllowDomains, strings.ToLower(strings.TrimSuffix(a, ".")))
		}
	}
	return r
}

// isAddress reports whether an allowed host is an IPv4 address or range.
func isAddress(a string) bool {
	if p, err := netip.ParsePrefix(a); err == nil {
		return p.Addr().Is4()
	}
	ip, err := netip.ParseAddr(a)
	return err == nil && ip.Is4()
}

// checkFence refuses a fence Daytona's policy can't hold: an IPv6 address
// or range (allow_cidrs is IPv4 alone), more than maxAllow entries, or a
// range with host bits set, which Daytona refuses.
func checkFence(e *machine.Egress) error {
	if e == nil {
		return nil
	}
	if len(e.Allow) > maxAllow {
		return fmt.Errorf("daytona: a fence of %d hosts: Daytona's policy takes at most %d: %w", len(e.Allow), maxAllow, machine.ErrUnsupported)
	}
	for _, a := range e.Allow {
		if p, err := netip.ParsePrefix(a); err == nil {
			if !p.Addr().Is4() {
				return fmt.Errorf("daytona: a fence that allows %s: Daytona's policy allows IPv4 ranges alone: %w", a, machine.ErrUnsupported)
			}
			if p.Masked() != p {
				return fmt.Errorf("daytona: a fence that allows %s: a range has no host bits set (%s)", a, p.Masked())
			}
		} else if ip, err := netip.ParseAddr(a); err == nil && !ip.Is4() {
			return fmt.Errorf("daytona: a fence that allows %s: Daytona's policy allows IPv4 addresses alone: %w", a, machine.ErrUnsupported)
		}
	}
	return nil
}

// fenceOf is the fence a policy's rules hold: nil where they block nothing.
// Its hosts are the allowed domains and then the allowed ranges, since
// Daytona keeps them apart: a fence that mixed them reads back grouped.
func fenceOf(r *networkRules) *machine.Egress {
	if r == nil || !r.BlockAll {
		return nil
	}
	e := &machine.Egress{}
	e.Allow = append(e.Allow, r.AllowDomains...)
	e.Allow = append(e.Allow, r.AllowCIDRs...)
	return e
}

// sameRules reports whether two policies' rules hold the same fence.
func sameRules(a, b *networkRules) bool {
	fa, fb := fenceOf(a), fenceOf(b)
	if fa == nil || fb == nil {
		return fa == nil && fb == nil
	}
	return slices.Equal(fa.Allow, fb.Allow)
}

// fenceLimit bounds the wait for Daytona to apply a fence: it read pending
// for a couple of seconds after a change (Dec 5, 2026).
const fenceLimit = 2 * time.Minute

// setFence gives a sandbox the policy of a fence where it holds another (a
// fork holds its source's), and waits until Daytona says it is applied
// and holds it: the fence as asked, and nothing else. It returns the
// fence held.
func (d *Driver) setFence(ctx context.Context, id string, fence *machine.Egress) (*machine.Egress, error) {
	p, err := d.api.network(ctx, id)
	if err != nil {
		return nil, err
	}
	want := rulesOf(fence)
	if !sameRules(p.Desired, want) {
		rules := networkRules{}
		if want != nil {
			rules = *want
		}
		if err := d.api.setNetwork(ctx, id, p.etag, rules); err != nil {
			return nil, err
		}
	}
	return d.waitFence(ctx, id, fence, false)
}

// waitFence waits until the sandbox's policy is applied, and checks it
// holds fence. With booted, the caller has the sandbox running and the
// fence must be applied to it: no read of it as stopped stands in.
func (d *Driver) waitFence(ctx context.Context, id string, fence *machine.Egress, booted bool) (*machine.Egress, error) {
	ctx, cancel := context.WithTimeout(ctx, fenceLimit)
	defer cancel()
	for {
		p, err := d.api.network(ctx, id)
		if err != nil {
			return nil, err
		}
		// A pending policy's error is a note of what it waits for, not a
		// failure: a sandbox just made, which the API already reads
		// running, has one "waiting for running state (current status
		// booting)" until it is applied (Dec 8, 2026). Only an error
		// status is a policy Daytona failed to apply.
		failed := p.Status == "error"
		switch {
		case failed && (booted || !stopped(ctx, d.api, id)):
			return nil, fmt.Errorf("daytona: the fence was not applied: %s", p.Error)
		case !booted && (failed || p.Status != "applied" && stopped(ctx, d.api, id)):
			// Daytona applies a policy only to a running sandbox, and to a
			// stopped one at its next start ("waiting for running state
			// (current status stopped)", Dec 5, 2026), which Start waits
			// for (booted). Until then the policy asked for is what it holds.
			got := fenceOf(p.Desired)
			if !sameRules(p.Desired, rulesOf(fence)) {
				return got, fmt.Errorf("daytona: fenced to %v, and Daytona was asked for %v", fence, got)
			}
			return got, nil
		case p.applied():
			got := fenceOf(p.Applied)
			if !sameRules(p.Applied, rulesOf(fence)) {
				return got, fmt.Errorf("daytona: fenced to %v, and Daytona holds %v", fence, got)
			}
			return got, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("daytona: the fence is still %q, not applied: %w", p.Status, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}

// stopped reports whether the sandbox is stopped, as Daytona has it now.
func stopped(ctx context.Context, a *api, id string) bool {
	sb, err := a.sandbox(ctx, id)
	return err == nil && sb.Status == statusStopped
}

// applied reports whether the policy Daytona holds is the one asked for:
// its status says so, or it asks for no rules and holds none.
func (p networkPolicy) applied() bool {
	if p.Status == "applied" {
		// An applied revision before the desired one is the policy the
		// sandbox held, not the one asked for.
		return p.AppliedRevision == nil || *p.AppliedRevision >= p.DesiredRevision
	}
	return p.Desired == nil && p.Applied == nil && p.DesiredRevision == 0
}

// fence is the fence a sandbox holds now, as asked: Daytona's desired
// rules, which it applies at every start.
func (d *Driver) fence(ctx context.Context, id string) (*machine.Egress, error) {
	p, err := d.api.network(ctx, id)
	if err != nil {
		return nil, err
	}
	return fenceOf(p.Desired), nil
}

// Listen is guest.ServicePort on every address of the guest's.
func (*Driver) Listen(context.Context, machine.Instance) (string, error) {
	return fmt.Sprintf("tcp:0.0.0.0:%d", guest.ServicePort), nil
}

// urlLife is how long a service URL lasts. Its token is in the hostname,
// so it is in DNS queries and the TLS SNI in the clear, and Daytona revokes
// no signed URL alone: the life is what bounds both (Daytona allows 7 days).
// A holder renews before it ends, by asking Service again.
const urlLife = time.Hour

// Reach is ErrUnsupported: the driver holds no pool's boundary
// (Capabilities.Members), so no pool of it has a host (ADR 26-12-01-532 §4).
func (*Driver) Reach(context.Context, machine.Instance) (machine.Reach, error) {
	return machine.Reach{}, fmt.Errorf("daytona: a pool with a host: %w", machine.ErrUnsupported)
}

// Service gives a signed preview URL of guest.ServicePort, whose token is
// in its hostname, so its credential has no header: the ingress URL, unless
// asked off, and the pool URL either way, since Daytona gives sandboxes no
// path to each other. The URL is for that port alone, lasts urlLife, is new
// at each call, never kept and never put in the guest.
func (d *Driver) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Service{}, fmt.Errorf("daytona: %s's service: %w", inst.Name, err)
	}
	pv, err := d.api.signedPreviewURL(ctx, sb.ID, guest.ServicePort, urlLife)
	if err != nil {
		return machine.Service{}, fmt.Errorf("daytona: %s's service: %w", inst.Name, err)
	}
	// No error names the URL or the token: both are the secret.
	if u, err := url.Parse(pv.URL); err != nil || u.Scheme != "https" || u.Host == "" {
		return machine.Service{}, fmt.Errorf("daytona: %s's service: Daytona gave a preview URL that is no https URL", inst.Name)
	}
	if pv.Expires.IsZero() {
		return machine.Service{}, fmt.Errorf("daytona: %s's service: a preview URL came with no expiry", inst.Name)
	}
	service := machine.Service{
		PoolURL:    strings.TrimRight(pv.URL, "/"),
		Credential: &machine.Credential{Token: pv.Token, Expires: pv.Expires},
	}
	if err := service.Credential.Check(service.PoolURL); err != nil {
		return machine.Service{}, fmt.Errorf("daytona: %s's service: %w", inst.Name, err)
	}
	if sb.Labels[labelIngress] != "off" {
		service.IngressURL = service.PoolURL
	}
	return service, nil
}

// RevokeCredential is ErrUnsupported: Daytona revokes a sandbox's signed
// URLs all together, never one, so Service's credentials carry no ID and
// only expire (ADR 26-12-08-286). A commit and a destroy still leave none
// honored: a URL names its sandbox, which goes.
func (d *Driver) RevokeCredential(context.Context, string) error {
	return fmt.Errorf("daytona: Daytona revokes no single signed URL, so a credential only expires: %w", machine.ErrUnsupported)
}

// Supervisor is ErrUnsupported. Daytona's toolbox runs the guest's
// systemd as a process of its own (systemdProcess), whose logs it keeps,
// but the driver does not report them yet (vm#297).
func (*Driver) Supervisor(context.Context, machine.Instance) (machine.SupervisorReport, error) {
	return machine.SupervisorReport{}, fmt.Errorf("daytona: the guest's init is not reported: %w", machine.ErrUnsupported)
}

// SetEgress replaces a running VM's fence in place (ADR 26-12-08-374): its
// network policy is written (PUT .../network-policy, by its revision), and
// the fence Daytona reports applied is returned once it is the one asked
// for. The policy is the whole of a sandbox's network settings Daytona
// keeps, so nothing else changes, and the sandbox, its disk and its power
// are as they were. An empty Allow blocks all egress. A fence Daytona can't
// hold (close-dns, IPv6, too many hosts) is ErrUnsupported.
//
// The VM must be running: Daytona applies a policy to a stopped sandbox
// only at its next start, so a read-back then would be the policy asked
// for, not one applied. A paused VM is ErrPaused, a stopped one
// ErrNotRunning, and the policy is left as it was. The VM is resolved as
// every call resolves it (sandboxOf), so a stale ID, of a fork that is no
// longer the VM, is ErrNotFound, and a VM whose commit was interrupted
// reports ErrCommitInterrupted.
func (d *Driver) SetEgress(ctx context.Context, inst machine.Instance, egress machine.Egress) (machine.Egress, error) {
	if !d.Capabilities().Fences(&egress) {
		return machine.Egress{}, fmt.Errorf("daytona: fence VM %s: %w", inst.Name, machine.ErrUnsupported)
	}
	if err := checkFence(&egress); err != nil {
		return machine.Egress{}, err
	}
	if inst.Pool != d.pool || machine.ValidateName(inst.Name) != nil {
		return machine.Egress{}, fmt.Errorf("daytona: VM %s: %w", inst.Name, machine.ErrNotFound)
	}
	sb, err := d.sandboxOf(ctx, inst)
	if err == nil {
		// One read as starting just after a start is running.
		sb, err = d.settled(ctx, sb)
	}
	switch {
	case err != nil:
		return machine.Egress{}, err
	case sb.ID != inst.ID:
		return machine.Egress{}, fmt.Errorf("daytona: VM %s is no longer sandbox %s: %w", inst.Name, inst.ID, machine.ErrNotFound)
	case sb.Status == statusPaused || sb.Status == statusPausing:
		return machine.Egress{}, fmt.Errorf("daytona: VM %s: %w", inst.Name, machine.ErrPaused)
	case sb.Status != statusRunning:
		return machine.Egress{}, fmt.Errorf("daytona: VM %s: %w", inst.Name, machine.ErrNotRunning)
	}
	want := rulesOf(&egress)
	p, err := d.api.network(ctx, sb.ID)
	if err != nil {
		return machine.Egress{}, fmt.Errorf("daytona: fence VM %s: %w", inst.Name, err)
	}
	// The policy is written unless Daytona already holds it: asked for and
	// not failed, as a policy an earlier write failed to apply is written
	// again.
	if !sameRules(p.Desired, want) || p.Status == "error" {
		if err := d.api.setNetwork(ctx, sb.ID, p.etag, *want); err != nil {
			return machine.Egress{}, fmt.Errorf("daytona: fence VM %s: %w", inst.Name, err)
		}
	}
	got, err := d.awaitApplied(ctx, sb.ID, want)
	if err != nil {
		return machine.Egress{}, fmt.Errorf("daytona: fence VM %s: %w", inst.Name, err)
	}
	return *got, nil
}

// awaitApplied waits until Daytona reports the sandbox's desired revision
// applied, and returns the applied rules once they are the ones asked for.
// An applied status for an earlier revision, or with none, is still
// pending. Unlike waitFence it never takes the policy asked for as what
// holds: a sandbox that stops first is ErrNotRunning, and paused ErrPaused.
func (d *Driver) awaitApplied(ctx context.Context, id string, want *networkRules) (*machine.Egress, error) {
	ctx, cancel := context.WithTimeout(ctx, fenceLimit)
	defer cancel()
	for {
		sb, err := d.api.sandbox(ctx, id)
		if err != nil {
			return nil, err
		}
		switch {
		case sb.runs():
		case sb.Status == statusPaused || sb.Status == statusPausing:
			return nil, fmt.Errorf("the sandbox paused before Daytona applied the fence: %w", machine.ErrPaused)
		default:
			return nil, fmt.Errorf("the sandbox is %s, and Daytona applied no fence: %w", sb.Status, machine.ErrNotRunning)
		}
		p, err := d.api.network(ctx, id)
		if err != nil {
			return nil, err
		}
		switch {
		case !sameRules(p.Desired, want):
			return nil, fmt.Errorf("another write asked Daytona for %v", fenceOf(p.Desired))
		case p.Status == "error":
			return nil, fmt.Errorf("the fence was not applied: %s", p.Error)
		case p.Status == "applied" && p.AppliedRevision != nil && *p.AppliedRevision >= p.DesiredRevision:
			got := fenceOf(p.Applied)
			if got == nil || !sameRules(p.Applied, want) {
				return nil, fmt.Errorf("the fence applied at revision %d is %v, and Daytona was asked for %v", *p.AppliedRevision, got, fenceOf(want))
			}
			return got, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("the fence is still %q at revision %d, not applied: %w", p.Status, p.DesiredRevision, ctx.Err())
		case <-time.After(d.poll):
		}
	}
}
