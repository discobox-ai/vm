package served_test

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/fake"
	"github.com/discobox-ai/vm/pkg/machine/internal/execcopy"
	"github.com/discobox-ai/vm/pkg/machine/local"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
	"github.com/discobox-ai/vm/pkg/machine/served"
)

// agent is the disco-vm binary a fake guest runs, built once.
func agent(t *testing.T) string {
	t.Helper()
	if bin := os.Getenv("DISCO_VM_TEST_BINARY"); bin != "" {
		return bin
	}
	bin := filepath.Join(t.TempDir(), "disco-vm")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../../cmd/disco-vm")
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		t.Fatal(err)
	}
	return bin
}

// fakeDriver is a fake local driver of pool in dir, whose shims are bin's.
func fakeDriver(t *testing.T, bin, dir, pool string) machine.Driver {
	t.Helper()
	driver, err := local.New(machine.Config{
		Pool:         pool,
		Dir:          dir,
		ShimCommand:  []string{bin, "--root", dir, "--pool", pool, "--driver", "fake", "shim"},
		DriverConfig: json.RawMessage("{}"),
	}, &fake.Hypervisor{Agent: bin, BaseName: "stock"})
	if err != nil {
		t.Fatal(err)
	}
	return driver
}

// serve serves driver under opts on a loopback listener, and returns a
// dialer of a new stream to it.
func serve(t *testing.T, driver machine.Driver, opts served.Options) func(context.Context) (net.Conn, error) {
	t.Helper()
	h, err := served.Handler(driver, opts)
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", l.Addr().String())
	}
}

