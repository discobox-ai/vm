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
		// A client names targets in the served pool alone.
		OnePool: true,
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
		"memory": {Name: "refused", Memory: 1 << 30},
		"from":   {Name: "refused", From: &inst},
		"egress": {Name: "refused", Egress: &machine.EgressTo{Instance: "allowed"}},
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
		if status := rawGuest(t, dial, inst, req); status != http.StatusForbidden {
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
func rawGuest(t *testing.T, dial func(context.Context) (net.Conn, error), vm machine.Instance, req string) int {
	t.Helper()
	conn, err := dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := io.WriteString(conn, "GET /v1/vms/"+vm.Name+"/guest?id="+vm.ID+" HTTP/1.1\r\nHost: served\r\n"+served.VersionHeader+": v1\r\nConnection: Upgrade\r\nUpgrade: disco-vm-guest\r\n\r\n"); err != nil {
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

// A client names a target in the served pool alone, and one of another pool is
// refused whether or not it exists; the embedder's hook may set one, as
// discobox's server fences a sandbox to its pool machine.
func TestOnlyTheHookNamesATargetOfAnotherPool(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	provider := fakeDriver(t, "/nonexistent", dir, "provider")
	for _, name := range []string{"pool-a", "peer"} {
		if _, err := provider.Create(ctx, machine.InstanceSpec{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	mine := fakeDriver(t, "/nonexistent", dir, "mine")
	if _, err := mine.Create(ctx, machine.InstanceSpec{Name: "peer"}); err != nil {
		t.Fatal(err)
	}
	forced := machine.EgressTo{Pool: "provider", Instance: "pool-a"}
	dial := serve(t, mine, served.Options{
		Version: "v1", Allow: served.Ops, Fields: served.Fields,
		Create: func(_ context.Context, spec *machine.InstanceSpec) error {
			if spec.Egress == nil {
				spec.Egress = &forced
			}
			return nil
		},
	})
	c := client(t, dial, "v1")
	for name, bad := range map[string]struct {
		egress machine.EgressTo
		want   error
	}{
		"another pool's": {forced, machine.ErrUnauthorized},
		"another pool's, its name this pool's too": {machine.EgressTo{Pool: "provider", Instance: "peer"}, machine.ErrUnauthorized},
		"another pool's that does not exist":       {machine.EgressTo{Pool: "provider", Instance: "missing"}, machine.ErrUnauthorized},
		"its own that does not exist":              {machine.EgressTo{Instance: "pool-a"}, machine.ErrNotFound},
		"a name that is none":                      {machine.EgressTo{Instance: "../peer"}, nil},
	} {
		if _, err := c.Create(ctx, machine.InstanceSpec{Name: "box", Egress: &bad.egress}); err == nil || bad.want != nil && !errors.Is(err, bad.want) {
			t.Errorf("an egress to %s: %v, want %v", name, err, bad.want)
		}
	}
	own := machine.EgressTo{Pool: "mine", Instance: "peer"}
	for name, egress := range map[string]machine.EgressTo{"own": {Instance: "peer"}, "own-named": own} {
		if inst, err := c.Create(ctx, machine.InstanceSpec{Name: name, Egress: &egress}); err != nil || inst.Egress == nil || *inst.Egress != own {
			t.Errorf("an egress to %s: %+v, %v; want %s", egress, inst.Egress, err, own)
		}
	}
	if inst, err := c.Create(ctx, machine.InstanceSpec{Name: "sandbox"}); err != nil || inst.Egress == nil || *inst.Egress != forced {
		t.Fatalf("the hook's egress: %+v, %v; want %s", inst.Egress, err, forced)
	}
	// Without FieldEgress a client names none, and reports that it cannot.
	unlisted := client(t, serve(t, mine, served.Options{
		Version: "v1", Allow: []served.Op{served.OpCapabilities, served.OpCreate},
	}), "v1")
	if unlisted.Capabilities().EgressTo {
		t.Error("a client whose creates may name no egress reports EgressTo")
	}
	if _, err := unlisted.Create(ctx, machine.InstanceSpec{Name: "box", Egress: &own}); !errors.Is(err, served.ErrRefused) {
		t.Errorf("an egress with FieldEgress unlisted: %v, want ErrRefused", err)
	}
}

// A client's From of another pool is refused, even where the served pool has
// a VM of its name.
func TestAFromOfAnotherPoolIsRefused(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	base, err := fakeDriver(t, "/nonexistent", dir, "server").Create(ctx, machine.InstanceSpec{Name: "base"})
	if err != nil {
		t.Fatal(err)
	}
	mine := fakeDriver(t, "/nonexistent", dir, "mine")
	if _, err := mine.Create(ctx, machine.InstanceSpec{Name: "base"}); err != nil {
		t.Fatal(err)
	}
	c := client(t, serve(t, mine, served.Options{Version: "v1", Allow: served.Ops, Fields: served.Fields}), "v1")
	if _, err := c.Create(ctx, machine.InstanceSpec{Name: "copy", From: &base}); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a client's From of another pool, its name the served pool's too: %v, want ErrUnsupported", err)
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

// A caller's record and machine of a VM act on that VM alone: once another has
// its name, every request about it finds nothing and leaves the later one.
func TestEveryRequestIsOfTheVMsID(t *testing.T) {
	ctx := t.Context()
	server := fakeDriver(t, agent(t), t.TempDir(), "p")
	dial := serve(t, server, served.Options{Version: "v1", Allow: served.Ops, Fields: served.Fields})
	c := client(t, dial, "v1")

	held, err := c.Create(ctx, machine.InstanceSpec{Name: "m"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := c.Start(ctx, held, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	if err := server.Destroy(ctx, held); err != nil {
		t.Fatal(err)
	}
	later, err := server.Create(ctx, machine.InstanceSpec{Name: "m"})
	if err != nil {
		t.Fatal(err)
	}
	running, err := server.Start(ctx, later, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = running.Kill(context.Background())
		_ = server.Destroy(context.Background(), later)
	})

	for name, request := range map[string]func() error{
		"state":  func() error { _, err := c.State(ctx, held); return err },
		"attach": func() error { _, err := c.Attach(ctx, held); return err },
		"start":  func() error { _, err := c.Start(ctx, held, machine.BootOptions{}); return err },
		"commit": func() error { _, err := c.Commit(ctx, held); return err },
		"listen": func() error { _, err := c.Listen(ctx, held); return err },
		"service": func() error {
			_, err := c.Service(ctx, held)
			return err
		},
		"create from": func() error {
			_, err := c.Create(ctx, machine.InstanceSpec{Name: "copy", From: &held})
			return err
		},
		"exec": func() error { _, err := m.Exec(ctx, machine.ExecRequest{Argv: []string{"true"}}); return err },
		"copy in": func() error {
			return m.CopyTo(ctx, "/scratch", bytes.NewReader(nil))
		},
		"copy out": func() error { _, err := m.CopyFrom(ctx, "/scratch"); return err },
		"info":     func() error { _, err := m.Info(ctx); return err },
		"shutdown": func() error { return m.Shutdown(ctx, false) },
		"dial":     func() error { _, err := m.Dial(ctx, guest.AgentPort); return err },
		"pause":    func() error { return m.Pause(ctx) },
	} {
		if err := request(); !errors.Is(err, machine.ErrNotFound) {
			t.Errorf("%s of a replaced VM: %v, want ErrNotFound", name, err)
		}
	}
	// Forcing off and removing a VM already gone are not errors.
	if err := m.Kill(ctx); err != nil {
		t.Errorf("kill of a replaced VM: %v", err)
	}
	if err := c.Destroy(ctx, held); err != nil {
		t.Errorf("remove of a replaced VM: %v", err)
	}
	select {
	case <-m.Done():
	case <-time.After(30 * time.Second):
		t.Error("a replaced VM's machine never stopped")
	}
	if state, err := server.State(ctx, later); err != nil || state != machine.StateRunning {
		t.Fatalf("the later VM: %q, %v; want running", state, err)
	}

	// A request by name alone is refused, never answered for the name.
	for _, req := range [][2]string{
		{http.MethodDelete, "/v1/vms/m"},
		{http.MethodPost, "/v1/vms/m/kill"},
		{http.MethodGet, "/v1/vms/m/state"},
	} {
		if status := raw(t, dial, req[0], req[1], "v1", nil); status != http.StatusForbidden {
			t.Errorf("%s %s with no ID: %d, want refused", req[0], req[1], status)
		}
	}
	if status := raw(t, dial, http.MethodPost, "/v1/vms", "v1", []byte(`{"name":"copy","from":"m"}`)); status != http.StatusForbidden {
		t.Errorf("create from a name with no ID: %d, want refused", status)
	}
	if state, err := server.State(ctx, later); err != nil || state != machine.StateRunning {
		t.Fatalf("the later VM, after requests by name: %q, %v; want running", state, err)
	}
}

// busyName is a driver whose lookup of any name fails, as the local driver's
// does while the VM holding the name is being installed.
type busyName struct{ machine.Driver }

var errBusyName = errors.New("being installed")

func (busyName) Instance(context.Context, string) (machine.Instance, error) {
	return machine.Instance{}, errBusyName
}

// A VM is removed by its ID though looking its name up fails.
func TestRemovingByIDWhereTheNameCannotBeLookedUp(t *testing.T) {
	ctx := t.Context()
	driver := fakeDriver(t, "/nonexistent", t.TempDir(), "p")
	inst, err := driver.Create(ctx, machine.InstanceSpec{Name: "m"})
	if err != nil {
		t.Fatal(err)
	}
	c := client(t, serve(t, busyName{driver}, served.Options{Version: "v1", Allow: served.Ops, Fields: served.Fields}), "v1")

	// A From is never taken from the list, which reports no fence.
	if _, err := c.Create(ctx, machine.InstanceSpec{Name: "copy", From: &inst}); err == nil || !strings.Contains(err.Error(), errBusyName.Error()) {
		t.Fatalf("create from a VM its name does not find: %v, want the lookup's error", err)
	}

	// An ID the pool does not list gets the lookup's own error.
	other := inst
	other.ID = "replaced"
	if err := c.Destroy(ctx, other); err == nil || !strings.Contains(err.Error(), errBusyName.Error()) {
		t.Fatalf("remove of an ID the pool lacks: %v, want the lookup's error", err)
	}
	if err := c.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if _, err := driver.Instance(ctx, "m"); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("the removed VM: %v, want ErrNotFound", err)
	}
}
