package boxd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
	"github.com/discobox-ai/vm/pkg/machine/internal/copyin"
)

// fakeAPI is boxd's API with no cloud behind it. A machine is a directory
// standing in for its disk, and a snapshot is a copy of that directory.
// Memory is not modeled. Exec understands the command lines the driver sends:
// a request's argv runs on this host, in the machine's directory, and the
// driver's own scripts (copies, info, systemd's, sync) are done here instead.
//
// A machine's power is the API's alone: StopVm, StartVm, RebootVm. The driver
// asks nothing in the guest to power off.
type fakeAPI struct {
	boxdapi.UnimplementedBoxdApiServer
	dir string

	mu        sync.Mutex
	vms       map[string]*fakeVM
	snapshots map[string]*fakeSnapshot
	// defaultImage is GetConfig's answer: the image a machine gets when
	// CreateVm names none.
	defaultImage string

	// down makes GetVm and StopVm fail as an unreachable API does.
	down atomic.Bool
	// snapshotIDRefused makes GetVm of a snapshot's ID fail with
	// InvalidArgument, not NotFound: what boxd answers is not proven.
	snapshotIDRefused atomic.Bool
	// snapshotGets counts GetSnapshot's answers that found a snapshot.
	snapshotGets atomic.Int32
	// snapshotOnDestroy makes DestroyVm find a ready snapshot of the
	// machine's name, as a Commit's taken just before the destroy is.
	snapshotOnDestroy atomic.Bool
	// deletedGets and deletedLists are how many GetSnapshot and
	// ListSnapshots reads after a DeleteSnapshot still find the snapshot.
	// Whether boxd's do is not known.
	deletedGets, deletedLists int
	// deleted is the snapshot those reads find.
	deleted *fakeSnapshot
	// snapshotsUnseen is how many GetSnapshot reads to come answer NotFound
	// for a snapshot that is there.
	snapshotsUnseen int
	// snapshotDeletesUnseen is how many DeleteSnapshots to come answer
	// NotFound for a snapshot that is there, and keep it.
	snapshotDeletesUnseen int
	// snapshotOnDelete, when set, is there once the next DeleteSnapshot has
	// answered, as one another Commit takes under the deleted one's name.
	snapshotOnDelete *fakeSnapshot
	// deletedElsewhere makes a DeleteSnapshot that deletes a snapshot answer
	// NotFound, as when another caller deleted it just before.
	deletedElsewhere bool
	// snapshotDeletes counts the DeleteSnapshot calls.
	snapshotDeletes int
	// destroyedGets and destroyedLists are how many GetVm and ListVms reads
	// after a DestroyVm still find the machine. Whether boxd's do is not
	// known.
	destroyedGets, destroyedLists int
	// destroyed is the machine those reads find, as it was before.
	destroyed *boxdapi.GetVmResponse
	// proxyErr, when set, is SetProxyPort's answer.
	proxyErr error
	// restoreErr, when set, is CreateVmFromSnapshot's answer.
	restoreErr error
	// botProtectionErr, when set, is SetBotProtection's answer.
	botProtectionErr error
	// deleteProxyErr, when set, is DeleteProxy's answer for a named proxy.
	deleteProxyErr error
	// proxyKept makes DeleteProxy answer and keep a named proxy.
	proxyKept atomic.Bool
	// portIgnored makes SetProxyPort answer and leave the port as it was.
	portIgnored atomic.Bool
	// portDropped is how many SetProxyPort calls to come answer and keep
	// nothing, as a lock boxd lost would.
	portDropped atomic.Int32
	// proxyLag is how many ListProxies reads after a SetProxyPort still
	// list the default proxy as it was, as boxd's did once (region fra,
	// 2026-11-21): a lock applied a moment after SetProxyPort answers.
	proxyLag int
	// proxyLagRestarts makes a lock asked again while one is pending start
	// its lag again, as boxd may: it does not say.
	proxyLagRestarts bool
	// namedProxy, when set, is a named proxy every new machine has, as one
	// made in the guest by boxd's in-VM CLI would be.
	namedProxy string
	// startVms counts StartVm calls that answered OK.
	startVms int
	// startingReads is how many GetVm reads report a started machine as
	// starting; zero is one.
	startingReads int
	// resumeLag is how many GetVm reads still report a suspended machine
	// StartVm resumed as suspended, as boxd's did when its resume raced the
	// driver's read (region fra, 2026-11-22).
	resumeLag int
	// stopErr, when set, is StopVm's answer, the machine left as it is.
	stopErr error
	// stopLag is how many GetVm reads still report a machine StopVm stopped
	// as it was, as a stop that settles after StopVm answers would.
	stopLag int
	// calls logs the machine and snapshot reads and power calls, in order,
	// by method name: what a test asks of how many calls a step makes.
	calls []string
	// syncFails makes the guest's sync exit 1.
	syncFails atomic.Bool
	// readyHangs makes the next that many of the driver's waits for a settled
	// guest (readyCommand, whatever it runs) hang until their call ends, as
	// `systemctl is-system-running --wait` sent early in a boot can.
	readyHangs atomic.Int32
	// readyAnswers, under mu, are what the next readyCommands answer, in
	// order, each "stdout|stderr|exit"; with none left, "running" and 0.
	readyAnswers []string
	// unreachable is how many Execs to come answer Unavailable before the
	// guest answers anything: gRPC's code for a connection it cannot make,
	// which boxd itself was not seen to give (see rpc Exec in the proto).
	unreachable atomic.Int32
	// running, under mu, closes each command's channel, by its token
	// (execVar), once the command has ended; killScript waits on it.
	running map[string]chan struct{}
	// killFails makes killScript exit killStillRuns, as one that finds the command
	// still running after SIGKILL does.
	killFails atomic.Bool
	// kills counts the killScripts run.
	kills atomic.Int32
	// egressIgnored makes SetVmEgressAllow answer and keep nothing, so
	// GetVm reports the machine unrestricted.
	egressIgnored atomic.Bool
	// networksIgnored has SetVmNetworks answer and change nothing.
	networksIgnored atomic.Bool
	// isolatedIgnored makes both creates answer with a machine that is not
	// isolated, whatever was asked.
	isolatedIgnored atomic.Bool
	// staleReads is how many reads of a machine answer, after each write of
	// its networks or allowlist, with what it had before, as boxd was seen to.
	staleReads atomic.Int32
	// onStart is called with a machine StartVm boots, under the lock.
	onStart       func(*fakeVM)
	egressRefused atomic.Bool
	// unseen makes the next lookups of a new machine by ID or name answer
	// NotFound, as boxd's SetAutoSuspendTimeout did for a machine CreateVm
	// had just made (region fra, 2026-11-15). ListVms still lists it.
	unseen atomic.Int32
	// unlisted makes the next answers of ListVms list no machine.
	unlisted atomic.Int32
	// destroyErr, when set, is DestroyVm's answer, the machine kept.
	destroyErr error
	// destroyNotFound makes DestroyVm remove the machine and then answer
	// NotFound, so a caller learns it is gone only from ListVms.
	destroyNotFound atomic.Bool

	keys keys
	// addr and tokenURL are where the API and its token exchange are
	// served.
	addr, tokenURL string

	// region is the region this API serves, and regions every region boxd
	// has, as ListRegions answers them on the home endpoint.
	region  string
	regions []*boxdapi.Region
	// account, on a region's API, is the home endpoint's: it holds the
	// keys and answers for the regions, and a key call made here is refused.
	account *fakeAPI

	// The org's, on the home endpoint (org): its name, its secrets, and its
	// machine limit, which counts the machines of every region, stopped
	// ones included, as boxd's does. Every credential the fake takes is
	// fenced to the org, as boxd's API keys and machine tokens are.
	orgName  string
	secrets  []*boxdapi.VarItem
	maxVMs   atomic.Int64
	machines atomic.Int64
	// limitRefused makes GetOrgMachineLimit refuse the caller, as boxd may
	// a token minted inside a machine, which it does not document reading.
	limitRefused atomic.Bool
	// varsErr, when set, is ListVars' answer to every caller.
	varsErr error
	// unshared makes both creates answer an org key with a private machine,
	// which boxd was not seen to do and does not rule out for a restore.
	unshared atomic.Bool
	// privateShown has every call but ListVms serve an org key a private
	// machine it names (hidden).
	privateShown atomic.Bool
	// made is every machine made, those since destroyed too.
	made []*fakeVM
	// onVars, when set, is called as ListVars is answered.
	onVars func()
	// onGetVM, when set, is called as GetVm answers for a machine, under mu.
	onGetVM func()
}

