package daytona

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// What the driver keeps with Daytona outside the guest (ADR 26-11-17-311):
// the tokens that alone reach the VM's service, and the network policy of a
// VM that an earlier release fenced. The driver fences no VM now (ADR
// 26-12-17-180): Daytona gives sandboxes no path to each other, so a VM has
// no instance to be fenced to.

// open reports whether a policy's rules restrict nothing. Rules that allow
// something without blocking the rest are not ones this driver wrote, so
// they are not taken for open.
func (r *networkRules) open() bool {
	return r == nil || !r.BlockAll && len(r.AllowDomains) == 0 && len(r.AllowCIDRs) == 0
}

// egressOf is how a VM whose policy has these rules is reported: open, or
// fenced to nothing. An earlier release's allowlist is no fence to one
// instance, so it reads as nothing too.
func egressOf(r *networkRules) *machine.EgressTo {
	if r.open() {
		return nil
	}
	return &machine.EgressTo{}
}

// sameRules reports whether two policies' rules restrict the same.
func sameRules(a, b *networkRules) bool {
	if a.open() || b.open() {
		return a.open() && b.open()
	}
	return a.BlockAll == b.BlockAll && slices.Equal(a.AllowDomains, b.AllowDomains) && slices.Equal(a.AllowCIDRs, b.AllowCIDRs)
}

// String is the rules as an error names them.
func (r *networkRules) String() string {
	if r.open() {
		return "open"
	}
	return fmt.Sprintf("block_all %t, allow %v", r.BlockAll, slices.Concat(r.AllowDomains, r.AllowCIDRs))
}

// fenceLimit bounds the wait for Daytona to apply a fence: it read pending
// for a couple of seconds after a change (Dec 5, 2026).
const fenceLimit = 2 * time.Minute

// setFence gives a sandbox the policy of the rules want where it holds
// another, and waits until Daytona says it holds them and nothing else. A
// fork holds its source's policy: a VM made from a committed one is given
// none, and a commit's fork the rules of the VM it commits.
func (d *Driver) setFence(ctx context.Context, id string, want *networkRules) error {
	p, err := d.api.network(ctx, id)
	if err != nil {
		return err
	}
	if !sameRules(p.Desired, want) {
		rules := networkRules{}
		if !want.open() {
			rules = *want
		}
		if err := d.api.setNetwork(ctx, id, p.etag, rules); err != nil {
			return err
		}
	}
	return d.waitFence(ctx, id, want, false)
}

// waitFence waits until the sandbox's policy is applied, and checks it
// holds the rules want. With booted, the caller has the sandbox running and
// the policy must be applied to it: no read of it as stopped stands in.
func (d *Driver) waitFence(ctx context.Context, id string, want *networkRules, booted bool) error {
	ctx, cancel := context.WithTimeout(ctx, fenceLimit)
	defer cancel()
	for {
		p, err := d.api.network(ctx, id)
		if err != nil {
			return err
		}
		// A pending policy's error is a note of what it waits for, not a
		// failure: a sandbox just made, which the API already reads
		// running, has one "waiting for running state (current status
		// booting)" until it is applied (Dec 8, 2026). Only an error
		// status is a policy Daytona failed to apply.
		failed := p.Status == "error"
		switch {
		case failed && (booted || !stopped(ctx, d.api, id)):
			return fmt.Errorf("daytona: the network policy was not applied: %s", p.Error)
		case !booted && (failed || p.Status != "applied" && stopped(ctx, d.api, id)):
			// Daytona applies a policy only to a running sandbox, and to a
			// stopped one at its next start ("waiting for running state
			// (current status stopped)", Dec 5, 2026), which Start waits
			// for (booted). Until then the policy asked for is what it holds.
			if !sameRules(p.Desired, want) {
				return fmt.Errorf("daytona: the network policy is to be %s, and Daytona was asked for %s", want, p.Desired)
			}
			return nil
		case p.applied():
			if !sameRules(p.Applied, want) {
				return fmt.Errorf("daytona: the network policy is to be %s, and Daytona holds %s", want, p.Applied)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("daytona: the network policy is still %q, not applied: %w", p.Status, ctx.Err())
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

// fence is the network rules a sandbox holds now, as asked: Daytona's
// desired rules, which it applies at every start.
func (d *Driver) fence(ctx context.Context, id string) (*networkRules, error) {
	p, err := d.api.network(ctx, id)
	if err != nil {
		return nil, err
	}
	return p.Desired, nil
}

// Listen is guest.ServicePort on every address of the guest's.
func (*Driver) Listen(context.Context, machine.Instance) (string, error) {
	return fmt.Sprintf("tcp:0.0.0.0:%d", guest.ServicePort), nil
}

// urlLife is the longest a service URL lasts. Its token is in the hostname,
// so it is in DNS queries and the TLS SNI in the clear, and Daytona revokes
// no signed URL alone: the life is what bounds both (Daytona allows 7 days).
// A holder renews before it ends, by asking Service again.
const urlLife = time.Hour

// urlSpread is how much under urlLife a service URL may last. Daytona makes
// a signed URL's token from the sandbox, the port, and the second it
// expires, whatever lifetime was asked: two asks that end on one second get
// one token (Dec 24, 2026, vm#416).
const urlSpread = 10 * time.Minute

// nextURLLife is the lifetime to ask for the next URL, a whole number of
// seconds in (urlLife-urlSpread, urlLife]. Each call asks a second more than
// the one before, so calls one after another in one process end on different
// seconds, until the lifetimes come round to the shortest. They can do that
// between any two calls, since the count starts at random (New). Two calls
// with that between them share a second only if they are as far apart in
// time as their lifetimes differ, which calls made back to back are not.
// The random start makes two processes rarely ask for the same second. It counts calls rather
// than keeping the last expiry, which would set this host's clock against the
// second boundaries of Daytona's.
func (d *Driver) nextURLLife() time.Duration {
	n := d.urls.Add(1) % uint64(urlSpread/time.Second)
	return urlLife - urlSpread + time.Duration(n+1)*time.Second
}

// Service gives a signed preview URL of guest.ServicePort, whose token is
// in its hostname, so its credential has no header, as the ingress URL. A VM
// whose ingress URL is asked off has none, and no token is made for it.
// There is no pool URL: Daytona gives sandboxes no path to each other. The
// URL is for that port alone, lasts nextURLLife, is new at each call (as
// nearly as nextURLLife says), never kept and never put in the guest.
func (d *Driver) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Service{}, fmt.Errorf("daytona: %s's service: %w", inst.Name, err)
	}
	if sb.Labels[labelIngress] == "off" {
		return machine.Service{}, nil
	}
	pv, err := d.api.signedPreviewURL(ctx, sb.ID, guest.ServicePort, d.nextURLLife())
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
		IngressURL: strings.TrimRight(pv.URL, "/"),
		Credential: &machine.Credential{Token: pv.Token, Expires: pv.Expires},
	}
	if err := service.Credential.Check(service.IngressURL); err != nil {
		return machine.Service{}, fmt.Errorf("daytona: %s's service: %w", inst.Name, err)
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