func client(t *testing.T, dial func(context.Context) (net.Conn, error), version string) *served.Driver {
	t.Helper()
	d, err := served.New(t.Context(), served.Config{Dial: dial, Version: version})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Everything allowed, the client passes the conformance suite against a
// fake served to it: every call it makes crosses the stream, and every
// machine it boots is the server's.
func TestConformance(t *testing.T) {
	bin := agent(t)
	dir := t.TempDir()
	server := fakeDriver(t, bin, dir, "served")
	dial := serve(t, server, served.Options{
		Version: "v1", Allow: served.Ops, Fields: served.Fields,
	})
	machinetest.Run(t, client(t, dial, "v1"), machinetest.Config{
		Timeout:    30 * time.Second,
		ScratchDir: "/scratch",
		GuestAgent: bin,
		// The size crosses the stream, and the server's fake boots at it.
		CPUs:   3,
		Memory: 3 << 30,
		Size: func(ctx context.Context, inst machine.Instance) (int, uint64, error) {
			return fake.Size(ctx, server, inst)
		},
		// The server's fake pauses it, as a provider would.
		Pause:     func(ctx context.Context, inst machine.Instance) error { return fake.Pause(ctx, server, inst) },
		HostGuest: "a fake guest is a process on this host, on its network and its mounts",
		// A fake guest is a host process, on the host's clock.
		PauseHold: 2 * time.Second,
	})
}

// A client of another version is refused, naming both, when it is made and
// on any call after.
func TestVersionMismatchIsRefused(t *testing.T) {
	dial := serve(t, fakeDriver(t, "/nonexistent", t.TempDir(), "p"), served.Options{
		Version: "v2", Allow: served.Ops,
	})
	_, err := served.New(t.Context(), served.Config{Dial: dial, Version: "v1"})
	ve, ok := errors.AsType[*served.VersionError](err)
	if !ok || !errors.Is(err, served.ErrVersion) || ve.Server != "v2" || ve.Client != "v1" {
		t.Fatalf("a v1 client of a v2 server: %v, want a version error naming both", err)
	}
	if !strings.Contains(err.Error(), "v1") || !strings.Contains(err.Error(), "v2") {
		t.Fatalf("%q names neither version", err)
	}
	// Any route, with no version or another.
	for _, version := range []string{"", "v1"} {
		if status := raw(t, dial, http.MethodGet, "/v1/vms", version, nil); status != http.StatusPreconditionFailed {
			t.Fatalf("list with version %q: %d, want refused", version, status)
		}
	}
}

// Every call the allow-list does not list is refused, and so is a create
// field it does not list, or that the protocol does not know; capabilities
// are narrowed to what is allowed.
func TestAllowListRefuses(t *testing.T) {
	ctx := t.Context()
	bin := agent(t)
	driver := fakeDriver(t, bin, t.TempDir(), "p")
	dial := serve(t, driver, served.Options{
		Version: "v1",
		Allow:   []served.Op{served.OpCapabilities, served.OpCreate, served.OpGet, served.OpList, served.OpStart, served.OpState, served.OpStop, served.OpRemove, served.OpInfo},
		Fields:  []served.Field{served.FieldCPUs},
	})
	c := client(t, dial, "v1")

	caps := c.Capabilities()
	if caps.Commit || caps.Pause || caps.Ports || len(caps.Install) > 0 || caps.Keys.Mode != machine.KeysNone {
		t.Fatalf("capabilities %+v, want commit, pause, ports, volumes, install, and keys narrowed away", caps)
	}

	inst, err := c.Create(ctx, machine.InstanceSpec{Name: "allowed", CPUs: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = driver.Destroy(context.Background(), inst) })

	for name, spec := range map[string]machine.InstanceSpec{
		"memory":  {Name: "refused", Memory: 1 << 30},
		"from":    {Name: "refused", From: &inst},
		"forward": {Name: "refused", Forwards: []machine.Forward{{Port: 9, Instance: "allowed", InstancePort: guest.AgentPort}}},
	} {
		if _, err := c.Create(ctx, spec); !errors.Is(err, served.ErrRefused) {
			t.Fatalf("create with %s: %v, want ErrRefused", name, err)
		}
	}
	if status := raw(t, dial, http.MethodPost, "/v1/vms", "v1", []byte(`{"name":"refused","cache":{"key":"k"}}`)); status != http.StatusForbidden {
		t.Fatalf("create with a field the protocol does not know: %d, want refused", status)
	}
	if _, err := c.Instance(ctx, "refused"); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("a refused create made %v", err)
	}

	if _, err := c.Commit(ctx, inst); !errors.Is(err, served.ErrRefused) {
		t.Fatalf("commit: %v, want ErrRefused", err)
	}
	if _, err := c.Service(ctx, inst); !errors.Is(err, served.ErrRefused) {
		t.Fatalf("service: %v, want ErrRefused", err)
	}

	m, err := c.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Info(ctx); err != nil {
		t.Fatalf("info, allowed: %v", err)
	}
	if _, err := m.Exec(ctx, machine.ExecRequest{Argv: []string{"true"}}); !errors.Is(err, served.ErrRefused) {
		t.Fatalf("exec: %v, want ErrRefused", err)
	}
	// Copy refused and exec refused too, there is no way to copy.
	if err := m.CopyTo(ctx, "/scratch", bytes.NewReader(nil)); !errors.Is(err, served.ErrRefused) {
		t.Fatalf("copy: %v, want ErrRefused", err)
	}
	if _, err := m.CopyFrom(ctx, "/etc"); !errors.Is(err, served.ErrRefused) {
		t.Fatalf("copy out: %v, want ErrRefused", err)
	}
	// The server refuses them itself, to a client that asks anyway.
	for _, req := range []string{
		"POST /v1/exec HTTP/1.1\r\nHost: guest\r\nContent-Length: 17\r\n\r\n{\"argv\":[\"true\"]}",
		"GET /v1/files?path=/etc HTTP/1.1\r\nHost: guest\r\n\r\n",
		"GET /v1/anything HTTP/1.1\r\nHost: guest\r\n\r\n",
	} {
		if status := rawGuest(t, dial, "allowed", req); status != http.StatusForbidden {
			t.Fatalf("%q through the guest's upgrade: %d, want refused", req, status)
		}
	}
	if _, err := m.Dial(ctx, guest.AgentPort); !errors.Is(err, served.ErrRefused) {
		t.Fatalf("dial: %v, want ErrRefused", err)
	}
	if err := m.Pause(ctx); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("pause: %v, want it refused as unsupported", err)
	}
	if status := raw(t, dial, http.MethodPost, "/v1/vms/allowed/pause", "v1", nil); status != http.StatusForbidden {
		t.Fatalf("pause, asked anyway: %d, want refused", status)
	}
	if state, err := c.State(ctx, inst); err != nil || state != machine.StateRunning {
		t.Fatalf("a VM refused a pause: %q, %v; want running", state, err)
	}
	if _, err := c.Install(ctx, machine.InstallSpec{}, "x"); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("install: %v, want it never served", err)
	}
	if _, err := c.IssueKey(ctx, machine.IssueRequest{Name: "k"}); !errors.Is(err, machine.ErrNoKey) {
		t.Fatalf("issue a key: %v, want it never served", err)
	}
	if err := (&engine.Booted{Machine: m}).Shutdown(ctx, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := c.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
}