// callerOf is the ID of the key a call is made with, "" for the session.
func callerOf(ctx context.Context) string {
	id, _ := ctx.Value(callerKey{}).(string)
	return id
}

// orgKeyed reports whether the call is made with an org-kind key.
func (f *fakeAPI) orgKeyed(ctx context.Context) bool {
	id := callerOf(ctx)
	org := f.org()
	org.mu.Lock()
	defer org.mu.Unlock()
	k := org.keys.byID[id]
	return k != nil && k.kind == "org"
}

// org is the home endpoint's API, which holds the org.
func (f *fakeAPI) org() *fakeAPI {
	if f.account != nil {
		return f.account
	}
	return f
}

// admit counts a machine about to be made against the org's limit, or
// refuses it as boxd does. boxd does not document the code it refuses with,
// so the fake's is one the driver cannot mistake for anything in particular.
func (f *fakeAPI) admit() error {
	org := f.org()
	for {
		n := org.machines.Load()
		if limit := org.maxVMs.Load(); limit > 0 && n >= limit {
			return status.Errorf(codes.FailedPrecondition, "org %s has reached its machine limit (%d)", org.orgName, limit)
		}
		if org.machines.CompareAndSwap(n, n+1) {
			return nil
		}
	}
}

// GetOrgMachineLimit is the org's limit and how many machines count
// against it.
func (f *fakeAPI) GetOrgMachineLimit(context.Context, *boxdapi.GetOrgMachineLimitRequest) (*boxdapi.GetOrgMachineLimitResponse, error) {
	if err := f.accountCall(); err != nil {
		return nil, err
	}
	if f.limitRefused.Load() {
		return nil, status.Error(codes.PermissionDenied, "a token minted inside a machine cannot read the org's machine limit")
	}
	return &boxdapi.GetOrgMachineLimitResponse{
		OrgId: "org_fake", OrgName: f.orgName,
		MaxVms: uint32(f.maxVMs.Load()), VmCount: uint32(f.machines.Load()),
	}, nil
}

