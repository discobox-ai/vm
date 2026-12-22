package archil

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// What the driver holds at Archil's edge, outside the guest (ADR
// 26-11-17-311): the fence to one VM (ADR 26-12-17-180 §5), whether the VM's
// ingress URL is off, and the port tokens that alone reach its service.

// resolvers are the resolvers an Archil guest's resolv.conf names. An
// allow-list leaves port 53 open to them, so a fence denies both, and Deny
// wins over Allow. Archil connects the guest to its target by the name in the
// TLS handshake, so the guest needs no resolver to reach it.
var resolvers = []string{"8.8.8.8", "1.1.1.1"}

// ingressOff is the mark, in a sandbox's network policy, of a VM whose
// ingress URL is asked off: a sandbox has no labels, and the driver keeps
// nothing of its own. It is a denied address in TEST-NET-1 (RFC 5737), which
// nothing routes to, so denying it changes no traffic (seen 2026-11-18: an
// unfenced VM with it resolved names and reached example.com over HTTP and
// over HTTPS with the site's own certificate, as one without it did); and an
// address, not a name, since a domain rule has Archil terminate the guest's
// TLS on 443.
const ingressOff = "192.0.2.86"

// tokenHeader carries a port token.
const tokenHeader = "X-Archil-Token" //nolint:gosec // G101: a header's name, not a credential

// tokenLife is how long a port token Service mints lasts. A holder renews
// well before it ends, by asking Service again.
const tokenLife = 24 * time.Hour

// lookupLife is how long the token minted only to learn a hostname lasts
// (hostname), should its revoke fail.
const lookupLife = time.Minute

// policy is the network policy that fences a sandbox to host, its target's port
// hostname: that name alone, and no resolver. With host "", a target that is
// gone, it allows nothing.
func policy(host string) *egressPolicy {
	p := &egressPolicy{Egress: &egressRules{Default: "deny", Deny: slices.Clone(resolvers)}}
	if host != "" {
		p.Egress.Allow = []any{host}
	}
	return p
}

// rules is a policy's egress as an error names it.
func (p *egressPolicy) rules() egressRules {
	if p == nil || p.Egress == nil {
		return egressRules{Default: "allow"}
	}
	return *p.Egress
}

// denies reports whether a policy denies egress by default: some fence, the
// driver's or not.
func denies(p egressPolicy) bool { return p.Egress != nil && p.Egress.Default == "deny" }

// fencedHost is the host a policy fences its sandbox to, "" for none, and
// whether it is exactly what policy writes, but for the ingressOff mark. One
// that allows more, a wildcard, or a range, or that leaves a resolver open, is
// not.
func fencedHost(p egressPolicy) (host string, ok bool) {
	if !denies(p) || len(p.Egress.Allow) > 1 {
		return "", false
	}
	deny := slices.DeleteFunc(slices.Clone(p.Egress.Deny), func(d string) bool { return d == ingressOff })
	slices.Sort(deny)
	if !slices.Equal(deny, slices.Sorted(slices.Values(resolvers))) {
		return "", false
	}
	if len(p.Egress.Allow) == 0 {
		return "", true
	}
	host, ok = p.Egress.Allow[0].(string)
	if rule, isRule := p.Egress.Allow[0].(map[string]any); isRule && len(rule) == 1 {
		host, ok = rule["target"].(string)
	}
	if !ok || host == "" || strings.ContainsAny(host, "*/") {
		return "", false
	}
	return host, true
}

// egressOf is the fence of a sandbox labeled labels whose policy is p: nil
// where p denies nothing by default, and the target its labels name where p is
// exactly the fence the driver writes. Any other fence, such as an older
// release's allowlist, which has no label, names nothing and is never read as
// open (ADR 26-12-17-180 §7).
func egressOf(labels map[string]string, p egressPolicy) *machine.EgressTo {
	if !denies(p) {
		return nil
	}
	if _, ok := fencedHost(p); !ok || labels[labelEgress] == "" || labels[labelEgressPool] == "" {
		return &machine.EgressTo{}
	}
	return &machine.EgressTo{Pool: labels[labelEgressPool], Instance: labels[labelEgress]}
}

// ingressOf reports whether a policy leaves the VM's ingress URL on: it
// does not carry the ingressOff mark.
func ingressOf(p egressPolicy) bool {
	return p.Egress == nil || !slices.Contains(p.Egress.Deny, ingressOff)
}

