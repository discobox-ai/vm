package local

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/internal/proc"
	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// Driver keeps a Hypervisor's VMs, committed or not, in a directory.
type Driver struct {
	hv   Hypervisor
	dir  string
	pool string
	shim []string
	keys machine.KeySource
	// config is the hypervisor's configuration, which a shim of this
	// executable is given again (shimCommand).
	config json.RawMessage
}

var (
	_ machine.Driver = (*Driver)(nil)
)

// New is a driver for hv, keeping its state in cfg.Dir (machine.DefaultDir
// when empty), for cfg's pool.
func New(cfg machine.Config, hv Hypervisor) (*Driver, error) {
	dir := cfg.Dir
	if dir == "" {
		dir = machine.DefaultDir()
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	pool := cfg.Pool
	if pool == "" {
		pool = machine.DefaultPool
	}
	return &Driver{hv: hv, dir: dir, pool: pool, shim: cfg.ShimCommand, keys: cfg.Keys, config: cfg.DriverConfig}, nil
}

// InPool is the driver again, for another pool of its root: the same
// hypervisor, directory, shim, configuration, and key.
func (d *Driver) InPool(pool string) (*Driver, error) {
	if err := machine.ValidatePool(pool); err != nil {
		return nil, err
	}
	again := *d
	again.pool = pool
	return &again, nil
}

// Hypervisor is the hypervisor the driver keeps state for.
func (d *Driver) Hypervisor() Hypervisor { return d.hv }

// Dir is where the driver keeps its state.
func (d *Driver) Dir() string { return d.dir }

// CacheDir is where the hypervisor caches what it downloads
// (cache/<hypervisor>), which Prepare is given as InstanceSpec.CacheDir. It
// may not exist yet.
func (d *Driver) CacheDir() string { return d.cacheDir() }

func (d *Driver) Name() string { return d.hv.Name() }
func (d *Driver) Capabilities() machine.Capabilities {
	caps := d.hv.Capabilities()
	caps.URLs = urlCapabilities(d.hv)
	return caps
}

// urlCapabilities is the URLs the shim serves (ADR 26-11-14-610 §2): a
// loopback port where the hypervisor's guests share the host's loopback
// (fake), both scopes' URL always; otherwise (vz, libkrun, hcs) an
// owner-only local socket spliced into the guest's vsock, the pool's URL
// always and the caller's ingress unless asked off.
func urlCapabilities(hv Hypervisor) machine.URLCapabilities {
	if hv.SharesLoopback() {
		return machine.URLCapabilities{Ingress: machine.URLAlways, Pool: machine.URLAlways}
	}
	return machine.URLCapabilities{Ingress: machine.URLOptional, Pool: machine.URLAlways}
}

// Check is the hypervisor's, and the driver's key.
func (d *Driver) Check(ctx context.Context) error {
	if err := d.authorize(ctx); err != nil {
		return err
	}
	return d.hv.Check(ctx)
}

// cacheDir is where the hypervisor caches what it downloads: media, and
// guest images.
func (d *Driver) cacheDir() string { return filepath.Join(d.dir, "cache", d.hv.Name()) }

const (
	instanceFile = "instance.json"
	// installingFile is the record of a VM an install is making, in its
	// directory while the install runs, before instance.json is written.
	installingFile = "installing.json"
	// installLockName is the file whose lock an install holds from before
	// it writes installingFile until it has written instance.json: a
	// process ID is reused, a lock dies with its holder.
	installLockName = "install.lock"
	// fromName holds the ID of the VM an instance is created from, written
	// before its disk is, for the moment before its record is.
	fromName   = "from"
	payloadDir = "payload"
	machineDir = "machine"
)

func (d *Driver) instancesDir() string         { return filepath.Join(d.dir, "instances") }
func (d *Driver) instanceDir(id string) string { return filepath.Join(d.instancesDir(), id) }
func (d *Driver) machineDir(id string) string  { return filepath.Join(d.instanceDir(id), machineDir) }
func (d *Driver) namesDir() string             { return d.poolNamesDir(d.pool) }
func (d *Driver) poolNamesDir(pool string) string {
	return filepath.Join(d.instancesDir(), ".names", pool)
}
func (d *Driver) fromFile(id string) string   { return filepath.Join(d.instanceDir(id), fromName) }
func (d *Driver) recordFile(id string) string { return filepath.Join(d.instanceDir(id), instanceFile) }
func (d *Driver) writeRecord(rec instanceRecord) error {
	return fsutil.WriteJSON(d.recordFile(rec.ID), rec)
}

// instanceRecord is a VM's instance.json.
type instanceRecord struct {
	// Instance carries its pool (Instance.Pool), which is the record's.
	machine.Instance
	// FromID is the ID of the committed VM this one was created from, by
	// which a chain is walked: the driver's own, since a name is reused
	// once its VM is removed.
	FromID string `json:"fromID,omitempty"`
	// NoIngress is a VM whose ingress URL was asked off, on a hypervisor
	// that withholds it (urlCapabilities): its shim still serves the
	// service, at the pool's URL, and Service gives no ingress URL.
	NoIngress bool `json:"noIngress,omitempty"`
	// Upgrading is the root an unfinished upgrade gives the VM, written
	// before the upgrade touches a disk and dropped once it is done. While
	// it is set the VM does not boot or commit (Upgrade).
	Upgrading *upgradeTarget `json:"upgrading,omitempty"`
}

// installingRecord is installing.json: the record of the VM an install is
// making, and the installing process, so that a record a crashed install
// left is not taken for one in progress.
type installingRecord struct {
	instanceRecord
	PID int `json:"pid"`
}

// oldRecord is what an instance.json written before ADR 26-11-03-606 has
// and a VM's never does: the image it was cloned from, or the base it ran
// from. Such a record is not read (ADR 26-10-23-417): its disk may
// difference over an image this driver no longer knows, so neither a VM
// created from it nor a rewrite of its record could keep that chain.
type oldRecord struct {
	ImageID string          `json:"imageID"`
	Layer   string          `json:"layer"`
	Base    json.RawMessage `json:"base"`
}

func (o oldRecord) old() bool { return o.ImageID != "" || o.Layer != "" || len(o.Base) > 0 }

// validID refuses an ID that is not a plain directory name.
func validID(id string) bool {
	return id != "" && !strings.ContainsAny(id, `/\.:`) && filepath.Base(id) == id
}

// readRecord reads a VM's record by its ID, of any pool.
func (d *Driver) readRecord(id string) (instanceRecord, error) {
	var rec instanceRecord
	if !validID(id) {
		return rec, fmt.Errorf("instance %s: %w", id, machine.ErrNotFound)
	}
	if err := fsutil.ReadJSON(d.recordFile(id), &rec); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return d.readInstalling(id)
		}
		return instanceRecord{}, err
	}
	var old oldRecord
	if err := fsutil.ReadJSON(d.recordFile(id), &old); err != nil {
		return instanceRecord{}, err
	}
	if old.old() {
		return instanceRecord{}, fmt.Errorf("instance %s is from before ADR 26-11-03-606, and not read: %w", id, machine.ErrNotFound)
	}
	if rec.ID != id || machine.ValidatePool(rec.Pool) != nil {
		return instanceRecord{}, fmt.Errorf("instance %s: %w", id, machine.ErrNotFound)
	}
	if rec.Release == nil {
		// A record from before Install returned the release: the
		// hypervisor may still keep it with the VM's files.
		rec.Release = d.hv.Release(Layer{ID: rec.ID, Dir: d.machineDir(rec.ID)})
	}
	return rec, nil
}

