package boxd

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
)

// A VM fenced to another (ADR 26-12-17-180 §5) is an isolated machine whose
// egress allowlist is ["none"], alone with its target on a network the driver
// names for that target (targetNetwork). boxd has an isolated machine peer
// with exactly the machines on its networks that are not isolated, so it
// reaches its target and no other machine fenced to it. Everything that says
// so is boxd's to keep, so the fence is read back from the machine itself.

// nothingAllowed is boxd's allowlist of no host. An empty one is
// unrestricted.
var nothingAllowed = []string{"none"}

// targetNetwork is the network of the machines fenced to target, and of the
// target: the name of the target's own machine. A network is a tag its
// machines carry, so there is none to make or remove. A fenced machine's goes
// with it, and the target keeps its own, where only machines fenced to it
// ever are.
func targetNetwork(target machine.EgressTo) string {
	return machine.ResourcePrefix(namePrefix, target.Pool) + target.Instance
}

// networkTarget is the target a network is named for, or false for a network
// that is not one targetNetwork names.
func networkTarget(network string) (machine.EgressTo, bool) {
	rest, ok := strings.CutPrefix(network, namePrefix)
	if !ok {
		return machine.EgressTo{}, false
	}
	pool, name, ok := strings.Cut(rest, "--")
	if !ok || machine.ValidatePool(pool) != nil || machine.ValidateName(name) != nil {
		return machine.EgressTo{}, false
	}
	return machine.EgressTo{Pool: pool, Instance: name}, true
}

// egressOf is a machine's fence: its target where it is exactly what the
// driver makes, and one that names nothing for any other allowlist, such as
// one an older release wrote, which is never read as open (ADR 26-12-17-180
// §7).
//
// A machine with no allowlist reaches every host, whatever networks it is on,
// so it is read as open: a target is one. The exception is a machine whose
// create was cut short (unfenced), which must not pass for one that was asked
// to be open.
func egressOf(vm *boxdapi.GetVmResponse) *machine.EgressTo {
	if len(vm.GetEgressAllow()) == 0 {
		if unfenced(vm) {
			return &machine.EgressTo{}
		}
		return nil
	}
	if vm.GetIsolated() && slices.Equal(vm.GetEgressAllow(), nothingAllowed) && len(vm.GetNetworks()) == 1 {
		if target, ok := networkTarget(vm.GetNetworks()[0]); ok {
			return &target
		}
	}
	return &machine.EgressTo{}
}

// unfenced reports whether a Create stopped before it set vm's egress and
// networks: vm has no allowlist, and is on the network of a target other than
// itself. A target is on the network its own machine names, and a fenced
// machine has an allowlist. What such a machine was to be is not known: one to
// be fenced, or a copy still on its snapshot's networks (unfence).
func unfenced(vm *boxdapi.GetVmResponse) bool {
	return len(vm.GetEgressAllow()) == 0 && slices.ContainsFunc(vm.GetNetworks(), func(network string) bool {
		_, ok := networkTarget(network)
		return ok && network != vm.GetName()
	})
}

// refuseUnfenced refuses to boot a VM whose create was cut short (unfenced):
// its guest would reach every host, and a target it was not fenced to.
func refuseUnfenced(ctx context.Context, api boxdapi.BoxdApiClient, inst machine.Instance) error {
	vm, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: inst.ID})
	if err != nil {
		if isNotFound(err) {
			err = machine.ErrNotFound
		}
		return fmt.Errorf("boxd: the fence of %s: %w", inst.Name, err)
	}
	if unfenced(vm) {
		return fmt.Errorf("boxd: the create of %s was cut short before its egress and networks were set: remove it and make it again", inst.Name)
	}
	return nil
}