// wantPolicy is the policy a sandbox whose policy is had should hold: the
// fence given (policy), or, with none, had with any fence a fork carried removed
// and the provider's default kept; marked ingressOff when ingress is off.
func wantPolicy(had egressPolicy, fence *egressPolicy, off bool) egressPolicy {
	var p egressPolicy
	switch {
	case fence != nil:
		rules := *fence.Egress
		rules.Deny = slices.Clone(rules.Deny)
		p.Egress = &rules
	case !denies(had) && had.Egress != nil:
		rules := *had.Egress
		rules.Deny = slices.DeleteFunc(slices.Clone(rules.Deny), func(d string) bool { return d == ingressOff })
		p.Egress = &rules
	}
	if off {
		if p.Egress == nil {
			p.Egress = &egressRules{Default: "allow"}
		}
		p.Egress.Deny = append(p.Egress.Deny, ingressOff)
	}
	if r := p.Egress; r != nil && r.Default == "allow" && len(r.Allow) == 0 && len(r.Deny) == 0 {
		// Allowing all and denying nothing is no policy.
		p.Egress = nil
	}
	return p
}

// samePolicy compares two policies as JSON would, nil and empty lists alike.
func samePolicy(a, b egressPolicy) bool {
	if a.Egress == nil || b.Egress == nil {
		return a.Egress == nil && b.Egress == nil
	}
	return a.Egress.Default == b.Egress.Default && slices.Equal(a.Egress.Deny, b.Egress.Deny) &&
		slices.EqualFunc(a.Egress.Allow, b.Egress.Allow, reflect.DeepEqual)
}

// errNotFenced is a sandbox that does not hold the fence it is to have: a
// policy written reads back as another, or one that had no fence refused the
// write (refence).
var errNotFenced = errors.New("the sandbox does not hold its fence")

// setNetwork gives a running sandbox the policy of a fence (policy), or of none
// with nil, and of its ingress, where it holds another (a fork holds its
// source's), and reads it back holding both and nothing else, or fails with
// errNotFenced. It returns the policy read back.
func (d *Driver) setNetwork(ctx context.Context, id string, fence *egressPolicy, off bool) (egressPolicy, error) {
	had, err := d.api.network(ctx, id)
	if err != nil {
		return had, err
	}
	if want := wantPolicy(had, fence, off); !samePolicy(had, want) {
		if err := d.api.setNetwork(ctx, id, want); err != nil {
			return had, err
		}
	}
	got, err := d.api.network(ctx, id)
	if err != nil {
		return got, err
	}
	held := !denies(got)
	if fence != nil {
		want, _ := fencedHost(*fence)
		host, ok := fencedHost(got)
		held = ok && host == want
	}
	if !held || ingressOf(got) == off {
		return got, fmt.Errorf("%w: asked for %+v with ingress off %t, and it holds %+v", errNotFenced, fence.rules(), off, got.rules())
	}
	return got, nil
}

// target is the VM a fence names, of any pool of the account, which the
// driver's key reaches, and its port hostname: machine.ErrNotFound where there
// is none.
func (d *Driver) target(ctx context.Context, to machine.EgressTo) (host string, err error) {
	pool := *d
	pool.pool = to.Pool
	sb, err := pool.sandboxOf(ctx, machine.Instance{Name: to.Instance})
	if isNotFound(err) {
		return "", fmt.Errorf("archil: the VM to reach, %s: %w", to, machine.ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("archil: the VM to reach, %s: %w", to, err)
	}
	if host, err = d.hostname(ctx, sb.ID); err != nil {
		return "", fmt.Errorf("archil: the VM to reach, %s: %w", to, err)
	}
	return host, nil
}

// hostname is the hostname of a sandbox's service port, which lasts as long as
// the sandbox. Archil gives it only with a port token, so one is minted, never
// used, and revoked at once. One whose revoke fails expires in lookupLife.
func (d *Driver) hostname(ctx context.Context, id string) (string, error) {
	t, err := d.api.mintToken(ctx, id, guest.ServicePort, lookupLife)
	if err != nil {
		return "", fmt.Errorf("mint a port token: %w", err)
	}
	_ = d.api.revokeToken(context.WithoutCancel(ctx), id, t.ID)
	if t.Hostname == "" {
		return "", errors.New("a port token came with no hostname")
	}
	return t.Hostname, nil
}

// fenceOf is the fence a sandbox's labels ask for, to its target's hostname
// now: one that allows nothing where the target is gone, and nil for a sandbox
// that names none, which an older release may have fenced and is left as it is.
func (d *Driver) fenceOf(ctx context.Context, sb sandbox) (*egressPolicy, error) {
	to := sb.Labels[labelEgress]
	if to == "" {
		return nil, nil
	}
	host, err := d.target(ctx, machine.EgressTo{Pool: sb.Labels[labelEgressPool], Instance: to})
	if err != nil && !errors.Is(err, machine.ErrNotFound) {
		return nil, err
	}
	return policy(host), nil
}

// refence gives a running sandbox the fence its labels ask for (fenceOf),
// where it holds another: a target made again under its name has a new
// hostname. One left open, since a write failed on a sandbox no fence held, is
// errNotFenced.
func (d *Driver) refence(ctx context.Context, id string, fence *egressPolicy) error {
	p, err := d.api.network(ctx, id)
	if err != nil {
		return err
	}
	want, _ := fencedHost(*fence)
	if had, ok := fencedHost(p); ok && had == want {
		return nil
	}
	_, err = d.setNetwork(ctx, id, fence, !ingressOf(p))
	if err != nil && !denies(p) && !errors.Is(err, errNotFenced) {
		return fmt.Errorf("%w, and its egress is open: %w", errNotFenced, err)
	}
	return err
}

// revokeTokens revokes every port token of a sandbox. A revoke that fails
// fails the call; a token it leaves still expires.
func (d *Driver) revokeTokens(ctx context.Context, id string) error {
	tokens, err := d.api.portTokens(ctx, id)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list port tokens: %w", err)
	}
	for _, t := range tokens {
		if err := d.api.revokeToken(ctx, id, t.ID); err != nil {
			return fmt.Errorf("revoke port token %s: %w", t.ID, err)
		}
	}
	return nil
}