// execCopies is a driver with no file-copy API of its own, as boxd's is:
// its machines copy over their Exec. copies counts the copies asked of them.
type execCopies struct {
	machine.Driver
	copies *atomic.Int32
}

func (d execCopies) Start(ctx context.Context, inst machine.Instance, opts machine.BootOptions) (machine.Machine, error) {
	m, err := d.Driver.Start(ctx, inst, opts)
	if err != nil {
		return nil, err
	}
	return execCopied{m, d.copies}, nil
}

func (d execCopies) Attach(ctx context.Context, inst machine.Instance) (machine.Machine, error) {
	m, err := d.Driver.Attach(ctx, inst)
	if err != nil {
		return nil, err
	}
	return execCopied{m, d.copies}, nil
}

type execCopied struct {
	machine.Machine
	copies *atomic.Int32
}

func (m execCopied) CopyTo(ctx context.Context, dir string, tarStream io.Reader) error {
	m.copies.Add(1)
	return execcopy.CopyTo(ctx, m.Machine, dir, tarStream)
}

func (m execCopied) CopyFrom(ctx context.Context, path string) (io.ReadCloser, error) {
	m.copies.Add(1)
	return execcopy.CopyFrom(ctx, m.Machine, path)
}

// A client whose server allows copy or exec copies, and the other alone is
// enough (ADR 26-12-16-612 §6): with copy, the served driver copies, over
// its own exec where that is how it copies, whatever the allow-list says of
// exec; with exec alone, the client copies over the server's.
func TestCopyNeedsCopyOrExec(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake's guests run on the host, and the exec copy needs a linux guest")
	}
	bin := agent(t)
	for name, tc := range map[string]struct {
		op     served.Op
		server int32
	}{
		"copy": {served.OpCopy, 2},
		"exec": {served.OpExec, 0},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			copies := &atomic.Int32{}
			dial := serve(t, execCopies{fakeDriver(t, bin, t.TempDir(), "p"), copies}, served.Options{
				Version: "v1",
				Allow:   []served.Op{served.OpCapabilities, served.OpCreate, served.OpStart, served.OpState, served.OpStop, served.OpRemove, tc.op},
			})
			c := client(t, dial, "v1")
			inst, err := c.Create(ctx, machine.InstanceSpec{Name: "copied"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Destroy(context.Background(), inst) })
			m, err := c.Start(ctx, inst, machine.BootOptions{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = m.Kill(context.Background()) })

			var in bytes.Buffer
			tw := tar.NewWriter(&in)
			if err := tw.WriteHeader(&tar.Header{Name: "f", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			_, _ = tw.Write([]byte("x"))
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			// The fake's processes are the host's, so the guest's path is a
			// directory of the test's.
			dir := t.TempDir()
			if err := m.CopyTo(ctx, dir, &in); err != nil {
				t.Fatalf("copy in: %v", err)
			}
			rc, err := m.CopyFrom(ctx, filepath.Join(dir, "f"))
			if err != nil {
				t.Fatalf("copy out: %v", err)
			}
			defer rc.Close()
			tr := tar.NewReader(rc)
			if _, err := tr.Next(); err != nil {
				t.Fatal(err)
			}
			if b, err := io.ReadAll(tr); err != nil || string(b) != "x" {
				t.Fatalf("copied out %q, %v", b, err)
			}
			if got := copies.Load(); got != tc.server {
				t.Errorf("the served driver made %d copies, want %d", got, tc.server)
			}
		})
	}
}

// The embedder's hook sees every create's spec, its From found in the
// pool, and changes it or refuses it.
func TestCreateHook(t *testing.T) {
	ctx := t.Context()
	driver := fakeDriver(t, "/nonexistent", t.TempDir(), "p")
	dial := serve(t, driver, served.Options{
		Version: "v1",
		Allow:   []served.Op{served.OpCapabilities, served.OpCreate, served.OpRemove},
		Fields:  []served.Field{served.FieldMemory},
		Create: func(_ context.Context, spec *machine.InstanceSpec) error {
			if spec.Memory > 1<<30 {
				return errors.New("over the provider's bounds")
			}
			spec.CPUs = 3
			return nil
		},
	})
	c := client(t, dial, "v1")
	if _, err := c.Create(ctx, machine.InstanceSpec{Name: "big", Memory: 2 << 30}); err == nil || !strings.Contains(err.Error(), "bounds") {
		t.Fatalf("a create the hook refuses: %v", err)
	}
	inst, err := c.Create(ctx, machine.InstanceSpec{Name: "small", Memory: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Destroy(context.Background(), inst) })
	if inst.CPUs != 3 {
		t.Fatalf("created %+v, want the hook's 3 CPUs", inst)
	}
}