// errInstalling is a VM an install in progress is making: not one yet, and
// its name not to be taken.
var errInstalling = errors.New("being installed")

// readInstalling reads the VM an install makes, by its ID, where it has no
// instance.json: one whose install still holds its lock, from a process that
// is still alive, is errInstalling, any other an interrupted install
// (machine.Instance.Interrupted), and a directory with neither record is not
// found. Both are asked since another reader's check holds the lock for a
// moment, and a dead install's process ID can be reused.
func (d *Driver) readInstalling(id string) (instanceRecord, error) {
	var rec installingRecord
	if err := fsutil.ReadJSON(filepath.Join(d.instanceDir(id), installingFile), &rec); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return instanceRecord{}, fmt.Errorf("instance %s: %w", id, machine.ErrNotFound)
		}
		return instanceRecord{}, err
	}
	if rec.ID != id || machine.ValidatePool(rec.Pool) != nil || machine.ValidateName(rec.Name) != nil {
		return instanceRecord{}, fmt.Errorf("instance %s: %w", id, machine.ErrNotFound)
	}
	held, err := fsutil.Held(filepath.Join(d.instanceDir(id), installLockName))
	if err != nil {
		return instanceRecord{}, err
	}
	if held && proc.Alive(rec.PID) {
		return instanceRecord{}, fmt.Errorf("instance %s is being installed by process %d; interrupt that install to remove it: %w", rec.Name, rec.PID, errInstalling)
	}
	rec.Interrupted = true
	return rec.instanceRecord, nil
}

// readPool reads a VM of the driver's pool by its ID.
func (d *Driver) readPool(id string) (instanceRecord, error) {
	rec, err := d.readRecord(id)
	if err == nil && rec.Pool != d.pool {
		err = fmt.Errorf("instance %s: %w", id, machine.ErrNotFound)
	}
	return rec, err
}

// readFrom reads the committed VM from by its ID: of the driver's pool, or
// of the pool from names (machine.Capabilities.AcrossPools), its name from's.
func (d *Driver) readFrom(from machine.Instance) (instanceRecord, error) {
	rec, err := d.readRecord(from.ID)
	if err == nil && (rec.Pool != cmp.Or(from.Pool, d.pool) || rec.Name != from.Name) {
		err = fmt.Errorf("instance %s: %w", from.Name, machine.ErrNotFound)
	}
	if err == nil {
		err = rec.whole()
	}
	return rec, err
}

