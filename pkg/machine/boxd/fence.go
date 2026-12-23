package boxd

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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

// copyPrefix starts copyNetwork's names in place of namePrefix, so that they
// are as long, and name no target (networkTarget).
const copyPrefix = "cpy-"

// copyNetwork is the network Commit puts the machine of a name on, which every
// copy of its snapshot starts on (markCopies).
func copyNetwork(name string) string { return copyPrefix + strings.TrimPrefix(name, namePrefix) }

// egressOf is a machine's fence: its target where it is exactly what the
// driver makes, and one that names nothing for any other allowlist, such as
// one an older release wrote, which is never read as open (ADR 26-12-17-180
// §7).
//
// The machine's own copyNetwork does not count: a Commit that failed left it
// there. Another's is of a copy whose create was cut short, whatever else was
// set by then.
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
	others := slices.DeleteFunc(slices.Clone(vm.GetNetworks()), func(network string) bool { return network == copyNetwork(vm.GetName()) })
	if vm.GetIsolated() && slices.Equal(vm.GetEgressAllow(), nothingAllowed) && len(others) == 1 {
		if target, ok := networkTarget(others[0]); ok {
			return &target
		}
	}
	return &machine.EgressTo{}
}

// unfenced reports whether a Create stopped before it set vm's egress and
// networks: vm has no allowlist, and is on the network of a target other than
// itself, or on the copyNetwork of another machine. A target is on the network
// its own machine names, and a fenced machine has an allowlist. What such a machine was to be is not known: one to
// be fenced, or a copy still on its snapshot's networks (unfence), which are
// never none, since Commit adds one (markCopies). A copy of a snapshot from
// before Commit did is not told from an open machine.
func unfenced(vm *boxdapi.GetVmResponse) bool {
	return len(vm.GetEgressAllow()) == 0 && slices.ContainsFunc(vm.GetNetworks(), func(network string) bool {
		_, ok := networkTarget(network)
		return ok && network != vm.GetName() ||
			strings.HasPrefix(network, copyPrefix) && network != copyNetwork(vm.GetName())
	})
}

// writeShows bounds readBack and fence's read-back, writeShowsEvery is how
// often they read, and writeAgain how often fence writes again what does not
// show.
var (
	writeShows      = 10 * time.Second
	writeShowsEvery = 250 * time.Millisecond
	writeAgain      = 2 * time.Second
)

// readBack reads a machine whose networks or allowlist were just written until
// it shows what was written (held), or for writeShows. boxd's GetVm has
// answered with the networks a machine had before a SetVmNetworks it had
// already answered (nyc, 2026-12-22). It returns the last answer, for the
// caller to check.
func readBack(ctx context.Context, api boxdapi.BoxdApiClient, id string, held func(*boxdapi.GetVmResponse) bool) (*boxdapi.GetVmResponse, error) {
	deadline := time.Now().Add(writeShows)
	for {
		vm, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: id})
		if err != nil || held(vm) || !time.Now().Before(deadline) {
			return vm, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(writeShowsEvery):
		}
	}
}

// markCopies puts a machine on its copyNetwork, beside the networks it
// is on, before Commit snapshots it. boxd restores a snapshot onto its
// machine's networks, so every copy starts on the copyNetwork of another
// machine, and is known for one cut short until Create replaces its networks
// (egressOf, unfenced): no copy has the name, which the snapshot holds. A
// Commit that fails leaves the machine on it, since a snapshot boxd may still
// finish would otherwise lose the mark.
func markCopies(ctx context.Context, api boxdapi.BoxdApiClient, vm *boxdapi.GetVmResponse) error {
	mark := copyNetwork(vm.GetName())
	if slices.Contains(vm.GetNetworks(), mark) {
		return nil
	}
	networks := append(slices.Clone(vm.GetNetworks()), mark)
	if _, err := api.SetVmNetworks(ctx, &boxdapi.SetVmNetworksRequest{VmId: vm.GetVmId(), Networks: networks}); err != nil {
		return fmt.Errorf("boxd: put %s on network %s: %w", vm.GetName(), mark, err)
	}
	marked := func(vm *boxdapi.GetVmResponse) bool { return slices.Contains(vm.GetNetworks(), mark) }
	got, err := readBack(ctx, api, vm.GetVmId(), marked)
	if err != nil {
		return fmt.Errorf("boxd: read %s's networks: %w", vm.GetName(), err)
	}
	if !marked(got) {
		return fmt.Errorf("boxd: %s was put on network %s, and boxd has it on %q", vm.GetName(), mark, got.GetNetworks())
	}
	return nil
}

// vmNow is the machine of an ID as boxd has it now: GetVm's answer, or, since
// GetVm has answered NotFound for a machine CreateVm had just made, the
// listing's. One that neither has is machine.ErrNotFound.
func vmNow(ctx context.Context, api boxdapi.BoxdApiClient, id string) (*boxdapi.GetVmResponse, error) {
	vm, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: id})
	if !isNotFound(err) {
		return vm, err
	}
	listed, err := api.ListVms(ctx, &boxdapi.ListVmsRequest{})
	if err != nil {
		return nil, err
	}
	for _, vm := range listed.GetVms() {
		if vm.GetVmId() == id && vm.GetStatus() != "destroying" {
			return vm, nil
		}
	}
	return nil, machine.ErrNotFound
}