// A client reaches only its pool's VMs: another pool's, in the same
// directory, are neither listed, found, nor removed, and an ID is never
// taken for a name.
func TestScope(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	other := fakeDriver(t, "/nonexistent", dir, "other")
	theirs, err := other.Create(ctx, machine.InstanceSpec{Name: "theirs"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Destroy(context.Background(), theirs) })
	dial := serve(t, fakeDriver(t, "/nonexistent", dir, "mine"), served.Options{
		Version: "v1", Allow: served.Ops, Fields: served.Fields,
	})
	c := client(t, dial, "v1")
	if all, err := c.Instances(ctx); err != nil || len(all) != 0 {
		t.Fatalf("list: %v, %v, want none of another pool's", all, err)
	}
	for _, name := range []string{"theirs", theirs.ID, "../" + theirs.ID} {
		if _, err := c.Instance(ctx, name); !errors.Is(err, machine.ErrNotFound) {
			t.Fatalf("find %q: %v, want ErrNotFound", name, err)
		}
	}
	if err := c.Destroy(ctx, theirs); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Instance(ctx, "theirs"); err != nil {
		t.Fatalf("another pool's VM, after the client removed it by its instance: %v", err)
	}
	if _, err := c.Create(ctx, machine.InstanceSpec{Name: "mine", From: &theirs}); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("create from another pool's VM: %v, want ErrNotFound", err)
	}
}

// An embedder lists only operations and fields there are.
func TestHandlerRefusesWhatIsNot(t *testing.T) {
	driver := fakeDriver(t, "/nonexistent", t.TempDir(), "p")
	for _, opts := range []served.Options{
		{Allow: served.Ops},
		{Version: "v1", Allow: []served.Op{"install"}},
		{Version: "v1", Fields: []served.Field{"cache"}},
	} {
		if _, err := served.Handler(driver, opts); err == nil {
			t.Fatalf("handler of %+v made", opts)
		}
	}
}