// acrossPools refuses another pool, a From's or a Forward's (pool not
// empty and not the driver's), to a caller with a key the driver issued:
// that key is the driver's pool's alone. The owner, the program that embeds
// the engine, names any pool of the root.
func (d *Driver) acrossPools(issued *keyRecord, pool string) error {
	if !machine.OtherPool(pool, d.pool) {
		return nil
	}
	if !d.hv.Capabilities().AcrossPools {
		return fmt.Errorf("%s reaches no other pool's VMs (%s): %w", d.hv.Name(), pool, machine.ErrUnsupported)
	}
	if issued != nil {
		return fmt.Errorf("%s: key %s is pool %s's, and reaches no VM of pool %s: %w", d.hv.Name(), issued.ID, d.pool, pool, machine.ErrUnauthorized)
	}
	return machine.ValidatePool(pool)
}

// readInstance reads a VM of the driver's pool by its ID.
func (d *Driver) readInstance(id string) (machine.Instance, error) {
	rec, err := d.readPool(id)
	return rec.Instance, err
}

// runnable reads a VM that can boot: the pool's, and, for a hypervisor
// that Chains, one whose disk no other VM's differences over, since a boot
// writes to it. Whether a VM was committed is the caller's to know.
func (d *Driver) runnable(inst machine.Instance) (instanceRecord, error) {
	rec, err := d.readPool(inst.ID)
	if err == nil {
		err = rec.whole()
	}
	if err == nil && d.hv.Chains() {
		err = d.inUse(rec)
	}
	return rec, err
}

// chain is the committed VM fromID and, for a hypervisor that Chains, the
// committed VMs its disk differences over, base first. One that is gone is
// not found.
func (d *Driver) chain(fromID string) ([]Layer, error) {
	var chain []Layer
	for id := fromID; id != ""; {
		rec, err := d.readRecord(id)
		if err != nil {
			return nil, fmt.Errorf("the committed VM %s: %w", short(id), err)
		}
		chain = append([]Layer{{ID: id, Dir: d.machineDir(id)}}, chain...)
		if !d.hv.Chains() {
			break
		}
		id = rec.FromID
	}
	return chain, nil
}

// Spec is the hypervisor's view of the pool's VM inst, for a hypervisor's
// own test hooks (fake's Pause), which act on its files.
func (d *Driver) Spec(ctx context.Context, inst machine.Instance) (InstanceSpec, error) {
	if err := d.authorizeInstance(ctx, inst); err != nil {
		return InstanceSpec{}, err
	}
	rec, err := d.readPool(inst.ID)
	if err != nil {
		return InstanceSpec{}, err
	}
	return d.spec(rec)
}

// spec is the hypervisor's view of a VM: its chain only for a hypervisor
// that Chains, since a copy that does not is a disk of its own once
// Prepare has made it.
func (d *Driver) spec(rec instanceRecord) (InstanceSpec, error) {
	if !validID(rec.ID) {
		return InstanceSpec{}, fmt.Errorf("local: instance ID %q is not a directory name", rec.ID)
	}
	spec := InstanceSpec{
		ID: rec.ID, Dir: d.machineDir(rec.ID), GuestOS: rec.GuestOS,
		CacheDir: d.cacheDir(), Egress: rec.Egress, Data: rec.Data, Cache: rec.Cache,
		Forwards: rec.Forwards,
	}
	if d.hv.Chains() && rec.FromID != "" {
		chain, err := d.chain(rec.FromID)
		if err != nil {
			return InstanceSpec{}, err
		}
		spec.Chain = chain
	}
	return spec, nil
}

// staleClaim is how old a name's claim with no instance behind it must be
// before another instance may take the name: a Create holds a claim only for
// the moment it takes to clone a disk.
const staleClaim = 10 * time.Minute

// claim takes a name in the pool for id, or fails with ErrExists.
func (d *Driver) claim(name, id string) error {
	if err := os.MkdirAll(d.namesDir(), 0o755); err != nil {
		return err
	}
	path := filepath.Join(d.namesDir(), name)
	for range 2 {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, err = io.WriteString(f, id)
			return errors.Join(err, f.Close())
		}
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
		if _, err := d.Instance(context.Background(), name); err == nil || !errors.Is(err, machine.ErrNotFound) {
			return fmt.Errorf("an instance named %q: %w", name, machine.ErrExists)
		}
		info, err := os.Stat(path)
		if err != nil || time.Since(info.ModTime()) < staleClaim {
			return fmt.Errorf("an instance named %q is being made: %w", name, machine.ErrExists)
		}
		// What a crash between claiming the name and recording the
		// instance left: no instance has the name.
		_ = os.Remove(path)
	}
	return fmt.Errorf("an instance named %q: %w", name, machine.ErrExists)
}

