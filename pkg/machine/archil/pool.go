package archil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// How archil holds a pool's boundary (ADR 26-12-01-532 §4): a member is
// fenced to its host's port hostname alone, with DNS closed and its ingress
// URL off, and reaches the host there with a port token minted for it.
// Archil gives a sandbox no path to another but through a port hostname,
// which answers only a token, so nothing else reaches a member, and a
// member reaches no other.

// peekLife is how long the token a member's create mints to learn its
// host's hostname lasts, should its revoke fail.
const peekLife = time.Minute

// hostDriver is the driver of the pool's host's pool, on the same API: the
// one lookup of the host a member's driver makes, read-only.
func (d *Driver) hostDriver() *Driver {
	return &Driver{api: d.api, pool: d.host.Pool, base: d.base, dataDisks: d.dataDisks}
}

// hostOf is the pool's host, refused where it is gone or is not Linux.
func (d *Driver) hostOf(ctx context.Context) (*Driver, machine.Instance, error) {
	if d.host == nil {
		return nil, machine.Instance{}, fmt.Errorf("archil: pool %s has no host: %w", d.pool, machine.ErrUnsupported)
	}
	hd := d.hostDriver()
	host, err := hd.Instance(ctx, d.host.Name)
	if err != nil {
		return nil, host, fmt.Errorf("archil: pool %s's host %s: %w", d.pool, d.host, err)
	}
	if host.GuestOS != machine.Linux {
		return nil, host, fmt.Errorf("archil: pool %s's host %s is %s, not linux: %w", d.pool, d.host, host.GuestOS, machine.ErrUnsupported)
	}
	return hd, host, nil
}

// memberSpec checks a member's create, before anything is asked of
// Archil: of a guest OS the driver holds, naming nothing the driver sets,
// and with no data volume, whose mount Archil would allow hosts of its own
// for. Its ingress URL is off, strictly; its fence, to the host's hostname
// (hostHostname), is set once the create holds its name.
func (d *Driver) memberSpec(spec machine.InstanceSpec) (machine.InstanceSpec, error) {
	os := machine.Linux
	if spec.From != nil && spec.From.GuestOS != "" {
		os = spec.From.GuestOS
	}
	if err := spec.CheckMember(d.Capabilities(), os); err != nil {
		return spec, fmt.Errorf("archil: %w", err)
	}
	if spec.Data != nil {
		// Archil allows its mount hosts to a sandbox with a mount: the
		// member would reach more than its host.
		return spec, fmt.Errorf("archil: a pool's member with a data volume, whose mount Archil allows hosts of its own for: %w", machine.ErrUnsupported)
	}
	spec.URLs.Ingress = machine.URLRequest{Mode: machine.URLOff, Strict: true}
	return spec, nil
}

// hostHostname is the hostname of the host's service port. Archil gives an
// unexposed port's hostname only with a minted token, so one is minted for
// peekLife, its hostname read, and the token revoked at once: a short-lived lookup token that
// is never handed out.
func (d *Driver) hostHostname(ctx context.Context) (string, error) {
	hd, host, err := d.hostOf(ctx)
	if err != nil {
		return "", err
	}
	sb, err := hd.sandboxOf(ctx, host)
	if err != nil {
		return "", fmt.Errorf("archil: pool %s's host %s: %w", d.pool, d.host, err)
	}
	t, err := d.api.mintToken(ctx, sb.ID, guest.ServicePort, peekLife)
	if err != nil {
		return "", fmt.Errorf("archil: pool %s's host %s: mint a port token for its hostname: %w", d.pool, d.host, err)
	}
	if err := d.api.revokeToken(ctx, sb.ID, t.ID); err != nil {
		return "", fmt.Errorf("archil: pool %s's host %s: revoke the port token minted for its hostname: %w", d.pool, d.host, err)
	}
	if t.Hostname == "" {
		return "", fmt.Errorf("archil: pool %s's host %s: a port token came with no hostname", d.pool, d.host)
	}
	return t.Hostname, nil
}

// memberFence is a member's fence: its host's hostname alone, DNS closed.
func memberFence(hostname string) *machine.Egress {
	return &machine.Egress{Allow: []string{hostname}, CloseDNS: true}
}