// raw makes one request on a stream of its own, as a client of any
// version, and returns its status.
func raw(t *testing.T, dial func(context.Context) (net.Conn, error), method, path, version string, body []byte) int {
	t.Helper()
	hc := &http.Client{Transport: &http.Transport{
		DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
		DisableKeepAlives: true,
	}}
	req, err := http.NewRequestWithContext(t.Context(), method, "http://served"+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if version != "" {
		req.Header.Set(served.VersionHeader, version)
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// rawGuest upgrades a stream to the VM's guest operations, sends req in the
// agent's protocol, and returns its status.
func rawGuest(t *testing.T, dial func(context.Context) (net.Conn, error), name, req string) int {
	t.Helper()
	conn, err := dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.WriteString(conn, "GET /v1/vms/"+name+"/guest HTTP/1.1\r\nHost: served\r\n"+served.VersionHeader+": v1\r\nConnection: Upgrade\r\nUpgrade: disco-vm-guest\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %s", resp.Status)
	}
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	inner, err := http.ReadResponse(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = inner.Body.Close()
	return inner.StatusCode
}

// A client allowed forwards is checked on the server as its engine would
// check it, and a forward to a host socket or one that names a pool is
// never served; the embedder's hook may set either, as discobox's server
// sets a sandbox's one forward to its pool machine.
func TestForwardsAreCheckedOnTheServer(t *testing.T) {
	ctx := t.Context()
	driver := fakeDriver(t, "/nonexistent", t.TempDir(), "p")
	hostSocket := filepath.Join(t.TempDir(), "host.sock")
	dial := serve(t, driver, served.Options{
		Version: "v1",
		Allow:   []served.Op{served.OpCapabilities, served.OpCreate, served.OpRemove},
		Fields:  []served.Field{served.FieldForwards},
		Create: func(_ context.Context, spec *machine.InstanceSpec) error {
			spec.Forwards = append(spec.Forwards,
				machine.Forward{Port: 9001, Socket: hostSocket},
				machine.Forward{Port: 9002, Pool: "provider", Instance: "pool-a", InstancePort: guest.ServicePort})
			return nil
		},
	})
	c := client(t, dial, "v1")
	for name, c2 := range map[string]struct {
		fwd  machine.Forward
		want error
	}{
		"a host socket":           {machine.Forward{Port: 9000, Socket: "/var/run/docker.sock"}, served.ErrRefused},
		"another pool's instance": {machine.Forward{Port: 9000, Pool: "provider", Instance: "pool-a", InstancePort: guest.ServicePort}, machine.ErrUnsupported},
		"its own pool, named":     {machine.Forward{Port: 9000, Pool: "p", Instance: "peer", InstancePort: guest.AgentPort}, machine.ErrUnsupported},
		"no target":               {machine.Forward{Port: 9000}, served.ErrRefused},
		"a peer's other port":     {machine.Forward{Port: 9000, Instance: "peer", InstancePort: 22}, machine.ErrUnsupported},
	} {
		if _, err := c.Create(ctx, machine.InstanceSpec{Name: "fwd", Forwards: []machine.Forward{c2.fwd}}); !errors.Is(err, c2.want) {
			t.Fatalf("a forward to %s: %v, want %v", name, err, c2.want)
		}
	}
	if _, err := c.Create(ctx, machine.InstanceSpec{Name: "fwd", Forwards: []machine.Forward{{Port: 9000, Instance: "fwd", InstancePort: guest.AgentPort}}}); err == nil || !strings.Contains(err.Error(), "itself") {
		t.Fatalf("a forward to itself: %v, want it refused", err)
	}
	inst, err := c.Create(ctx, machine.InstanceSpec{Name: "fwd", Forwards: []machine.Forward{{Port: 9000, Instance: "peer", InstancePort: guest.AgentPort}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Destroy(context.Background(), inst) })
	if len(inst.Forwards) != 3 || inst.Forwards[1].Socket != hostSocket || inst.Forwards[2].Pool != "provider" {
		t.Fatalf("created %+v, want the peer forward, and the hook's socket and its forward to another pool", inst.Forwards)
	}
}

// A client's From of another pool is refused, even where the served pool has
// a VM of its name; the embedder's hook may set one, as discobox's server
// makes a darwin pool's sandboxes from its own base VM, and the client sees
// where it came from.
func TestOnlyTheHookReachesAnotherPool(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	server := fakeDriver(t, "/nonexistent", dir, "server")
	b, err := server.Create(ctx, machine.InstanceSpec{Name: "base"})
	if err != nil {
		t.Fatal(err)
	}
	base, err := server.Commit(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	mine := fakeDriver(t, "/nonexistent", dir, "mine")
	if _, err := mine.Create(ctx, machine.InstanceSpec{Name: "base"}); err != nil {
		t.Fatal(err)
	}
	dial := serve(t, mine, served.Options{
		Version: "v1", Allow: served.Ops, Fields: served.Fields,
		Create: func(_ context.Context, spec *machine.InstanceSpec) error {
			if spec.From == nil {
				spec.From = &base
			}
			return nil
		},
	})
	c := client(t, dial, "v1")
	if caps, err := c.Capabilities(), c.Check(ctx); err != nil || caps.AcrossPools {
		t.Fatalf("a served driver reports AcrossPools %t: %v", caps.AcrossPools, err)
	}
	if _, err := c.Create(ctx, machine.InstanceSpec{Name: "copy", From: &base}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a client's From of another pool, its name the served pool's too: %v, want ErrUnsupported", err)
	}
	inst, err := c.Create(ctx, machine.InstanceSpec{Name: "sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	if inst.Pool != "mine" || inst.From != "base" || inst.FromPool != "server" {
		t.Fatalf("a VM the hook made from another pool's: %+v", inst)
	}
	if all, err := c.Instances(ctx); err != nil || len(all) != 2 {
		t.Fatalf("the pool's VMs: %+v, %v; want its base and the sandbox alone", all, err)
	}
}

// The client reports the driver's URL reach as its own, refuses a strict
// request it cannot meet before it asks, and sends a request only of a URL
// the driver gives or withholds as asked, which needs FieldURLs: a request a
// fixed reach already meets crosses nothing.
func TestURLRequests(t *testing.T) {
	ctx := t.Context()
	bin := agent(t)
	driver := fakeDriver(t, bin, t.TempDir(), "p")
	dial := serve(t, driver, served.Options{
		Version: "v1", Allow: []served.Op{served.OpCapabilities, served.OpCreate, served.OpGet, served.OpRemove},
	})
	c := client(t, dial, "v1")
	if got, want := c.Capabilities().URLs, driver.Capabilities().URLs; got != want {
		t.Fatalf("the client reports URL reach %+v, want the driver's %+v", got, want)
	}
	if _, err := c.Create(ctx, machine.InstanceSpec{Name: "kept", URLs: machine.URLRequests{Pool: machine.URLRequest{Mode: machine.URLOff, Strict: true}}}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a strict pool URL off of a driver that always gives one: %v, want ErrUnsupported", err)
	}
	// The fake always gives an ingress URL, so asking it on is met, and not
	// sent, though FieldURLs is not listed.
	inst, err := c.Create(ctx, machine.InstanceSpec{Name: "ingress", URLs: machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOn, Strict: true}}})
	if err != nil {
		t.Fatalf("a strict ingress URL on of a driver that always gives one: %v", err)
	}
	t.Cleanup(func() { _ = driver.Destroy(context.Background(), inst) })
	if status := raw(t, dial, http.MethodPost, "/v1/vms", "v1", []byte(`{"name":"refused","urls":{"ingress":{"mode":"off"}}}`)); status != http.StatusForbidden {
		t.Fatalf("a create carrying URL requests with FieldURLs not listed: %d, want refused", status)
	}
}

// optionalIngress is a driver whose ingress URL is given or withheld as
// asked, as boxd's is: it records the URL requests each create reaches it with.
type optionalIngress struct {
	machine.Driver
	asked []machine.URLRequests
}

func (d *optionalIngress) Capabilities() machine.Capabilities {
	caps := d.Driver.Capabilities()
	caps.URLs.Ingress = machine.URLOptional
	return caps
}

func (d *optionalIngress) Create(ctx context.Context, spec machine.InstanceSpec) (machine.Instance, error) {
	d.asked = append(d.asked, spec.URLs)
	spec.URLs.Ingress = machine.URLRequest{}
	return d.Driver.Create(ctx, spec)
}

// A request of an optional URL crosses only where FieldURLs is listed:
// unlisted, a non-strict one leaves the driver's default and a strict one is
// refused on the client with ErrUnsupported; listed, it reaches the driver;
// and the embedder's hook forces one whatever the client asks.
func TestOptionalURLRequests(t *testing.T) {
	ctx := t.Context()
	bin := agent(t)
	off := machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOff, Strict: true}}
	on := machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOn}}
	ops := []served.Op{served.OpCapabilities, served.OpCreate, served.OpGet, served.OpRemove}

	unlisted := &optionalIngress{Driver: fakeDriver(t, bin, t.TempDir(), "p")}
	c := client(t, serve(t, unlisted, served.Options{Version: "v1", Allow: ops}), "v1")
	inst, err := c.Create(ctx, machine.InstanceSpec{Name: "lax", URLs: on})
	if err != nil {
		t.Fatalf("a non-strict request, FieldURLs unlisted: %v", err)
	}
	t.Cleanup(func() { _ = unlisted.Destroy(context.Background(), inst) })
	if _, err := c.Create(ctx, machine.InstanceSpec{Name: "strict", URLs: off}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a strict request, FieldURLs unlisted: %v, want ErrUnsupported", err)
	}
	if len(unlisted.asked) != 1 || unlisted.asked[0] != (machine.URLRequests{}) {
		t.Fatalf("FieldURLs unlisted, the driver was asked %+v, want one create with the default", unlisted.asked)
	}

	listed := &optionalIngress{Driver: fakeDriver(t, bin, t.TempDir(), "p")}
	c = client(t, serve(t, listed, served.Options{Version: "v1", Allow: ops, Fields: []served.Field{served.FieldURLs}}), "v1")
	if inst, err = c.Create(ctx, machine.InstanceSpec{Name: "asked", URLs: off}); err != nil {
		t.Fatalf("a strict request, FieldURLs listed: %v", err)
	}
	t.Cleanup(func() { _ = listed.Destroy(context.Background(), inst) })
	if len(listed.asked) != 1 || listed.asked[0] != off {
		t.Fatalf("FieldURLs listed, the driver was asked %+v, want %+v", listed.asked, off)
	}

	forced := &optionalIngress{Driver: fakeDriver(t, bin, t.TempDir(), "p")}
	c = client(t, serve(t, forced, served.Options{Version: "v1", Allow: ops, Fields: []served.Field{served.FieldURLs},
		Create: func(_ context.Context, spec *machine.InstanceSpec) error { spec.URLs.Ingress = off.Ingress; return nil }}), "v1")
	if inst, err = c.Create(ctx, machine.InstanceSpec{Name: "forced", URLs: on}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = forced.Destroy(context.Background(), inst) })
	if len(forced.asked) != 1 || forced.asked[0] != off {
		t.Fatalf("the hook forced the ingress URL off, and the driver was asked %+v", forced.asked)
	}
}

