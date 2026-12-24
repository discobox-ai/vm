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

// urlLife is how long a service URL lasts. Its token is in the hostname,
// so it is in DNS queries and the TLS SNI in the clear, and Daytona revokes
// no signed URL alone: the life is what bounds both (Daytona allows 7 days).
// A holder renews before it ends, by asking Service again.
const urlLife = time.Hour

const (
	// urlFloor is the least a URL lasts: one that would share its token
	// with another is asked for a little shorter, never under this.
	urlFloor = 50 * time.Minute
	// urlTries is how many times signURL asks before it gives up.
	urlTries = 20
	// urlLag is how far behind its own time an answer still on its way may
	// be.
	urlLag = 10 * time.Minute
)

// urlSecond is the second a signed URL of a sandbox's guest.ServicePort
// expires, which with the sandbox and the port makes its token.
type urlSecond struct {
	sandbox string
	expires int64
}

// signURL signs a URL of guest.ServicePort that ends on a second no URL this
// driver has given for the sandbox ends on, so no two of them share a token:
// Daytona makes the token from the sandbox, the port, and the second the URL
// expires (Dec 24, 2026, vm#416). It asks for urlLife. Where the expiry
// Daytona answers, on its clock, is one already given, it asks again at once
// for as much less as reaches the nearest free second below, down to
// urlFloor. Daytona's clock goes on between asks, so an answer can end past
// the second asked for, by as long as a request takes; the next ask takes
// that off too, or a slow one would land on a taken second every time.
// Two drivers, in one process or two, don't know each other's
// seconds: asks of theirs that end on one second get one token.
func (d *Driver) signURL(ctx context.Context, sandbox string) (signedPreview, error) {
	life := urlLife
	var aimed urlSecond
	defer func() { d.unaim(aimed) }()
	for range urlTries {
		pv, err := d.api.signedPreviewURL(ctx, sandbox, guest.ServicePort, life)
		if err != nil || pv.Expires.IsZero() || d.claim(sandbox, pv.Expires) {
			return pv, err
		}
		var over int64
		if aimed.expires != 0 {
			over = max(0, pv.Expires.Unix()-aimed.expires)
		}
		d.unaim(aimed)
		aimed = d.aim(sandbox, pv.Expires)
		life -= time.Duration(pv.Expires.Unix()-aimed.expires+over) * time.Second
		if life < urlFloor {
			break
		}
	}
	return signedPreview{}, fmt.Errorf("daytona: too many preview URLs are being asked for this VM to give one with a token of its own: %w", machine.ErrUnavailable)
}

// aim is the nearest second below taken that no URL of the sandbox ends on
// and no other call is asking for, kept as this call's until unaim, so calls
// made at once ask for different ones.
func (d *Driver) aim(sandbox string, taken time.Time) urlSecond {
	d.mu.Lock()
	defer d.mu.Unlock()
	key := urlSecond{sandbox, taken.Unix() - 1}
	for {
		_, given := d.given[key]
		_, aimed := d.aimed[key]
		if !given && !aimed {
			break
		}
		key.expires--
	}
	if d.aimed == nil {
		d.aimed = map[urlSecond]struct{}{}
	}
	d.aimed[key] = struct{}{}
	return key
}

// unaim lets go of a second aim gave.
func (d *Driver) unaim(key urlSecond) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.aimed, key)
}

// claim records that a URL of the sandbox ends at expires, and reports false
// where one already given does. Only the seconds are kept, never a token or a
// URL, and only those a later answer can still end on: an answer ends at
// least urlFloor after Daytona's now, which only goes on, so none ends
// urlLife-urlFloor before the latest expiry seen, but for one signed before
// it and still on its way (urlLag).
func (d *Driver) claim(sandbox string, expires time.Time) bool {
	key := urlSecond{sandbox, expires.Unix()}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.given[key]; ok {
		return false
	}
	if d.given == nil {
		d.given = map[urlSecond]struct{}{}
	}
	d.given[key] = struct{}{}
	d.latest = max(d.latest, key.expires)
	for old := range d.given {
		if old.expires < d.latest-int64((urlLife-urlFloor+urlLag)/time.Second) {
			delete(d.given, old)
		}
	}
	return true
}

// Service gives a signed preview URL of guest.ServicePort, whose token is
// in its hostname, so its credential has no header, as the ingress URL. A VM
// whose ingress URL is asked off has none, and no token is made for it.
// There is no pool URL: Daytona gives sandboxes no path to each other. The
// URL is for that port alone, lasts urlLife (a little less where signURL
// must), is new at each call of this driver, never kept and never put in the
// guest.
func (d *Driver) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Service{}, fmt.Errorf("daytona: %s's service: %w", inst.Name, err)
	}
	if sb.Labels[labelIngress] == "off" {
		return machine.Service{}, nil
	}
	pv, err := d.signURL(ctx, sb.ID)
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