// Create copies the committed VM spec.From, or makes a fresh VM from the
// hypervisor's base, and, with spec.Start, starts it as Start does once its
// disk is made: a create here is a disk operation, and the boot separate
// work, so the two are the same as a create and a start (ADR 26-11-23-458).
// A start that fails removes the VM.
func (d *Driver) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	if spec.Start != nil && spec.Start.GUI && !d.hv.Capabilities().Display {
		return machine.Instance{}, fmt.Errorf("%s has no display to show: %w", d.hv.Name(), machine.ErrUnsupported)
	}
	inst, err := d.create(ctx, spec)
	if err != nil || spec.Start == nil {
		return inst, err
	}
	if _, err := d.Start(ctx, inst, *spec.Start); err != nil {
		if destroyErr := d.Destroy(context.WithoutCancel(ctx), inst); destroyErr != nil {
			return machine.Instance{}, fmt.Errorf("instance %s did not start, and removing it failed, so it may still be there: %w", inst.Name, errors.Join(err, destroyErr))
		}
		return machine.Instance{}, fmt.Errorf("instance %s did not start, so it was removed: %w", inst.Name, err)
	}
	return inst, nil
}

// create makes the VM, stopped.
func (d *Driver) create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	issued, err := d.caller(ctx)
	if err != nil {
		return machine.Instance{}, err
	}
	if err := machine.ValidateName(spec.Name); err != nil {
		return machine.Instance{}, err
	}
	if len(spec.Forwards) > 0 && !d.hv.Capabilities().Ports {
		return machine.Instance{}, fmt.Errorf("%s cannot forward a guest's connections: %w", d.hv.Name(), machine.ErrUnsupported)
	}
	if err := checkForwards(spec.Name, d.pool, spec.Forwards); err != nil {
		return machine.Instance{}, err
	}
	if spec.From != nil {
		if err := d.acrossPools(issued, spec.From.Pool); err != nil {
			return machine.Instance{}, err
		}
	}
	for _, f := range spec.Forwards {
		if f.Peer() {
			if err := d.acrossPools(issued, f.Pool); err != nil {
				return machine.Instance{}, err
			}
		}
	}
	if spec.Bare || len(spec.Networks) > 0 {
		return machine.Instance{}, fmt.Errorf("%s: a bare machine, or networks: %w", d.hv.Name(), machine.ErrUnsupported)
	}
	if err := spec.URLs.Check(d.Capabilities().URLs); err != nil {
		return machine.Instance{}, fmt.Errorf("%s: %w", d.hv.Name(), err)
	}
	if spec.From != nil && !d.hv.Capabilities().Commit {
		return machine.Instance{}, fmt.Errorf("%s cannot create a VM from another: %w", d.hv.Name(), machine.ErrUnsupported)
	}
	if !d.hv.Capabilities().Fences(spec.Egress) {
		return machine.Instance{}, fmt.Errorf("%s cannot fence an instance's egress to %q: %w", d.hv.Name(), spec.Egress.Allow, machine.ErrUnsupported)
	}
	if err := checkVolumes(d.hv, spec); err != nil {
		return machine.Instance{}, err
	}
	rec := instanceRecord{
		Pool: d.pool, ID: fsutil.RandomHex(6), Name: spec.Name, CPUs: spec.CPUs, Memory: spec.Memory,
		Created: time.Now().UTC(), Forwards: spec.Forwards, Egress: spec.Egress,
		NoIngress: spec.URLs.Ingress.Mode == machine.URLOff && d.Capabilities().URLs.Ingress == machine.URLOptional,
	}
	if spec.From == nil {
		guestOS, ok := d.hv.Base()
		if !ok {
			return machine.Instance{}, fmt.Errorf("%s has no base to make a fresh VM from; create one from a committed VM: %w", d.hv.Name(), machine.ErrUnsupported)
		}
		rec.GuestOS = guestOS
	} else {
		from, err := d.readFrom(*spec.From)
		if err != nil {
			return machine.Instance{}, err
		}
		if shim, err := d.openShim(from.ID); err == nil && shim.status(ctx) == nil {
			return machine.Instance{}, fmt.Errorf("instance %s is running; stop and commit it to create from it", from.Name)
		}
		rec.GuestOS, rec.From, rec.FromID, rec.Release = from.GuestOS, from.Name, from.ID, from.Release
		if from.Pool != d.pool {
			rec.FromPool = from.Pool
		}
	}
	if spec.Data != nil {
		rec.Data = &machine.DataVolume{Bytes: spec.Data.Bytes}
	}
	if err := d.claim(rec.Name, rec.ID); err != nil {
		return machine.Instance{}, err
	}
	// The VM it is created from is named in its directory before its chain
	// is read, so a removal of that VM (inUse) sees this one before its
	// record is written. A removal and a create in the same instant may
	// both pass, as two cache saves may: nothing takes a lock.
	var chain []Layer
	err = os.MkdirAll(d.instanceDir(rec.ID), 0o755)
	if err == nil && rec.FromID != "" {
		err = os.WriteFile(d.fromFile(rec.ID), []byte(rec.FromID), 0o600)
		if err == nil {
			chain, err = d.chain(rec.FromID)
		}
	}
	var hs InstanceSpec
	if err == nil {
		hs, err = d.spec(rec)
		hs.Chain = chain
	}
	if err == nil {
		err = d.prepare(ctx, &rec.Instance, &hs, spec.Cache)
	}
	if err == nil {
		// The record is the instance: until it is written, nothing lists it.
		err = d.writeRecord(rec)
	}
	if err != nil {
		if hs.Dir != "" {
			_ = d.hv.Destroy(context.Background(), hs)
		}
		_ = os.RemoveAll(d.instanceDir(rec.ID))
		_ = os.Remove(filepath.Join(d.namesDir(), rec.Name))
		return machine.Instance{}, err
	}
	return rec.Instance, nil
}