// checkedCap is a driver that learns a cap from its provider at Check, as
// boxd learns its org's machine limit.
type checkedCap struct {
	machine.Driver
	checked atomic.Bool
}

func (d *checkedCap) Check(ctx context.Context) error {
	d.checked.Store(true)
	return d.Driver.Check(ctx)
}

func (d *checkedCap) Capabilities() machine.Capabilities {
	caps := d.Driver.Capabilities()
	if d.checked.Load() {
		caps.MaxMachines = map[machine.OS]int{machine.Linux: 7}
	}
	return caps
}

// A client's capabilities are read again after its Check, so a cap the
// served driver learns there reaches it.
func TestCheckReadsCapabilitiesAgain(t *testing.T) {
	driver := &checkedCap{Driver: fakeDriver(t, agent(t), t.TempDir(), "p")}
	c := client(t, serve(t, driver, served.Options{Version: "v1", Allow: []served.Op{served.OpCapabilities}}), "v1")
	if caps := c.Capabilities(); caps.MaxMachines != nil {
		t.Fatalf("MaxMachines before Check: %v, want none", caps.MaxMachines)
	}
	if err := c.Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := c.Capabilities().MaxMachines[machine.Linux]; got != 7 {
		t.Fatalf("MaxMachines[linux] after Check = %d, want the served driver's, 7", got)
	}
}

