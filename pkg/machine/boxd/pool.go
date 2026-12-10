package boxd

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
)

// How boxd holds a pool's boundary (ADR 26-12-01-532 §4): a member is
// isolated, on the pool's network alone, fenced to none, with its default
// proxy closed; its host is not isolated, and on the pool's network. boxd
// peers an isolated machine with exactly the non-isolated machines on its
// networks, so a member peers with its host and with nothing else, and no
// other member peers with it.

// poolNetwork is the network of the pool's members and its host.
func (d *Driver) poolNetwork() string { return d.prefix() + "host" }

// hostName is the boxd machine of the pool's host.
func (d *Driver) hostName() string {
	return machine.ResourcePrefix(namePrefix, d.host.Pool) + d.host.Name
}

// hostOf is the pool's host's machine, refused where it is gone, or bare:
// an isolated host peers with no isolated member.
func (d *Driver) hostOf(ctx context.Context, api boxdapi.BoxdApiClient) (*boxdapi.GetVmResponse, error) {
	if d.host == nil {
		return nil, fmt.Errorf("boxd: pool %s has no host: %w", d.pool, machine.ErrUnsupported)
	}
	vm, err := machineNamed(ctx, api, d.hostName())
	switch {
	case err != nil:
		return nil, fmt.Errorf("boxd: pool %s's host %s: %w", d.pool, d.host, err)
	case vm == nil:
		return nil, fmt.Errorf("boxd: pool %s's host %s, machine %s: %w", d.pool, d.host, d.hostName(), machine.ErrNotFound)
	case vm.GetIsolated():
		return nil, fmt.Errorf("boxd: pool %s's host %s is bare, and peers with no member: %w", d.pool, d.host, machine.ErrUnsupported)
	}
	return vm, nil
}

// memberSpec is a member's spec as the driver makes it: bare, on the
// pool's network alone, fenced to none, with no ingress URL and its pool URL
// on. It asks nothing of boxd; the host joins the network (joinHost) once
// the create's refusals are behind it.
func (d *Driver) memberSpec(spec machine.InstanceSpec) (machine.InstanceSpec, error) {
	os := machine.Linux
	if spec.From != nil && spec.From.GuestOS != "" {
		os = spec.From.GuestOS
	}
	if err := spec.CheckMember(d.Capabilities(), os); err != nil {
		return spec, fmt.Errorf("boxd: %w", err)
	}
	spec.Bare = true
	spec.Networks = []string{d.poolNetwork()}
	spec.Egress = &machine.Egress{}
	spec.URLs = machine.URLRequests{
		Ingress: machine.URLRequest{Mode: machine.URLOff, Strict: true},
		Pool:    machine.URLRequest{Mode: machine.URLOn, Strict: true},
	}
	return spec, nil
}

// joinHost puts the pool's host on the pool's network, beside its own
// networks, where it is not on it already, and reads them back: the host
// must be on every network written, or the create fails. boxd's
// SetVmNetworks replaces the set and has no compare-and-set, so a network
// the host's maker sets between this read and this write is lost; the
// host's networks are its maker's and its pool's alone, and its maker
// changes them while no member is being made. A host on boxd's default
// network leaves it, since naming any network opts a machine out of it.
func (d *Driver) joinHost(ctx context.Context, api boxdapi.BoxdApiClient) error {
	host, err := d.hostOf(ctx, api)
	if err != nil {
		return err
	}
	network := d.poolNetwork()
	if slices.Contains(host.GetNetworks(), network) {
		return nil
	}
	want := append(slices.Clone(host.GetNetworks()), network)
	if _, err := api.SetVmNetworks(ctx, &boxdapi.SetVmNetworksRequest{VmId: host.GetVmId(), Networks: want}); err != nil {
		return fmt.Errorf("boxd: put pool %s's host %s on its network %s: %w", d.pool, d.host, network, err)
	}
	got, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: host.GetVmId()})
	if err != nil {
		return fmt.Errorf("boxd: read back pool %s's host %s's networks: %w", d.pool, d.host, err)
	}
	for _, n := range want {
		if !slices.Contains(got.GetNetworks(), n) {
			return fmt.Errorf("boxd: pool %s's host %s is on %q, not on %q as set", d.pool, d.host, got.GetNetworks(), want)
		}
	}
	return nil
}

// RevokeCredential is ErrUnsupported: the driver mints no credential.
func (*Driver) RevokeCredential(context.Context, string) error {
	return fmt.Errorf("boxd: no credential to revoke: %w", machine.ErrUnsupported)
}

// Supervisor is ErrUnsupported: boxd's image boots systemd as its PID 1,
// under no supervisor of boxd's.
func (*Driver) Supervisor(context.Context, machine.Instance) (machine.SupervisorReport, error) {
	return machine.SupervisorReport{}, fmt.Errorf("boxd: no supervisor runs the guest's init: %w", machine.ErrUnsupported)
}

// Reach is the host's pool URL, its name on boxd's internal DNS on the
// pool's network, which the member resolves: no address, no credential,
// and nothing on the path but boxd's network. A VM the boundary does not
// hold, not bare on the pool's network alone and fenced to none (one made
// before the pool had its host), is refused.
func (d *Driver) Reach(ctx context.Context, member machine.Instance) (machine.Reach, error) {
	if d.host == nil {
		return machine.Reach{}, fmt.Errorf("boxd: pool %s has no host: %w", d.pool, machine.ErrUnsupported)
	}
	api, err := d.api.API(ctx)
	if err != nil {
		return machine.Reach{}, err
	}
	vm, err := machineNamed(ctx, api, d.machineName(member.Name))
	switch {
	case err != nil:
		return machine.Reach{}, err
	case vm == nil:
		return machine.Reach{}, fmt.Errorf("boxd: VM %s: %w", member.Name, machine.ErrNotFound)
	case !vm.GetIsolated() || !slices.Equal(vm.GetNetworks(), []string{d.poolNetwork()}) || !slices.Equal(vm.GetEgressAllow(), allowlist(machine.Egress{})):
		// A VM of the pool made before it had a host, or changed since, is
		// not held by the boundary: it is handed no reach. Its closed proxy
		// is not read again here; Create closed it, and a bare machine has
		// no in-VM CLI to open it.
		return machine.Reach{}, fmt.Errorf("boxd: VM %s is not a member the boundary holds (bare on %s alone, fenced to none): it is bare %t on %q, egress %q; make it again: %w",
			member.Name, d.poolNetwork(), vm.GetIsolated(), vm.GetNetworks(), vm.GetEgressAllow(), machine.ErrUnsupported)
	}
	host, err := d.hostOf(ctx, api)
	if err != nil {
		return machine.Reach{}, err
	}
	if !slices.Contains(host.GetNetworks(), d.poolNetwork()) {
		return machine.Reach{}, fmt.Errorf("boxd: pool %s's host %s is not on the pool's network %s", d.pool, d.host, d.poolNetwork())
	}
	port := strconv.FormatUint(uint64(guest.ServicePort), 10)
	return machine.Reach{URL: "http://" + net.JoinHostPort(host.GetName()+".boxd", port)}, nil
}