// Install lays a committed VM's disk from installation media into a VM
// directory of its own, and records it committed.
func (d *Driver) Install(ctx context.Context, spec machine.InstallSpec, name string) (machine.Instance, error) {
	if err := d.authorize(ctx); err != nil {
		return machine.Instance{}, err
	}
	if !d.hv.Capabilities().Installs(spec.GuestOS) {
		return machine.Instance{}, fmt.Errorf("%s installs no %s guest from media: %w", d.hv.Name(), spec.GuestOS, machine.ErrUnsupported)
	}
	if err := machine.ValidateName(name); err != nil {
		return machine.Instance{}, err
	}
	rec := instanceRecord{
		Pool: d.pool, ID: fsutil.RandomHex(6), Name: name, GuestOS: spec.GuestOS,
		CPUs: spec.CPUs, Memory: spec.Memory,
		// When the install began, which an interrupted one is listed by,
		// until it finishes.
		Created: time.Now().UTC(),
	}
	if err := d.claim(rec.Name, rec.ID); err != nil {
		return machine.Instance{}, err
	}
	hs, err := d.spec(rec)
	if err == nil {
		err = os.MkdirAll(hs.Dir, 0o755)
	}
	// Held from before its record is written until instance.json is, so
	// a record whose lock nobody holds is an interrupted install.
	lock := filepath.Join(d.instanceDir(rec.ID), installLockName)
	unlockInstall := func() {}
	if err == nil {
		unlockInstall, err = fsutil.TryLock(lock)
	}
	// The install's record says, while it runs, which pool's VM it
	// makes, so another process can find it (ViewInstall).
	marker := filepath.Join(d.instanceDir(rec.ID), installingFile)
	if err == nil {
		err = fsutil.WriteJSON(marker, installingRecord{instanceRecord: rec, PID: os.Getpid()})
	}
	if err == nil {
		// An install runs the guest (vz boots its installer, then the
		// installed system), so it holds an admission as a boot does.
		var release func()
		if release, err = d.admit(rec); err == nil {
			rec.Release, err = d.hv.Install(ctx, InstallSpec{InstallSpec: spec, CacheDir: d.cacheDir()}, Layer{ID: rec.ID, Dir: hs.Dir})
			release()
		}
	}
	if err == nil {
		// Written before the install's record goes, so that at no moment
		// the VM has neither and its name looks unclaimed. An install's
		// record left beside it is not read.
		rec.Created = time.Now().UTC()
		err = d.writeRecord(rec)
	}
	// Released first: Windows removes no file a process holds open.
	unlockInstall()
	_ = os.Remove(lock)
	if err == nil {
		_ = os.Remove(marker)
	}
	if err != nil {
		if hs.Dir != "" {
			_ = d.hv.Destroy(context.Background(), hs)
		}
		_ = os.RemoveAll(d.instanceDir(rec.ID))
		_ = os.Remove(filepath.Join(d.namesDir(), rec.Name))
		return machine.Instance{}, err
	}
	return rec.Instance, nil
}

// checkVolumes refuses a volume the hypervisor does not attach, and a cache
// key that is not one.
func checkVolumes(hv Hypervisor, spec machine.InstanceSpec) error {
	caps := hv.Capabilities()
	if spec.Data != nil && !caps.Attaches(machine.VolumeData) {
		return fmt.Errorf("%s: a data volume: %w", hv.Name(), machine.ErrUnsupported)
	}
	if spec.Cache == nil {
		return nil
	}
	if !caps.Attaches(machine.VolumeCache) {
		return fmt.Errorf("%s: a cache volume: %w", hv.Name(), machine.ErrUnsupported)
	}
	return machine.ValidateCacheKey(spec.Cache.Key)
}

// prepare has the hypervisor make the instance's disk and volumes, its cache
// volume cloned from its key's current generation. A generation removed
// while it was cloned (a save moved the key) is retried once with the new
// one.
func (d *Driver) prepare(ctx context.Context, inst *machine.Instance, hs *InstanceSpec, cache *machine.CacheVolume) error {
	if cache == nil {
		return d.hv.Prepare(ctx, *hs)
	}
	for attempt := 0; ; attempt++ {
		from, gen, err := d.cacheFrom(cache.Key)
		if err != nil {
			return err
		}
		inst.Cache = &machine.CacheVolume{Key: cache.Key, Bytes: cache.Bytes, Generation: gen}
		hs.Cache, hs.CacheFrom = inst.Cache, from
		err = d.hv.Prepare(ctx, *hs)
		if err == nil || gen == "" || attempt > 0 || !d.generationGone(gen) {
			return err
		}
		_ = d.hv.Destroy(ctx, *hs)
	}
}