// cutShort refuses a VM whose create was cut short (unfenced): its guest
// would reach every host, and a target it was not fenced to.
func cutShort(vm *boxdapi.GetVmResponse, name string) error {
	if unfenced(vm) {
		return fmt.Errorf("boxd: the create of %s was cut short before its egress and networks were set: remove it and make it again", name)
	}
	return nil
}

// errUnfinished is a target whose own create is not done, or was cut short.
var errUnfinished = errors.New("its create has not finished, or was cut short: try again, or remove it and make it again")

// joinTarget puts target's machine on its network, beside the networks it was
// given by name. boxd takes a machine that names a network out of its org's
// default one, so a target on none until now loses the unfenced machines
// there, and they lose it. It reaches the internet as before. The target may
// be of any pool: the driver's key reaches every machine it could name. No
// machine of the name is machine.ErrNotFound, and an isolated one, which peers
// with no other isolated machine, is machine.ErrUnsupported. One that is still
// on its snapshot's networks is errUnfinished: its own create is about to
// replace them, and networks written here from what it has now would put it
// back on those.
func joinTarget(ctx context.Context, api boxdapi.BoxdApiClient, target machine.EgressTo) error {
	network := targetNetwork(target)
	vm, err := machineNamed(ctx, api, network)
	switch {
	case err != nil:
		return fmt.Errorf("boxd: the VM to reach, %s: %w", target, err)
	case vm == nil:
		return fmt.Errorf("boxd: the VM to reach, %s: %w", target, machine.ErrNotFound)
	case vm.GetIsolated():
		return fmt.Errorf("boxd: the VM to reach, %s, is isolated, and boxd lets no fenced VM reach an isolated one: make it with accountInGuest on, from the base or from a committed VM that holds the account: %w", target, machine.ErrUnsupported)
	case unfenced(vm):
		return fmt.Errorf("boxd: the VM to reach, %s: %w", target, errUnfinished)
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
// reach that VM's target. A restore has no allowlist. The networks are cleared
// whatever a read says of them, since one may be out of date (readBack).
func unfence(ctx context.Context, api boxdapi.BoxdApiClient, id string) error {
	if _, err := api.SetVmNetworks(ctx, &boxdapi.SetVmNetworksRequest{VmId: id}); err != nil {
		return fmt.Errorf("boxd: take %s off its snapshot's networks: %w", id, err)
	}
	open := func(vm *boxdapi.GetVmResponse) bool {
		return len(vm.GetNetworks()) == 0 && len(vm.GetEgressAllow()) == 0
	}
	vm, err := readBack(ctx, api, id, open)
	if err != nil {
		return fmt.Errorf("boxd: read %s's networks: %w", id, err)
	}
	if !open(vm) {
		return fmt.Errorf("boxd: %s was to be on no network and open, and boxd has it on networks %q, with egress %q", id, vm.GetNetworks(), vm.GetEgressAllow())
	}
	return nil
}

// fence closes an isolated machine's egress, puts it on its target's network
// alone, and reads both back until they show, or for writeShows. A write that
// does not show is made again every writeAgain, since boxd may have answered
// one it did not keep. A write made again that fails is reported only if the
// fence never shows. The allowlist is set first. A restored machine is on
// its snapshot's networks, which may be another target's, until it is put on
// this one, since boxd's restore takes none. A fresh one is made on it, and
// its networks are written only if a read says otherwise.
func fence(ctx context.Context, api boxdapi.BoxdApiClient, id string, target machine.EgressTo) error {
	closeEgress := func() error {
		if _, err := api.SetVmEgressAllow(ctx, &boxdapi.SetVmEgressAllowRequest{Vm: id, Entries: nothingAllowed}); err != nil {
			return fmt.Errorf("boxd: close %s's egress: %w", id, err)
		}
		return nil
	}
	if err := closeEgress(); err != nil {
		return err
	}
	network := []string{targetNetwork(target)}
	deadline := time.Now().Add(writeShows)
	// When each was last written: the networks not yet.
	closed, joined := time.Now(), time.Time{}
	var again error
	for {
		vm, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: id})
		if err != nil {
			return fmt.Errorf("boxd: read back %s's fence: %w", id, err)
		}
		if got := egressOf(vm); got != nil && *got == target {
			return nil
		}
		if !time.Now().Before(deadline) {
			err := fmt.Errorf("boxd: %s was fenced to %s, and boxd has it isolated %t, on networks %q, with egress %q", id, target, vm.GetIsolated(), vm.GetNetworks(), vm.GetEgressAllow())
			return errors.Join(err, again)
		}
		if !slices.Equal(vm.GetEgressAllow(), nothingAllowed) && time.Since(closed) >= writeAgain {
			if err := closeEgress(); err != nil {
				again = err
			}
			closed = time.Now()
		}
		if !slices.Equal(vm.GetNetworks(), network) && time.Since(joined) >= writeAgain {
			if _, err := api.SetVmNetworks(ctx, &boxdapi.SetVmNetworksRequest{VmId: id, Networks: network}); err != nil {
				err = fmt.Errorf("boxd: networks of %s: %w", id, err)
				if joined.IsZero() {
					return err
				}
				again = err
			}
			joined = time.Now()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("boxd: read back %s's fence: %w", id, ctx.Err())
		case <-time.After(writeShowsEvery):
		}
	}
}