// killLimited is a driver that reports a Capabilities.KillLimit.
type killLimited struct{ machine.Driver }

func (d *killLimited) Capabilities() machine.Capabilities {
	caps := d.Driver.Capabilities()
	caps.KillLimit = 11 * time.Minute
	return caps
}

// A client reports the served driver's KillLimit, so an engine on the client
// waits as long for a kill as one beside the driver does (vm#385).
func TestClientReportsTheKillLimit(t *testing.T) {
	driver := &killLimited{Driver: fakeDriver(t, agent(t), t.TempDir(), "p")}
	c := client(t, serve(t, driver, served.Options{Version: "v1", Allow: []served.Op{served.OpCapabilities}}), "v1")
	if got := c.Capabilities().KillLimit; got != 11*time.Minute {
		t.Fatalf("KillLimit = %s, want the served driver's, 11m0s", got)
	}
}

// inMachine is a driver that reports Capabilities.InMachine.
type inMachine struct{ machine.Driver }

func (d *inMachine) Capabilities() machine.Capabilities {
	caps := d.Driver.Capabilities()
	caps.InMachine = true
	return caps
}

// A client reports whether the served driver's machines can run it on their
// own token.
func TestClientReportsInMachine(t *testing.T) {
	for _, want := range []bool{false, true} {
		driver := fakeDriver(t, agent(t), t.TempDir(), "p")
		if want {
			driver = &inMachine{Driver: driver}
		}
		c := client(t, serve(t, driver, served.Options{Version: "v1", Allow: []served.Op{served.OpCapabilities}}), "v1")
		if got := c.Capabilities().InMachine; got != want {
			t.Errorf("InMachine = %v, want the served driver's, %v", got, want)
		}
	}
}

// A create asked to start runs the VM on the server when OpStart allows a
// start, and is refused, making nothing, where it does not; a window is
// refused on the client, as Start refuses one.
func TestCreateStartedNeedsStart(t *testing.T) {
	ctx := t.Context()
	bin := agent(t)
	driver := fakeDriver(t, bin, t.TempDir(), "p")
	starts := client(t, serve(t, driver, served.Options{
		Version: "v1",
		Allow:   []served.Op{served.OpCapabilities, served.OpCreate, served.OpGet, served.OpStart, served.OpState, served.OpStop, served.OpRemove, served.OpInfo},
	}), "v1")
	createsOnly := client(t, serve(t, driver, served.Options{
		Version: "v1",
		Allow:   []served.Op{served.OpCapabilities, served.OpCreate, served.OpGet, served.OpState},
	}), "v1")

	if _, err := createsOnly.Create(ctx, machine.InstanceSpec{Name: "unstarted", Start: &machine.BootOptions{}}); !errors.Is(err, served.ErrRefused) {
		t.Fatalf("a create started where starts are refused: %v, want ErrRefused", err)
	}
	if _, err := starts.Create(ctx, machine.InstanceSpec{Name: "windowed", Start: &machine.BootOptions{GUI: true}}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a create started with a window: %v, want ErrUnsupported", err)
	}
	for _, name := range []string{"unstarted", "windowed"} {
		if _, err := driver.Instance(ctx, name); !errors.Is(err, machine.ErrNotFound) {
			t.Fatalf("a refused create made %s: %v", name, err)
		}
	}

	inst, err := starts.Create(ctx, machine.InstanceSpec{Name: "started", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if m, err := driver.Attach(context.Background(), inst); err == nil {
			_ = m.Kill(context.Background())
		}
		_ = driver.Destroy(context.Background(), inst)
	})
	if state, err := starts.State(ctx, inst); err != nil || state != machine.StateRunning {
		t.Fatalf("a VM created started through the server: %s, %v, want running", state, err)
	}
	m, err := starts.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Info(ctx); err != nil {
		t.Fatalf("info of a VM created started: %v", err)
	}
}