func (d *Driver) Instance(ctx context.Context, name string) (machine.Instance, error) {
	if err := d.authorize(ctx); err != nil {
		return machine.Instance{}, err
	}
	return d.instanceIn(d.pool, name)
}

// instanceIn is pool's VM of a name, committed or not, or ErrNotFound: the
// driver's own pool's, or, for a forward the owner set, another's.
func (d *Driver) instanceIn(pool, name string) (machine.Instance, error) {
	if machine.ValidateName(name) != nil || machine.ValidatePool(pool) != nil {
		return machine.Instance{}, fmt.Errorf("instance %q: %w", name, machine.ErrNotFound)
	}
	id, err := os.ReadFile(filepath.Join(d.poolNamesDir(pool), name))
	if errors.Is(err, fs.ErrNotExist) {
		return machine.Instance{}, fmt.Errorf("instance %q: %w", name, machine.ErrNotFound)
	}
	if err != nil {
		return machine.Instance{}, err
	}
	rec, err := d.readRecord(strings.TrimSpace(string(id)))
	if err == nil && (rec.Pool != pool || rec.Name != name) {
		err = fmt.Errorf("instance %q: %w", name, machine.ErrNotFound)
	}
	return rec.Instance, err
}

func (d *Driver) Instances(ctx context.Context) ([]machine.Instance, error) {
	if err := d.authorize(ctx); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(d.instancesDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []machine.Instance
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if inst, err := d.readInstance(entry.Name()); err == nil {
			out = append(out, inst)
		}
	}
	slices.SortFunc(out, func(a, b machine.Instance) int {
		if c := a.Created.Compare(b.Created); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// Destroy ends the instance's shim if one holds it, then removes its disk and
// everything else of it, then its record, and last its name. A removal that
// fails partway leaves the record, so the instance is still listed and can be
// removed again, and a name is never taken twice. For a hypervisor that
// Chains, a VM another VM's record names as the one it was created from is
// refused, with machine.ErrInUse.
func (d *Driver) Destroy(ctx context.Context, inst machine.Instance) error {
	if err := d.authorizeInstance(ctx, inst); err != nil {
		return err
	}
	rec, err := d.readRecord(inst.ID)
	if errors.Is(err, machine.ErrNotFound) {
		// A record not written yet, or removed already: what a crash left.
		rec = instanceRecord{Instance: inst}
	} else if err != nil {
		return err
	}
	if d.hv.Chains() {
		if err := d.inUse(rec); err != nil {
			return err
		}
	}
	if shim, err := d.openShim(inst.ID); err == nil {
		_ = shim.kill(ctx)
	}
	dir := d.instanceDir(inst.ID)
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return d.release(inst)
	}
	// A boot holds the lock from its admission until its machine stops: a
	// shim still booting, with no shim.json yet, or a machine a process
	// booted itself. Its disk is not removed from under it, and no boot is
	// admitted while it is removed. Windows removes no file a process holds
	// open, so the lock goes last, and its directory once it is released.
	unlock, err := fsutil.TryLock(filepath.Join(dir, bootLockName))
	if errors.Is(err, fsutil.ErrLocked) {
		return fmt.Errorf("instance %s is being booted, by a start still waiting on its shim or by a process that runs it itself; remove it once that start has finished or given up, or that process has stopped it", inst.Name)
	}
	if err != nil {
		return err
	}
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	if err := waitShimExit(ctx, dir); err != nil {
		return fmt.Errorf("instance %s: %w", inst.Name, err)
	}
	hs, err := d.spec(rec)
	if err != nil {
		// A chain whose base is gone: its disks are removed all the same.
		hs = InstanceSpec{ID: rec.ID, Dir: d.machineDir(rec.ID), GuestOS: rec.GuestOS, Data: rec.Data, Cache: rec.Cache}
	}
	if err := d.hv.Destroy(ctx, hs); err != nil {
		return err
	}
	// The disks an interrupted upgrade left beside it.
	for _, other := range []string{nextDir, oldDir} {
		if _, err := os.Stat(filepath.Join(dir, other)); err == nil {
			if err := d.hv.Destroy(ctx, d.upgradeSpec(rec, other, nil)); err != nil {
				return err
			}
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == instanceFile || entry.Name() == bootLockName {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	unlock()
	locked = false
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return d.release(inst)
}

// shimExitWait bounds how long a removal waits for a shim whose machine
// has stopped to exit: its control server's shutdown alone may take 5 s.
const shimExitWait = 30 * time.Second

// waitShimExit waits for the shim of the instance in dir, if one still
// runs, to exit: its machine stopped (its boot lock is free) and it no
// longer publishes shim.json, yet it holds shim.log open until it exits,
// which Windows will not remove (vm#166).
func waitShimExit(ctx context.Context, dir string) error {
	deadline := time.Now().Add(shimExitWait)
	for {
		unlock, err := fsutil.TryLock(filepath.Join(dir, shimLockName))
		if err == nil {
			unlock()
			return nil
		}
		if !errors.Is(err, fsutil.ErrLocked) {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("its shim has not exited %s after its machine stopped", shimExitWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// inUse refuses a VM whose disk another VM's differences over, in any
// pool, since every pool's disks share the directory. A record that
// cannot be read is no answer, and refuses.
func (d *Driver) inUse(committed instanceRecord) error {
	entries, err := os.ReadDir(d.instancesDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || entry.Name() == committed.ID {
			continue
		}
		rec, err := d.readRecord(entry.Name())
		switch {
		case errors.Is(err, machine.ErrNotFound):
			// A directory with no record is one being made, whose disk may
			// already difference over this one's, or one being removed.
			// One older than staleClaim is what a crashed Create left, as
			// a name's claim is, and holds nothing.
			from, err := os.ReadFile(d.fromFile(entry.Name()))
			if err != nil || string(from) != committed.ID {
				break
			}
			if info, err := os.Stat(d.fromFile(entry.Name())); err == nil && time.Since(info.ModTime()) < staleClaim {
				return fmt.Errorf("instance %s: a VM is being created from it in %s; try again once it is: %w", committed.Name, d.instanceDir(entry.Name()), machine.ErrInUse)
			}
		case errors.Is(err, errInstalling):
			// An install's disk differences over no other.
		case err != nil:
			return err
		case rec.FromID == committed.ID:
			return fmt.Errorf("instance %s: %s was created from it, and its disk differences over this one's; remove that one first: %w", committed.Name, rec.Name, machine.ErrInUse)
		case rec.Upgrading != nil && rec.Upgrading.FromID == committed.ID:
			return fmt.Errorf("instance %s: %s is being upgraded to a copy of it; finish or remove that one first: %w", committed.Name, rec.Name, machine.ErrInUse)
		}
	}
	return nil
}

// release gives up an instance's name, if it still names the instance.
func (d *Driver) release(inst machine.Instance) error {
	path := filepath.Join(d.namesDir(), inst.Name)
	if id, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(id)) == inst.ID {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (d *Driver) Boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	if err := d.authorizeInstance(ctx, inst); err != nil {
		return nil, err
	}
	if shim, err := d.openShim(inst.ID); err == nil && shim.answers(ctx) {
		if paused, err := shim.paused(ctx); err != nil || paused {
			if err == nil {
				err = fmt.Errorf("instance %s: %w", inst.Name, machine.ErrPaused)
			}
			return nil, err
		}
	}
	return d.boot(ctx, inst, opts)
}

// boot boots the instance in this process, once admit has admitted it.
func (d *Driver) boot(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (VM, error) {
	if opts.GUI && !d.hv.Capabilities().Display {
		return nil, fmt.Errorf("%s has no display to show: %w", d.hv.Name(), machine.ErrUnsupported)
	}
	rec, err := d.runnable(inst)
	if err != nil {
		return nil, err
	}
	hs, err := d.spec(rec)
	if err != nil {
		return nil, err
	}
	title := opts.Title
	if title == "" {
		title = "disco-vm: " + inst.Name
	}
	release, err := d.admit(rec)
	if err != nil {
		return nil, err
	}
	m, err := d.hv.Boot(ctx, hs, BootOptions{CPUs: inst.CPUs, Memory: inst.Memory, GUI: opts.GUI, Title: title, Console: opts.Console})
	if err != nil {
		release()
		return nil, err
	}
	return admitted(m, release), nil
}

// Commit freezes the stopped VM in place: the hypervisor removes its volumes
// and what only a running VM needs, and its record drops them, so its disk
// is what VMs are created from. Nothing marks it committed: that is the
// caller's to record. A hypervisor that does not report
// Capabilities.Commit is refused, and the VM left as it was.
func (d *Driver) Commit(ctx context.Context, inst machine.Instance) (machine.Instance, error) {
	if err := d.authorizeInstance(ctx, inst); err != nil {
		return machine.Instance{}, err
	}
	if !d.hv.Capabilities().Commit {
		return machine.Instance{}, fmt.Errorf("%s cannot commit a VM: %w", d.hv.Name(), machine.ErrUnsupported)
	}
	rec, err := d.readPool(inst.ID)
	if err == nil {
		err = rec.whole()
	}
	if err != nil {
		return machine.Instance{}, err
	}
	if shim, err := d.openShim(inst.ID); err == nil && shim.status(ctx) == nil {
		return machine.Instance{}, fmt.Errorf("instance %s is running; stop it first", inst.Name)
	}
	hs, err := d.spec(rec)
	if err != nil {
		return machine.Instance{}, err
	}
	if err := d.hv.Commit(ctx, hs); err != nil {
		return machine.Instance{}, err
	}
	rec.Data, rec.Cache = nil, nil
	if err := d.writeRecord(rec); err != nil {
		return machine.Instance{}, err
	}
	return rec.Instance, nil
}

// Listen is the hypervisor's address in the guest.
func (d *Driver) Listen(ctx context.Context, inst machine.Instance) (string, error) {
	if err := d.authorizeInstance(ctx, inst); err != nil {
		return "", err
	}
	rec, err := d.runnable(inst)
	if err != nil {
		return "", err
	}
	hs, err := d.spec(rec)
	if err != nil {
		return "", err
	}
	listen, _, err := d.hv.Service(hs)
	return listen, err
}

// Reach is ErrUnsupported: the driver holds no pool's boundary
// (Capabilities.Members), so no pool of it has a host (ADR 26-12-01-532 §4).
func (d *Driver) Reach(context.Context, machine.Instance) (machine.Reach, error) {
	return machine.Reach{}, fmt.Errorf("%s: a pool with a host: %w", d.Name(), machine.ErrUnsupported)
}

// RevokeCredential is ErrUnsupported: the driver mints no credential.
func (d *Driver) RevokeCredential(context.Context, string) error {
	return fmt.Errorf("%s: no credential to revoke: %w", d.Name(), machine.ErrUnsupported)
}

// Service is the URL the instance's shim serves its service at while it
// runs (listenService): both scopes' where the guests share the host's
// loopback, and otherwise the pool's, and the ingress's unless it was asked
// off (urlCapabilities).
func (d *Driver) Service(ctx context.Context, inst machine.Instance) (machine.Service, error) {
	if err := d.authorizeInstance(ctx, inst); err != nil {
		return machine.Service{}, err
	}
	rec, err := d.runnable(inst)
	if err != nil {
		return machine.Service{}, err
	}
	var service machine.Service
	shim, err := d.openShim(inst.ID)
	if err != nil || shim.status(ctx) != nil {
		return service, fmt.Errorf("instance %s: %w", inst.Name, machine.ErrNotRunning)
	}
	url := shim.state.ServiceURL
	if url == "" && shim.state.Service != "" && d.hv.SharesLoopback() {
		// A shim from before ServiceURL serves a loopback port alone.
		url = "http://" + shim.state.Service
	}
	if url == "" {
		if shim.state.Service != "" {
			return service, fmt.Errorf("instance %s: its shim serves its service on a loopback port, which this build gives no scope; stop and start it: %w", inst.Name, machine.ErrStale)
		}
		return service, fmt.Errorf("instance %s: %w", inst.Name, machine.ErrNotRunning)
	}
	service.PoolURL = url
	if !rec.NoIngress {
		service.IngressURL = url
	}
	return service, nil
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// checkForwards refuses forwards of the VM name, in pool, that make no
// sense: each goes to exactly one of an absolute host socket, or another
// instance, of pool or of the valid pool it names, and its agent's or
// service's port, and no port is forwarded twice.
// The engine checks the same before it asks, but a driver may be called
// without one (a served driver's server, pkg/machine/served), so it refuses
// them itself.
func checkForwards(name, pool string, forwards []machine.Forward) error {
	ports := map[uint32]bool{}
	for _, f := range forwards {
		switch {
		case f.Port == 0:
			return errors.New("a forward needs a port")
		case f.Socket != "" && f.Peer():
			return fmt.Errorf("port %d forwards to both a socket and instance %s", f.Port, f.Instance)
		case f.Peer() && machine.ValidateName(f.Instance) != nil:
			return fmt.Errorf("port %d forwards to %q, which is not an instance name", f.Port, f.Instance)
		case f.Peer() && machine.ValidatePool(cmp.Or(f.Pool, pool)) != nil:
			return fmt.Errorf("port %d forwards to instance %s of %q, which is not a pool name", f.Port, f.Instance, f.Pool)
		case f.Peer() && f.Instance == name && !machine.OtherPool(f.Pool, pool):
			return fmt.Errorf("port %d forwards to the instance itself", f.Port)
		case !f.Peer() && f.Pool != "":
			return fmt.Errorf("port %d names the pool of no instance", f.Port)
		case f.Peer() && !guest.DialablePort(f.InstancePort):
			return fmt.Errorf("port %d forwards to port %d of instance %s, and a peer is reached at its agent's port or its service's alone: %w", f.Port, f.InstancePort, f.Instance, machine.ErrUnsupported)
		case !f.Peer() && f.InstancePort != 0:
			return fmt.Errorf("port %d names a port of no instance", f.Port)
		case !f.Peer() && !filepath.IsAbs(f.Socket):
			return fmt.Errorf("port %d forwards to %q, which is not an absolute path", f.Port, f.Socket)
		case ports[f.Port]:
			return fmt.Errorf("port %d is forwarded twice", f.Port)
		}
		ports[f.Port] = true
	}
	return nil
}

// SetEgress returns ErrUnsupported because a local VM’s network is set at boot.
func (*Driver) SetEgress(context.Context, machine.Instance, machine.Egress) (machine.Egress, error) {
	return machine.Egress{}, machine.ErrUnsupported
}