// credentialID is the handle of a port token: its sandbox, which a token is
// revoked through, and its own ID. Neither is secret.
func credentialID(sandbox, token string) string { return sandbox + ":" + token }

// RevokeCredential revokes one port token by its handle, minted on a VM's
// sandbox (Service). It needs no instance, so it works after the VM is
// committed or destroyed. A token or sandbox already gone is not an error; a
// handle that names a sandbox of another pool is refused.
func (d *Driver) RevokeCredential(ctx context.Context, id string) error {
	sbID, token, ok := strings.Cut(id, ":")
	if !ok || sbID == "" || token == "" {
		return fmt.Errorf("archil: %q is not a credential's ID", id)
	}
	sb, err := d.api.sandbox(ctx, sbID)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("archil: revoke credential %s: %w", id, err)
	}
	if sb.Labels[labelPool] != d.pool {
		return fmt.Errorf("archil: credential %s is not one of pool %s's", id, d.pool)
	}
	if err := d.api.revokeToken(ctx, sbID, token); err != nil {
		return fmt.Errorf("archil: revoke credential %s: %w", id, err)
	}
	return nil
}

// Listen is guest.ServicePort on every address of the guest's.
func (*Driver) Listen(context.Context, machine.Instance) (string, error) {
	return fmt.Sprintf("tcp:0.0.0.0:%d", guest.ServicePort), nil
}

// Service mints a port token for guest.ServicePort, which lasts tokenLife,
// and gives the port's hostname, which Archil gives only with a token and
// which lasts across stop and start: the ingress URL, unless asked off, and
// the pool URL either way, which a VM fenced to this one is allowed, and
// which the VM this one is fenced to reaches it back at. The token is the
// credential, never kept and never put in the guest. A request without it is refused before the guest, and does not start a
// stopped one.
func (d *Driver) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	sb, err := d.sandboxOf(ctx, inst)
	if err != nil {
		return machine.Service{}, fmt.Errorf("archil: %s's service: %w", inst.Name, err)
	}
	p, err := d.api.network(ctx, sb.ID)
	if err != nil {
		return machine.Service{}, fmt.Errorf("archil: %s's service: %w", inst.Name, err)
	}
	asked := time.Now()
	t, err := d.api.mintToken(ctx, sb.ID, guest.ServicePort, tokenLife)
	if err != nil {
		return machine.Service{}, fmt.Errorf("archil: %s's service: mint a port token: %w", inst.Name, err)
	}
	if t.Hostname == "" || t.Token == "" {
		_ = d.api.revokeToken(ctx, sb.ID, t.ID)
		return machine.Service{}, fmt.Errorf("archil: %s's service: a port token came with no hostname or no secret", inst.Name)
	}
	expires := t.Expires
	if expires.IsZero() {
		// Archil names no expiry: the one asked for, counted from before
		// it was, so never later than Archil's.
		expires = asked.Add(tokenLife)
	}
	service := machine.Service{
		PoolURL:    "https://" + t.Hostname,
		Credential: &machine.Credential{ID: credentialID(sb.ID, t.ID), Header: tokenHeader, Token: t.Token, Expires: expires},
	}
	if ingressOf(p) {
		service.IngressURL = service.PoolURL
	}
	return service, nil
}