// joinTarget puts target's machine on its network, beside the networks it was
// given by name. boxd takes a machine that names a network out of its org's
// default one, so a target on none until now loses the unfenced machines
// there, and they lose it. It reaches the internet as before. The target may be of any pool: the driver's key reaches every
// machine it could name. No machine of the name is machine.ErrNotFound, and an
// isolated one, which peers with no other isolated machine, is
// machine.ErrUnsupported.
func joinTarget(ctx context.Context, api boxdapi.BoxdApiClient, target machine.EgressTo) error {
	network := targetNetwork(target)
	vm, err := machineNamed(ctx, api, network)
	switch {
	case err != nil:
		return fmt.Errorf("boxd: the VM to reach, %s: %w", target, err)
	case vm == nil:
		return fmt.Errorf("boxd: the VM to reach, %s: %w", target, machine.ErrNotFound)
	case vm.GetIsolated():
		return fmt.Errorf("boxd: the VM to reach, %s, is bare, and boxd lets no fenced VM reach a bare one: %w", target, machine.ErrUnsupported)
	case slices.Contains(vm.GetNetworks(), network):
		return nil
	}
	networks := append(slices.Clone(vm.GetNetworks()), network)
	if _, err := api.SetVmNetworks(ctx, &boxdapi.SetVmNetworksRequest{VmId: vm.GetVmId(), Networks: networks}); err != nil {
		return fmt.Errorf("boxd: put the VM to reach, %s, on network %s: %w", target, network, err)
	}
	return nil
}

// unfence takes a machine restored from a snapshot off every network, and
// reads it back open. boxd's restore puts it on the networks of the machine
// the snapshot was taken of (nyc, 2026-12-22): a copy of a target would be
// reached by the VMs fenced to that target, and a copy of a fenced VM would
// reach that VM's target. A restore has no allowlist.
func unfence(ctx context.Context, api boxdapi.BoxdApiClient, id string) error {
	vm, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: id})
	if err == nil && len(vm.GetNetworks()) > 0 {
		if _, err := api.SetVmNetworks(ctx, &boxdapi.SetVmNetworksRequest{VmId: id}); err != nil {
			return fmt.Errorf("boxd: take %s off its snapshot's networks: %w", id, err)
		}
		vm, err = api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: id})
	}
	if err != nil {
		return fmt.Errorf("boxd: read %s's networks: %w", id, err)
	}
	if len(vm.GetNetworks()) > 0 || len(vm.GetEgressAllow()) > 0 {
		return fmt.Errorf("boxd: %s was to be on no network and open, and boxd has it on networks %q, with egress %q", id, vm.GetNetworks(), vm.GetEgressAllow())
	}
	return nil
}

// fence closes an isolated machine's egress, puts it on its target's network
// alone, and reads both back. The allowlist is set first. A restored machine
// is on its snapshot's networks, which may be another target's, until it is
// put on this one, since boxd's restore takes none.
func fence(ctx context.Context, api boxdapi.BoxdApiClient, id string, target machine.EgressTo) error {
	if _, err := api.SetVmEgressAllow(ctx, &boxdapi.SetVmEgressAllowRequest{Vm: id, Entries: nothingAllowed}); err != nil {
		return fmt.Errorf("boxd: close %s's egress: %w", id, err)
	}
	vm, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: id})
	if network := []string{targetNetwork(target)}; err == nil && !slices.Equal(vm.GetNetworks(), network) {
		if _, err := api.SetVmNetworks(ctx, &boxdapi.SetVmNetworksRequest{VmId: id, Networks: network}); err != nil {
			return fmt.Errorf("boxd: networks of %s: %w", id, err)
		}
		vm, err = api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: id})
	}
	if err != nil {
		return fmt.Errorf("boxd: read back %s's fence: %w", id, err)
	}
	if got := egressOf(vm); got == nil || *got != target {
		return fmt.Errorf("boxd: %s was fenced to %s, and boxd has it isolated %t, on networks %q, with egress %q", id, target, vm.GetIsolated(), vm.GetNetworks(), vm.GetEgressAllow())
	}
	return nil
}