// ListVars lists the org's secrets as boxd does: names, scopes, and hosts,
// never a value. A fenced credential's empty org resolves to its own, and
// any other is refused (boxd's credential fence).
func (f *fakeAPI) ListVars(ctx context.Context, req *boxdapi.ListVarsRequest) (*boxdapi.VarListReply, error) {
	if err := f.accountCall(); err != nil {
		return nil, err
	}
	if f.onVars != nil {
		f.onVars()
	}
	if f.varsErr != nil {
		return nil, f.varsErr
	}
	if f.orgKeyed(ctx) {
		// As boxd answers an org key (fra and nyc, 2026-12-22).
		return nil, status.Error(codes.PermissionDenied, "an org-scoped credential manages the shared fleet only — env/secret operations need a member credential")
	}
	if req.GetOrg() != "" && req.GetOrg() != f.orgName {
		return nil, status.Errorf(codes.PermissionDenied, "this credential is fenced to org %s, not %q", f.orgName, req.GetOrg())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &boxdapi.VarListReply{}
	for _, v := range f.secrets {
		if req.GetKind() == "" || req.GetKind() == v.GetKind() {
			out.Vars = append(out.Vars, v)
		}
	}
	return out, nil
}

// setSecret adds a secret to the org, in a scope.
func (f *fakeAPI) setSecret(name, scope string, domains ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secrets = append(f.secrets, &boxdapi.VarItem{Name: name, Kind: "secret", Scope: scope, Domains: domains})
}

// ListRegions is the home endpoint's list, with the region this one serves.
func (f *fakeAPI) ListRegions(context.Context, *boxdapi.ListRegionsRequest) (*boxdapi.ListRegionsResponse, error) {
	home := f
	if f.account != nil {
		home = f.account
	}
	home.mu.Lock()
	defer home.mu.Unlock()
	return &boxdapi.ListRegionsResponse{Regions: home.regions, ThisRegion: f.region}, nil
}

// accountCall refuses an account call made to a region's endpoint, which
// the driver must make at the home endpoint.
func (f *fakeAPI) accountCall() error {
	if f.account != nil {
		return status.Errorf(codes.Unimplemented, "the %s endpoint answers no account calls: call boxd.sh:9443", f.region)
	}
	return nil
}

type fakeVM struct {
	id, name string
	// starting is how many GetVm reads to come report a machine StartVm
	// started as starting, as boxd does for about a second, though it runs.
	starting int
	// lagging is how many GetVm reads to come report a stopped machine as
	// running (stopLag).
	lagging int
	// suspendedReads is how many GetVm reads to come report a resumed
	// machine as suspended (resumeLag).
	suspendedReads int
	// imageRef is the image CreateVm made it from.
	imageRef string
	dir      string
	status   string
	vcpu     uint32
	memory   uint64
	// reboots counts RebootVm calls.
	reboots int
	// proxyPort is the port the default proxy is locked to, when
	// proxyLocked, which port 0 can be; botProtection is on for a new
	// machine, as on boxd.
	proxyPort   uint32
	proxyLocked bool
	// pendingPort is a lock SetProxyPort answered and the fake has not yet
	// applied, while pending: it applies once pendingReads ListProxies
	// reads have listed the proxy as it was (proxyLag).
	pendingPort   uint32
	pending       bool
	pendingReads  int
	botProtection bool
	// named are the machine's proxies other than its default one.
	named []string
	// isolated is immutable, and networks set at create or by
	// SetVmNetworks.
	isolated bool
	networks []string
	// shared is whether every member of the org reaches the machine.
	shared bool
	// maker is the ID of the key that made the machine, "" for the session.
	maker string
	// found is whether a lookup has answered it: it is new until then
	// (unseen).
	found bool
	// egressAtSettle is the allowlist when the driver turned off the idle
	// timers, its first call after the create.
	egressAtSettle []string
	// egress is the allowlist, empty for none. A machine starts with none,
	// a restore too: only a snapshot of a machine spec, which the driver
	// never makes, carries one.
	egress []string
	// stale is how many reads still answer staleNetworks and staleEgress
	// (fakeAPI.staleReads).
	stale                      int
	staleNetworks, staleEgress []string
}

type fakeSnapshot struct {
	id, name string
	dir      string
	vcpu     uint32
	memory   uint64
	// isolated and networks are its machine's, which a restore inherits. It
	// does not inherit the allowlist (nyc, 2026-12-22).
	isolated bool
	networks []string
	// status is boxd's, "ready" when empty.
	status string
	// resaves is how many times it was saved again over itself.
	resaves uint64
}

// version is the snapshot's as boxd counts it, from 1.
func (s *fakeSnapshot) version() uint64 { return s.resaves + 1 }

// state is the snapshot's status as boxd answers it.
func (s *fakeSnapshot) state() string {
	if s.status == "" {
		return "ready"
	}
	return s.status
}

func newFakeAPI(dir string) *fakeAPI {
	f := &fakeAPI{
		dir: dir, vms: map[string]*fakeVM{}, snapshots: map[string]*fakeSnapshot{}, defaultImage: "ubuntu-24.04",
		keys:    keys{byID: map[string]*fakeKey{}, jwts: map[string]string{}},
		orgName: "fake-org",
	}
	// boxd's default limit for an org.
	f.maxVMs.Store(50)
	return f
}

// snapshot finds a snapshot by name or ID, as boxd does.
func (f *fakeAPI) snapshot(ref string) (*fakeSnapshot, error) {
	for _, snap := range f.snapshots {
		if snap.name == ref || snap.id == ref {
			return snap, nil
		}
	}
	return nil, status.Errorf(codes.NotFound, "no snapshot %q", ref)
}

func (f *fakeAPI) root(v *fakeVM) string { return filepath.Join(v.dir, "root") }

func (f *fakeAPI) vm(id string) (*fakeVM, error) {
	for _, v := range f.vms {
		if v.id != id && v.name != id {
			continue
		}
		if !v.found && f.unseen.Load() > 0 {
			f.unseen.Add(-1)
			return nil, status.Errorf(codes.NotFound, "vm not found: %s", id)
		}
		v.found = true
		return v, nil
	}
	return nil, status.Errorf(codes.NotFound, "no machine %q", id)
}

// taken reports whether a machine has the name: boxd's names are unique.
func (f *fakeAPI) taken(name string) bool {
	for _, v := range f.vms {
		if name != "" && v.name == name {
			return true
		}
	}
	return false
}

// fakeSizes are the machine sizes boxd offers (vCPUs to bytes of memory),
// the size classes of VmConfig and ResizeVmRequest in the proto.
var fakeSizes = map[uint32]uint64{1: 4 << 30, 2: 8 << 30, 4: 16 << 30, 8: 32 << 30}

// offered answers as boxd's CreateVm does for a pair of vCPUs and memory it
// does not offer (see VmConfig in the proto).
func offered(vcpu uint32, memory uint64) error {
	if m, ok := fakeSizes[vcpu]; ok && m == memory {
		return nil
	}
	return status.Errorf(codes.InvalidArgument, "%d vCPU with %d GiB is not a supported machine size; available sizes: 1 vCPU · 4 GiB, 2 vCPU · 8 GiB, 4 vCPU · 16 GiB, 8 vCPU · 32 GiB", vcpu, memory>>30)
}

// derived fills a size's field left 0 from the other, the size boxd offers
// with it, as the proto says ResizeVm does.
func derived(vcpu uint32, memory uint64) (uint32, uint64) {
	for c, m := range fakeSizes {
		switch {
		case vcpu == 0 && memory == m:
			vcpu = c
		case memory == 0 && vcpu == c:
			memory = m
		}
	}
	return vcpu, memory
}

func (f *fakeAPI) newVM(name string, vcpu uint32, memory uint64) *fakeVM {
	id := "vm_" + fsutil.RandomHex(4)
	if name == "" {
		name = id
	}
	if vcpu == 0 && memory == 0 {
		vcpu, memory = 2, 8<<30
	}
	vcpu, memory = derived(vcpu, memory)
	v := &fakeVM{id: id, name: name, dir: filepath.Join(f.dir, id), status: "running", vcpu: vcpu, memory: memory, botProtection: true}
	if f.namedProxy != "" {
		v.named = []string{f.namedProxy}
	}
	f.vms[id] = v
	f.made = append(f.made, v)
	return v
}

func (f *fakeAPI) boot(v *fakeVM) { v.status = "running" }

// called logs a call; f.mu is held.
func (f *fakeAPI) called(method string) { f.calls = append(f.calls, method) }

// takeCalls returns the calls logged since the last take.
func (f *fakeAPI) takeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

// WakeVm wakes a hibernated machine.
func (f *fakeAPI) WakeVm(_ context.Context, req *boxdapi.WakeVmRequest) (*boxdapi.WakeVmResponse, error) {
	return &boxdapi.WakeVmResponse{}, f.setStatus(req.GetVmId(), "hibernated", "running")
}

func (f *fakeAPI) halt(v *fakeVM) { v.status = "stopped" }

// RebootVm restarts a running machine's guest, which leaves it running.
func (f *fakeAPI) RebootVm(_ context.Context, req *boxdapi.RebootVmRequest) (*boxdapi.RebootVmResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.vm(req.GetVmId())
	if err != nil {
		return nil, err
	}
	if v.status != "running" {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is %s, not running", v.name, v.status)
	}
	v.reboots++
	return &boxdapi.RebootVmResponse{}, nil
}

func (f *fakeAPI) GetConfig(context.Context, *boxdapi.GetConfigRequest) (*boxdapi.GetConfigResponse, error) {
	return &boxdapi.GetConfigResponse{DefaultImage: f.defaultImage}, nil
}

func (f *fakeAPI) Whoami(context.Context, *boxdapi.WhoamiRequest) (*boxdapi.WhoamiResponse, error) {
	if err := f.accountCall(); err != nil {
		return nil, err
	}
	return &boxdapi.WhoamiResponse{UserId: "usr_fake"}, nil
}

func (f *fakeAPI) CreateVm(ctx context.Context, req *boxdapi.CreateVmRequest) (*boxdapi.CreateVmResponse, error) {
	// An org key's machine is shared whether or not it asks (fra and nyc,
	// 2026-12-22).
	shared := (req.GetShared() || f.orgKeyed(ctx)) && !f.unshared.Load()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.taken(req.GetName()) {
		// As boxd answers (see rpc CreateVm in the proto).
		return nil, status.Errorf(codes.FailedPrecondition, "name '%s' is already taken", req.GetName())
	}
	// Both fields left 0 are the org's default; otherwise the size, one
	// field alone derived from the other, is held to the sizes boxd offers.
	if c := req.GetConfig(); c.GetVcpu() != 0 || c.GetMemoryBytes() != 0 {
		if err := offered(derived(c.GetVcpu(), c.GetMemoryBytes())); err != nil {
			return nil, err
		}
	}
	if err := f.admit(); err != nil {
		return nil, err
	}
	v := f.newVM(req.GetName(), req.GetConfig().GetVcpu(), req.GetConfig().GetMemoryBytes())
	v.isolated, v.networks = req.GetIsolated() && !f.isolatedIgnored.Load(), req.GetNetworks()
	v.shared, v.maker = shared, callerOf(ctx)
	v.imageRef = req.GetImageRef()
	if v.imageRef == "" {
		v.imageRef = f.defaultImage
	}
	if err := os.MkdirAll(f.root(v), 0o755); err != nil {
		return nil, err
	}
	return &boxdapi.CreateVmResponse{VmId: v.id, Name: v.name, Status: v.status}, nil
}

func (f *fakeAPI) CreateVmFromSnapshot(ctx context.Context, req *boxdapi.CreateVmFromSnapshotRequest) (*boxdapi.CreateVmResponse, error) {
	// A member's restore is private to them, and an org key's is shared (fra
	// and nyc, 2026-12-22).
	shared := f.orgKeyed(ctx) && !f.unshared.Load()
	f.mu.Lock()
	defer f.mu.Unlock()
	snap, err := f.snapshot(req.GetSnapshot())
	if err != nil {
		return nil, err
	}
	if f.taken(req.GetName()) {
		// As boxd answers (see rpc CreateVmFromSnapshot in the proto).
		return nil, status.Errorf(codes.AlreadyExists, "name '%s' is already taken", req.GetName())
	}
	if f.restoreErr != nil {
		return nil, f.restoreErr
	}
	if req.GetConfig().GetVcpu() != 0 || req.GetConfig().GetMemoryBytes() != 0 {
		// As boxd answers (see rpc CreateVmFromSnapshot in the proto).
		return nil, status.Error(codes.InvalidArgument, "a machine created from a snapshot keeps the size the snapshot was captured at and can't be resized at restore time; per-request sizing applies to fresh creates only")
	}
	if err := f.admit(); err != nil {
		return nil, err
	}
	v := f.newVM(req.GetName(), snap.vcpu, snap.memory)
	v.isolated, v.shared, v.maker = (snap.isolated || req.GetIsolated()) && !f.isolatedIgnored.Load(), shared, callerOf(ctx)
	v.networks = slices.Clone(snap.networks)
	if err := fsutil.CopyTree(snap.dir, f.root(v)); err != nil {
		return nil, err
	}
	f.boot(v)
	return &boxdapi.CreateVmResponse{VmId: v.id, Name: v.name, Status: v.status}, nil
}

func (f *fakeAPI) SetVmNetworks(_ context.Context, req *boxdapi.SetVmNetworksRequest) (*boxdapi.SetVmNetworksResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.vm(req.GetVmId())
	if err != nil {
		return nil, err
	}
	v.outdate(int(f.staleReads.Load()))
	if !f.networksIgnored.Load() {
		v.networks = req.GetNetworks()
	}
	return &boxdapi.SetVmNetworksResponse{Networks: v.networks}, nil
}

// SetVmEgressAllow replaces the allowlist: empty is none, and "none" next to
// other entries is dropped.
func (f *fakeAPI) SetVmEgressAllow(_ context.Context, req *boxdapi.SetVmEgressAllowRequest) (*boxdapi.SetVmEgressAllowResponse, error) {
	if f.egressRefused.Load() {
		return nil, status.Error(codes.Unavailable, "fake boxd refused the fence")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.vm(req.GetVm())
	if err != nil {
		return nil, err
	}
	entries := req.GetEntries()
	if len(entries) > 1 {
		entries = slices.DeleteFunc(slices.Clone(entries), func(e string) bool { return e == "none" })
	}
	v.outdate(int(f.staleReads.Load()))
	if !f.egressIgnored.Load() {
		v.egress = entries
	}
	return &boxdapi.SetVmEgressAllowResponse{Entries: entries}, nil
}

func (f *fakeAPI) GetVm(_ context.Context, req *boxdapi.GetVmRequest) (*boxdapi.GetVmResponse, error) {
	if f.down.Load() {
		return nil, status.Error(codes.Unavailable, "fake boxd is down")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called("GetVm")
	v, err := f.vm(req.GetVmId())
	if old := f.destroyed; err != nil && old != nil && f.destroyedGets > 0 && (old.GetName() == req.GetVmId() || old.GetVmId() == req.GetVmId()) {
		f.destroyedGets--
		return old, nil
	}
	if err != nil && f.snapshotIDRefused.Load() {
		for _, snap := range f.snapshots {
			if snap.id == req.GetVmId() {
				return nil, status.Errorf(codes.InvalidArgument, "%q is a snapshot", snap.id)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if f.onGetVM != nil {
		f.onGetVM()
	}
	info := f.info(v)
	if v.stale > 0 {
		v.stale--
		info.Networks, info.EgressAllow = v.staleNetworks, v.staleEgress
	}
	if v.lagging > 0 {
		v.lagging--
		info.Status = "running"
	} else if v.suspendedReads > 0 {
		v.suspendedReads--
		info.Status = "suspended"
	} else if v.starting > 0 {
		v.starting--
		info.Status = "starting"
	}
	return info, nil
}

// outdate has the next reads of the machine answer with the networks and
// allowlist it has now, whatever is written next.
func (v *fakeVM) outdate(reads int) {
	if v.stale == 0 {
		v.staleNetworks, v.staleEgress = v.networks, v.egress
	}
	v.stale = reads
}

// info is a machine as GetVm and ListVms report it.
func (f *fakeAPI) info(v *fakeVM) *boxdapi.GetVmResponse {
	org := ""
	if v.shared {
		org = f.org().orgName
	}
	return &boxdapi.GetVmResponse{
		Org: org, VmId: v.id, Name: v.name, Status: v.status, Vcpu: v.vcpu, MemoryBytes: v.memory,
		Isolated: v.isolated, Networks: v.networks, EgressAllow: v.egress,
	}
}

func (f *fakeAPI) ListVms(ctx context.Context, _ *boxdapi.ListVmsRequest) (*boxdapi.ListVmsResponse, error) {
	sharedOnly := f.orgKeyed(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called("ListVms")
	out := &boxdapi.ListVmsResponse{}
	if f.unlisted.Load() > 0 {
		f.unlisted.Add(-1)
		return out, nil
	}
	for _, v := range f.vms {
		// An org key reaches the org's shared machines alone.
		if v.shared || !sharedOnly {
			out.Vms = append(out.Vms, f.info(v))
		}
	}
	if f.destroyed != nil && f.destroyedLists > 0 {
		f.destroyedLists--
		out.Vms = append(out.Vms, f.destroyed)
	}
	return out, nil
}

func (f *fakeAPI) DestroyVm(_ context.Context, req *boxdapi.DestroyVmRequest) (*boxdapi.DestroyVmResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.destroyErr != nil {
		return nil, f.destroyErr
	}
	v, err := f.vm(req.GetVmId())
	if err != nil {
		return nil, err
	}
	f.destroyed = f.info(v)
	f.halt(v)
	// boxd finishes a pending snapshot of a machine it destroys: one taken
	// of a machine then destroyed was ready a moment later (2026-11-15).
	if snap := f.snapshots[v.name]; snap != nil && snap.state() == "pending" {
		snap.status = ""
	}
	if f.snapshotOnDestroy.Load() {
		f.snapshots[v.name] = &fakeSnapshot{id: "snap_" + fsutil.RandomHex(4), name: v.name, dir: filepath.Join(f.dir, "snap_"+v.id)}
	}
	delete(f.vms, v.id)
	f.org().machines.Add(-1)
	if err := os.RemoveAll(v.dir); err != nil || !f.destroyNotFound.Load() {
		return &boxdapi.DestroyVmResponse{}, err
	}
	return nil, status.Errorf(codes.NotFound, "vm not found: %s", v.id)
}

func (f *fakeAPI) StartVm(_ context.Context, req *boxdapi.StartVmRequest) (*boxdapi.StartVmResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called("StartVm")
	v, err := f.vm(req.GetVmId())
	if err != nil {
		return nil, err
	}
	// As boxd answers (2026-11-16): OK for a machine starting or running,
	// which it leaves as it is, and for a suspended one, which it resumes.
	switch v.status {
	case "stopped":
		f.boot(v)
		v.starting = max(f.startingReads, 1)
		if f.onStart != nil {
			f.onStart(v)
		}
	case "starting", "running":
	case "suspended", "standby":
		v.status = "running"
		v.starting, v.suspendedReads = max(f.startingReads, 1), f.resumeLag
	default:
		return nil, status.Errorf(codes.FailedPrecondition, "%s is %s", v.name, v.status)
	}
	f.startVms++
	return &boxdapi.StartVmResponse{}, nil
}

func (f *fakeAPI) StopVm(_ context.Context, req *boxdapi.StopVmRequest) (*boxdapi.StopVmResponse, error) {
	if f.down.Load() {
		return nil, status.Error(codes.Unavailable, "fake boxd is down")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called("StopVm")
	v, err := f.vm(req.GetVmId())
	if err != nil {
		return nil, err
	}
	if f.stopErr != nil {
		return nil, f.stopErr
	}
	f.halt(v)
	v.lagging = f.stopLag
	return &boxdapi.StopVmResponse{}, nil
}

func (f *fakeAPI) setStatus(id, from, to string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called("set " + to)
	v, err := f.vm(id)
	if err != nil {
		return err
	}
	if v.status != from {
		return status.Errorf(codes.FailedPrecondition, "%s is %s, not %s", v.name, v.status, from)
	}
	v.status = to
	return nil
}

func (f *fakeAPI) SuspendVm(_ context.Context, req *boxdapi.SuspendVmRequest) (*boxdapi.SuspendVmResponse, error) {
	return &boxdapi.SuspendVmResponse{}, f.setStatus(req.GetVmId(), "running", "suspended")
}

// ResumeVm resumes a suspended machine, and refuses any other as boxd does
// (region fra, 2026-11-22).
func (f *fakeAPI) ResumeVm(_ context.Context, req *boxdapi.ResumeVmRequest) (*boxdapi.ResumeVmResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called("ResumeVm")
	v, err := f.vm(req.GetVmId())
	if err != nil {
		return nil, err
	}
	if v.status != "suspended" {
		state := v.status
		if v.starting > 0 {
			state = "starting"
		}
		return nil, status.Errorf(codes.FailedPrecondition, "VM is %s (must be suspended to resume)", state)
	}
	v.status = "running"
	return &boxdapi.ResumeVmResponse{}, nil
}

func (f *fakeAPI) SetAutoSuspendTimeout(_ context.Context, req *boxdapi.SetAutoSuspendTimeoutRequest) (*boxdapi.SetAutoSuspendTimeoutResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.vm(req.GetVmId())
	if err != nil {
		return nil, err
	}
	v.egressAtSettle = v.egress
	return &boxdapi.SetAutoSuspendTimeoutResponse{}, nil
}

func (f *fakeAPI) SetAutoHibernateTimeout(context.Context, *boxdapi.SetAutoHibernateTimeoutRequest) (*boxdapi.SetAutoHibernateTimeoutResponse, error) {
	return &boxdapi.SetAutoHibernateTimeoutResponse{}, nil
}

func (f *fakeAPI) ResizeVm(_ context.Context, req *boxdapi.ResizeVmRequest) (*boxdapi.ResizeVmResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called("ResizeVm")
	v, err := f.vm(req.GetVmId())
	if err != nil {
		return nil, err
	}
	if v.status != "stopped" {
		return nil, status.Error(codes.FailedPrecondition, "the fake resizes stopped machines only")
	}
	vcpu, memory := derived(req.GetVcpu(), req.GetMemoryBytes())
	if err := offered(vcpu, memory); err != nil {
		return nil, err
	}
	v.vcpu, v.memory = vcpu, memory
	return &boxdapi.ResizeVmResponse{Vcpu: v.vcpu, MemoryBytes: v.memory}, nil
}

func (f *fakeAPI) ListProxies(_ context.Context, req *boxdapi.ListProxiesRequest) (*boxdapi.ListProxiesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.vm(req.GetVm())
	if err != nil {
		// boxd's API says `vm` filters the listing, not what it answers for
		// an ID that is no machine: the fake lists nothing, the answer a
		// caller can least tell from a machine with no proxies.
		return &boxdapi.ListProxiesResponse{}, nil
	}
	// boxd lists a machine's default proxy with an empty name, and always
	// lists one.
	if v.pending {
		if v.pendingReads > 0 {
			v.pendingReads--
		} else {
			v.proxyPort, v.proxyLocked, v.pending = v.pendingPort, true, false
		}
	}
	p := &boxdapi.ProxyInfo{VmName: v.name, VmId: v.id, Domain: v.name + ".boxd.test", IsDefault: true, PortMode: "auto", EffectivePort: 8000}
	if v.proxyLocked {
		p.PortMode, p.EffectivePort = "locked", v.proxyPort
	}
	list := []*boxdapi.ProxyInfo{p}
	for _, n := range v.named {
		list = append(list, &boxdapi.ProxyInfo{Name: n, VmName: v.name, VmId: v.id, Domain: n + ".boxd.test", PortMode: "auto", EffectivePort: 8000})
	}
	return &boxdapi.ListProxiesResponse{Proxies: list}, nil
}

func (f *fakeAPI) SetProxyPort(_ context.Context, req *boxdapi.SetProxyPortRequest) (*boxdapi.SetProxyPortResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.vm(req.GetVm())
	if err != nil {
		return nil, err
	}
	if f.proxyErr != nil {
		return nil, f.proxyErr
	}
	// An empty name is the default proxy, which the fake alone sets a
	// port on.
	if req.GetName() != "" {
		return nil, status.Errorf(codes.NotFound, "%s has no proxy %q", v.name, req.GetName())
	}
	// boxd locks a proxy to port 0, and takes no port past 65535.
	port, err := strconv.ParseUint(req.GetPort(), 10, 16)
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "invalid port: %s", req.GetPort())
	}
	switch {
	case f.portIgnored.Load():
	case f.portDropped.Load() > 0:
		f.portDropped.Add(-1)
	case f.proxyLag > 0:
		// A lock again while one is pending is the same lock, unless
		// proxyLagRestarts.
		if !v.pending || f.proxyLagRestarts {
			v.pendingReads = f.proxyLag
		}
		v.pendingPort, v.pending = uint32(port), true
	default:
		v.proxyPort, v.proxyLocked = uint32(port), true
	}
	return &boxdapi.SetProxyPortResponse{}, nil
}

func (f *fakeAPI) DeleteProxy(_ context.Context, req *boxdapi.DeleteProxyRequest) (*boxdapi.DeleteProxyResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.vm(req.GetVm())
	if err != nil {
		return nil, err
	}
	// As boxd answers: the default proxy, "@", is never removed, and its
	// empty name is no proxy.
	if req.GetName() == "@" {
		return nil, status.Error(codes.FailedPrecondition, "cannot delete the default proxy")
	}
	i := slices.Index(v.named, req.GetName())
	if i < 0 {
		return nil, status.Errorf(codes.NotFound, "proxy '%s' not found for VM '%s'", req.GetName(), v.name)
	}
	if f.deleteProxyErr != nil {
		return nil, f.deleteProxyErr
	}
	if !f.proxyKept.Load() {
		v.named = slices.Delete(v.named, i, i+1)
	}
	return &boxdapi.DeleteProxyResponse{}, nil
}

func (f *fakeAPI) SetBotProtection(_ context.Context, req *boxdapi.SetBotProtectionRequest) (*boxdapi.SetBotProtectionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.vm(req.GetVmId())
	if err != nil {
		return nil, err
	}
	if f.botProtectionErr != nil {
		return nil, f.botProtectionErr
	}
	v.botProtection = req.GetEnabled()
	return &boxdapi.SetBotProtectionResponse{}, nil
}

func (f *fakeAPI) CreateSnapshot(_ context.Context, req *boxdapi.CreateSnapshotRequest) (*boxdapi.CreateSnapshotResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, err := f.vm(req.GetVm())
	if err != nil {
		return nil, err
	}
	if v.status != "running" {
		return nil, status.Errorf(codes.FailedPrecondition, "%s is %s, not running", v.name, v.status)
	}
	snap := &fakeSnapshot{
		id: "snap_" + fsutil.RandomHex(4), name: req.GetName(), vcpu: v.vcpu, memory: v.memory, isolated: v.isolated, networks: slices.Clone(v.networks),
	}
	// Saved over an existing one, a snapshot keeps its ID and has the next
	// version (nyc, 2026-12-22).
	old := f.snapshots[snap.name]
	if old != nil {
		snap.id, snap.resaves = old.id, old.resaves+1
	}
	snap.dir = filepath.Join(f.dir, fmt.Sprintf("%s-v%d", snap.id, snap.version()))
	if err := fsutil.CopyTree(f.root(v), snap.dir); err != nil {
		return nil, err
	}
	f.snapshots[snap.name] = snap
	if old != nil {
		if err := os.RemoveAll(old.dir); err != nil {
			return nil, err
		}
	}
	return &boxdapi.CreateSnapshotResponse{SnapshotId: snap.id, Name: snap.name, Version: snap.version(), Status: "pending"}, nil
}

func (f *fakeAPI) GetSnapshot(_ context.Context, req *boxdapi.GetSnapshotRequest) (*boxdapi.GetSnapshotResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called("GetSnapshot")
	snap, err := f.snapshot(req.GetName())
	if f.snapshotsUnseen > 0 {
		f.snapshotsUnseen--
		return nil, status.Errorf(codes.NotFound, "no snapshot %q", req.GetName())
	}
	if old := f.deleted; err != nil && old != nil && f.deletedGets > 0 && (old.name == req.GetName() || old.id == req.GetName()) {
		f.deletedGets--
		snap, err = old, nil
	}
	if err != nil {
		return nil, err
	}
	f.snapshotGets.Add(1)
	return &boxdapi.GetSnapshotResponse{Snapshot: &boxdapi.SnapshotInfo{
		SnapshotId: snap.id, Name: snap.name, Version: snap.version(), Status: snap.state(), Vcpu: snap.vcpu, MemoryBytes: snap.memory,
	}}, nil
}

func (f *fakeAPI) ListSnapshots(context.Context, *boxdapi.ListSnapshotsRequest) (*boxdapi.ListSnapshotsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.called("ListSnapshots")
	out := &boxdapi.ListSnapshotsResponse{}
	for _, snap := range f.snapshots {
		out.Snapshots = append(out.Snapshots, &boxdapi.SnapshotInfo{
			SnapshotId: snap.id, Name: snap.name, Version: snap.version(), Status: snap.state(), Vcpu: snap.vcpu, MemoryBytes: snap.memory,
		})
	}
	if snap := f.deleted; snap != nil && f.deletedLists > 0 {
		f.deletedLists--
		out.Snapshots = append(out.Snapshots, &boxdapi.SnapshotInfo{
			SnapshotId: snap.id, Name: snap.name, Version: snap.version(), Status: snap.state(), Vcpu: snap.vcpu, MemoryBytes: snap.memory,
		})
	}
	return out, nil
}

func (f *fakeAPI) DeleteSnapshot(_ context.Context, req *boxdapi.DeleteSnapshotRequest) (*boxdapi.DeleteSnapshotResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapshotDeletes++
	snap, err := f.snapshot(req.GetName())
	if err != nil {
		return nil, err
	}
	if f.snapshotDeletesUnseen > 0 {
		f.snapshotDeletesUnseen--
		return nil, status.Errorf(codes.NotFound, "no snapshot %q", req.GetName())
	}
	delete(f.snapshots, snap.name)
	f.deleted = snap
	if f.snapshotOnDelete != nil {
		f.snapshots[f.snapshotOnDelete.name] = f.snapshotOnDelete
		f.snapshotOnDelete = nil
	}
	if err := os.RemoveAll(snap.dir); err != nil {
		return nil, err
	}
	if f.deletedElsewhere {
		return nil, status.Errorf(codes.NotFound, "no snapshot %q", req.GetName())
	}
	return &boxdapi.DeleteSnapshotResponse{}, nil
}

func (f *fakeAPI) Exec(stream grpc.BidiStreamingServer[boxdapi.ExecChunk, boxdapi.ExecChunk]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	f.mu.Lock()
	v, err := f.vm(first.GetVmId())
	var running bool
	if err == nil {
		running = v.status == "running"
	}
	f.mu.Unlock()
	if err != nil {
		return err
	}
	if !running {
		return status.Errorf(codes.FailedPrecondition, "%s is not running", v.name)
	}
	if f.unreachable.Add(-1) >= 0 {
		return status.Errorf(codes.Unavailable, "%s does not answer yet", v.name)
	}
	f.unreachable.Store(0)
	// A command's stdout and stderr are copied from goroutines of their own,
	// and a gRPC stream takes one Send at a time.
	var sends sync.Mutex
	stdout := execWriter{stream: stream, mu: &sends}
	stderr := execWriter{stream: stream, mu: &sends, stderr: true}
	exit := func(code int32, msg string) error {
		if msg != "" {
			if _, err := stderr.Write([]byte(msg)); err != nil {
				return err
			}
		}
		sends.Lock()
		defer sends.Unlock()
		return stream.Send(&boxdapi.ExecChunk{ExitCode: code})
	}

	command := first.GetCommand()
	req, err := parseCommand(command)
	if err != nil {
		return exit(127, fmt.Sprintf("fake boxd: %v", err))
	}
	stdin, feed := io.Pipe()
	defer stdin.Close()
	go func() {
		for {
			chunk, err := stream.Recv()
			if err != nil {
				// The client half-closed (EOF) or went away.
				_ = feed.Close()
				return
			}
			if chunk.GetStdin() {
				if _, err := feed.Write(chunk.GetData()); err != nil {
					return
				}
			}
		}
	}()

	if err := readEnvLine(stdin, &req); err != nil {
		return exit(127, fmt.Sprintf("fake boxd: %v", err))
	}
	root := f.root(v)
	// The copy scripts, staged copies' included, under the root.
	var copyErr strings.Builder
	if code, ok := copyin.Play(root, req.Argv, stdin, stdout, &copyErr); ok {
		return exit(int32(code), copyErr.String()) //nolint:gosec // G115: a script's exit code
	}
	switch {
	case slices.Equal(req.Argv, readyCommand.Argv):
		if f.readyHangs.Add(-1) >= 0 {
			<-stream.Context().Done()
			return stream.Context().Err()
		}
		f.mu.Lock()
		answer := "running||0"
		if len(f.readyAnswers) > 0 {
			answer, f.readyAnswers = f.readyAnswers[0], f.readyAnswers[1:]
		}
		f.mu.Unlock()
		parts := strings.SplitN(answer, "|", 3)
		out, errOut, code := parts[0], parts[1], parts[2]
		if out != "" {
			_, _ = stdout.Write([]byte(out + "\n"))
		}
		n, _ := strconv.ParseInt(code, 10, 32)
		return exit(int32(n), errOut)
	case slices.Equal(req.Argv, []string{"sync"}):
		// The host's disks are not the guest's to flush.
		if f.syncFails.Load() {
			return exit(1, "sync: I/O error")
		}
		return exit(0, "")
	case isScript(req, infoScript):
		arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtime.GOARCH]
		_, _ = stdout.Write([]byte(arch + "\n" + v.name + "\n"))
		return exit(0, "")
	case isScript(req, killScript):
		// The command's own stream ended it (exec.CommandContext); killScript
		// sees it gone once it has.
		f.kills.Add(1)
		if f.killFails.Load() {
			return exit(killStillRuns, "")
		}
		f.mu.Lock()
		done := f.running[req.Argv[len(req.Argv)-1]]
		f.mu.Unlock()
		if done != nil {
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				return exit(killStillRuns, "")
			}
		}
		return exit(0, "")
	}
	for _, kv := range req.Env {
		if token, ok := strings.CutPrefix(kv, execVar+"="); ok {
			done := make(chan struct{})
			defer close(done)
			f.mu.Lock()
			if f.running == nil {
				f.running = map[string]chan struct{}{}
			}
			f.running[token] = done
			f.mu.Unlock()
		}
	}
	cmd := exec.CommandContext(stream.Context(), req.Argv[0], req.Argv[1:]...) //nolint:gosec // G204: the test's own commands
	cmd.Dir = guest.Resolve(root, req.Dir)
	cmd.Env = append(append(os.Environ(), guest.RootEnv+"="+root), req.Env...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = runWithStdin(cmd, stdin)
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit(int32(exitErr.ExitCode()), "")
	}
	if err != nil {
		return exit(127, err.Error())
	}
	return exit(0, "")
}

// isScript reports whether req runs the driver's script text.
func isScript(req machine.ExecRequest, text string) bool {
	return len(req.Argv) >= 4 && req.Argv[0] == "sh" && req.Argv[1] == "-c" && req.Argv[2] == text
}

// parseCommand reads back a line command made, which is all the driver sends
// through sudo. Its Env is the token's alone: the request's variables are on
// stdin (readEnvLine).
func parseCommand(line string) (machine.ExecRequest, error) {
	words, err := shellWords(line)
	if err != nil {
		return machine.ExecRequest{}, err
	}
	if len(words) < 13 || !slices.Equal(words[:4], []string{"sudo", "-n", "-H", "-u"}) ||
		!slices.Equal(words[5:10], []string{"--", "sh", "-c", envScript, "sh"}) ||
		!strings.HasPrefix(words[11], execVar+"=") {
		return machine.ExecRequest{}, fmt.Errorf("unknown command %q", line)
	}
	return machine.ExecRequest{User: words[4], Dir: words[10], Env: []string{words[11]}, Argv: words[12:]}, nil
}

// readEnvLine reads envScript's line from stdin a byte at a time, as sh's
// read does, leaving the rest for the command, and gives its variables ahead
// of req's, the token's, as envScript gives them to env.
func readEnvLine(stdin io.Reader, req *machine.ExecRequest) error {
	var line []byte
	b := make([]byte, 1)
	for {
		if _, err := io.ReadFull(stdin, b); err != nil {
			return fmt.Errorf("no variables line on stdin: %w", err)
		}
		if b[0] == '\n' {
			break
		}
		line = append(line, b[0])
	}
	vars, err := shellWords(string(line))
	if err != nil {
		return err
	}
	req.Env = append(vars, req.Env...)
	return nil
}

// shellWords splits a line the way sh does for words that are single-quoted
// or backslash-escaped, which is how quote writes them, and for envLine's
// "$nl", a newline.
func shellWords(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord := false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == ' ':
			if inWord {
				words, inWord = append(words, word.String()), false
				word.Reset()
			}
		case c == '\'':
			end := strings.IndexByte(line[i+1:], '\'')
			if end < 0 {
				return nil, fmt.Errorf("unterminated quote in %q", line)
			}
			word.WriteString(line[i+1 : i+1+end])
			i += end + 1
			inWord = true
		case strings.HasPrefix(line[i:], `"$nl"`):
			// envLine's newline, envScript's $nl.
			word.WriteByte('\n')
			i += len(`"$nl"`) - 1
			inWord = true
		case c == '\\' && i+1 < len(line):
			word.WriteByte(line[i+1])
			i++
			inWord = true
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}

type execWriter struct {
	stream grpc.BidiStreamingServer[boxdapi.ExecChunk, boxdapi.ExecChunk]
	mu     *sync.Mutex
	stderr bool
}

func (w execWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.stream.Send(&boxdapi.ExecChunk{Data: p, IsStderr: w.stderr}); err != nil {
		return 0, err
	}
	return len(p), nil
}

// runWithStdin runs cmd with stdin as its input. Run would wait for exec's own
// copy of stdin, which ends only when stdin does, so a command that exits with
// its stdin open would never be reported. Here the copy is the fake's goroutine,
// which Wait does not wait for (os/exec asks that Wait not be called before
// writes to a StdinPipe finish; it is safe here because Wait closes the pipe
// after the process exits and the copy ignores that error). The goroutine keeps
// draining stdin once the command has stopped reading, so a writer never
// blocks, and it ends when stdin is closed: the caller closes stdin when it
// returns.
func runWithStdin(cmd *exec.Cmd, stdin io.Reader) error {
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(in, stdin)
		_ = in.Close()
		_, _ = io.Copy(io.Discard, stdin)
	}()
	return cmd.Wait()
}