// checkMemberEgress allows only a rotation to the member's current host
// while the rest of the pool boundary already holds.
func (d *Driver) checkMemberEgress(ctx context.Context, inst machine.Instance, sb sandbox, p egressPolicy, want *machine.Egress) error {
	had := fenceOf(p)
	refused := fmt.Errorf("archil: VM %s: changing a pool fence requires a single host, DNS closed, ingress off, and no data volume: %w", inst.Name, machine.ErrUnsupported)
	if len(want.Allow) != 1 || !want.CloseDNS ||
		had == nil || len(had.Allow) != 1 || !had.CloseDNS || ingressOf(p) || len(sb.Mounts) > 0 || slices.ContainsFunc(p.Egress.Allow, isMountHost) {
		return refused
	}
	disk, err := d.dataDisk(ctx, inst.Name)
	if err != nil {
		return err
	}
	if disk != "" {
		return refused
	}
	hostname, err := d.hostHostname(ctx)
	if err != nil {
		return err
	}
	if !sameFence(want, memberFence(hostname)) {
		return fmt.Errorf("archil: VM %s: a member may only be fenced to its pool host: %w", inst.Name, machine.ErrUnsupported)
	}
	return nil
}

// Reach is the host's service, as Service gives it, for a member: its port
// hostname, with a port token minted for the member, the address the member
// dials for it, since it resolves no name, and Archil's front terminating
// TLS. It reads and changes nothing but the token it mints, which it revokes
// where it fails after the mint. A member whose fence names another
// hostname than its host's now (a host upgraded or made again is a new
// sandbox) is refused until its fence is updated. So
// is a VM whose ingress URL is on, or that has a data volume (one made
// before the pool had its host): the boundary does not hold it.
func (d *Driver) Reach(ctx context.Context, member machine.Instance) (machine.Reach, error) {
	hd, host, err := d.hostOf(ctx)
	if err != nil {
		return machine.Reach{}, err
	}
	sb, err := d.sandboxOf(ctx, member)
	if err != nil {
		if isNotFound(err) {
			err = fmt.Errorf("VM %s: %w", member.Name, machine.ErrNotFound)
		}
		return machine.Reach{}, fmt.Errorf("archil: %w", err)
	}
	p, err := d.api.network(ctx, sb.ID)
	if err != nil {
		return machine.Reach{}, fmt.Errorf("archil: %s's fence: %w", member.Name, err)
	}
	// What the fence is read without: a member's ingress URL is off, and it
	// has no data disk, whose mount Archil allows hosts of its own for.
	disk, err := d.dataDisk(ctx, member.Name)
	if err != nil {
		return machine.Reach{}, err
	}
	if ingressOf(p) || len(sb.Mounts) > 0 || disk != "" {
		return machine.Reach{}, fmt.Errorf("archil: VM %s is not a member the boundary holds (ingress off, no data volume): make it again: %w", member.Name, machine.ErrUnsupported)
	}
	service, revoke, err := hd.service(ctx, host)
	if err != nil {
		return machine.Reach{}, err
	}
	reach, err := d.reach(ctx, member, p, service)
	if err != nil {
		if rerr := revoke(context.WithoutCancel(ctx)); rerr != nil {
			err = errors.Join(err, fmt.Errorf("archil: revoke the port token minted for %s: %w", member.Name, rerr))
		}
		return machine.Reach{}, err
	}
	return reach, nil
}

// reach is a member's reach to its host at service, refused where the
// member's fence, p, names another hostname.
func (d *Driver) reach(ctx context.Context, member machine.Instance, p egressPolicy, service machine.Service) (machine.Reach, error) {
	u, err := url.Parse(service.PoolURL)
	if err != nil {
		return machine.Reach{}, fmt.Errorf("archil: pool %s's host %s's URL: %w", d.pool, d.host, err)
	}
	// The fence names the hostname as Archil gave it, which is the URL's
	// host.
	if !sameFence(fenceOf(p), memberFence(u.Host)) {
		return machine.Reach{}, fmt.Errorf("archil: %s is fenced to %v, not to its host %s's hostname %s: update its fence to reach its host: %w", member.Name, fenceOf(p), d.host, u.Host, machine.ErrUnsupported)
	}
	address, err := d.address(ctx, u.Hostname())
	if err != nil {
		return machine.Reach{}, fmt.Errorf("archil: pool %s's host %s: %w", d.pool, d.host, err)
	}
	return machine.Reach{URL: service.PoolURL, Address: address, Credential: service.Credential, TLSTerminated: true}, nil
}

// address is an IPv4 address of host, as the process's own resolver has it:
// a lookup is no connection to the provider's service, which is all an
// embedder's dialer is given (machine.Config.Dial).
func (d *Driver) address(ctx context.Context, host string) (string, error) {
	addrs, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", host, err)
	}
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			return a, nil
		}
	}
	return "", errors.New("resolve " + host + ": no IPv4 address")
}