type revoker struct {
	machine.Driver
	revoked []string
}

func (d *revoker) RevokeCredential(_ context.Context, id string) error {
	d.revoked = append(d.revoked, id)
	return nil
}

// A credential's revoke crosses by its ID, with the characters a handle
// holds intact, only where OpRevokeCredential is listed.
func TestRevokeCredential(t *testing.T) {
	ctx := t.Context()
	driver := &revoker{Driver: fakeDriver(t, agent(t), t.TempDir(), "p")}
	id := "sbx_1:tok/2 %"
	c := client(t, serve(t, driver, served.Options{Version: "v1", Allow: []served.Op{served.OpCapabilities, served.OpRevokeCredential}}), "v1")
	if err := c.RevokeCredential(ctx, id); err != nil {
		t.Fatal(err)
	}
	if len(driver.revoked) != 1 || driver.revoked[0] != id {
		t.Fatalf("the driver revoked %q, not %q", driver.revoked, id)
	}
	c = client(t, serve(t, driver, served.Options{Version: "v1", Allow: []served.Op{served.OpCapabilities}}), "v1")
	if err := c.RevokeCredential(ctx, id); !errors.Is(err, served.ErrRefused) {
		t.Fatalf("a revoke with OpRevokeCredential unlisted: %v, not ErrRefused", err)
	}
	if len(driver.revoked) != 1 {
		t.Fatal("a refused revoke reached the driver")
	}
}

type egressDriver struct {
	machine.Driver
	updated atomic.Pointer[machine.Instance]
}

func (d *egressDriver) SetEgress(_ context.Context, inst machine.Instance, egress machine.Egress) (machine.Egress, error) {
	d.updated.Store(&inst)
	return egress, nil
}

func TestSetEgressRequiresAnExplicitGrantAndThePoolInstance(t *testing.T) {
	ctx := t.Context()
	driver := &egressDriver{Driver: fakeDriver(t, agent(t), t.TempDir(), "p")}
	inst, err := driver.Create(ctx, machine.InstanceSpec{Name: "m"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = driver.Destroy(context.Background(), inst) })
	want := machine.Egress{Allow: []string{"new.example.com"}, CloseDNS: true}
	denied := client(t, serve(t, driver, served.Options{
		Version: "v1", Allow: []served.Op{served.OpCapabilities, served.OpGet},
		Fields: []served.Field{served.FieldEgress},
	}), "v1")
	if _, err := denied.SetEgress(ctx, inst, want); !errors.Is(err, served.ErrRefused) {
		t.Fatalf("without OpSetEgress: %v", err)
	}

	c := client(t, serve(t, driver, served.Options{
		Version: "v1", Allow: []served.Op{served.OpCapabilities, served.OpSetEgress},
	}), "v1")
	stale := inst
	stale.ID = "replaced"
	if _, err := c.SetEgress(ctx, stale, want); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("with another instance ID: %v", err)
	}
	if driver.updated.Load() != nil {
		t.Fatal("a refused request reached the driver")
	}
	got, err := c.SetEgress(ctx, inst, want)
	if err != nil || !slices.Equal(got.Allow, want.Allow) || !got.CloseDNS {
		t.Fatalf("fence read back: %+v, %v", got, err)
	}
	if updated := driver.updated.Load(); updated == nil || updated.ID != inst.ID || updated.Pool != inst.Pool {
		t.Fatalf("changed a different instance: %+v", updated)
	}
}
