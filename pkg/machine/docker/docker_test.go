package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/machinetest"
)

// ImageEnv names a registry image, such as debian:sid, to run the
// conformance suite from as the driver's base (machine.Config.Base),
// against the Docker daemon $DOCKER_HOST names (Config.Host).
const ImageEnv = "DISCO_VM_DOCKER_IMAGE"

// TestConformance runs the conformance suite against a real Docker daemon. It
// needs a rootful daemon on a cgroup v2 host, so it runs only where ImageEnv
// is set.
func TestConformance(t *testing.T) {
	image := os.Getenv(ImageEnv)
	if image == "" {
		t.Skipf("set %s (an image, such as debian:sid) to run the conformance suite against docker", ImageEnv)
	}
	d := envNew(t, machine.Config{Base: image})
	d.Agent = linuxAgent(t)
	machinetest.Run(t, d, machinetest.Config{
		CPUs:    2,
		Memory:  2 << 30,
		Size:    d.size,
		Timeout: 2 * time.Minute,
		// Not /tmp, which the guest's systemd may clean at boot.
		ScratchDir:   "/var/lib",
		Pause:        d.pause,
		PowerOff:     []string{"systemctl", "poweroff"},
		SharedKernel: "a container runs on its host's kernel",
	})
}

// TestConformanceThroughAnAgent runs the conformance suite against the same
// daemon reached as GuestDaemon reaches a host VM's: every request and exec
// stream is an Exec, through a disco-vm agent, of the linux agent's
// `disco-vm pipe` to the daemon's socket. The agent runs on this host, so it
// proves the transport, not Docker in a VM. It runs only where ImageEnv is
// set, against a unix:// $DOCKER_HOST (or the default).
func TestConformanceThroughAnAgent(t *testing.T) {
	image := os.Getenv(ImageEnv)
	if image == "" {
		t.Skipf("set %s (an image, such as debian:sid) to run the conformance suite against docker through an agent", ImageEnv)
	}
	host := os.Getenv(HostEnv)
	if host == "" {
		host = defaultHost
	}
	socket, ok := strings.CutPrefix(host, "unix://")
	if !ok {
		t.Skipf("%s=%s: the relay is run against a unix socket", HostEnv, host)
	}
	agent := linuxAgent(t)
	d, err := NewWithDaemon(machine.Config{Base: image, Pool: "relay"}, GuestDaemon(startTestAgent(t), agent, "unix:"+socket))
	if err != nil {
		t.Fatal(err)
	}
	d.Agent = agent
	machinetest.Run(t, d, machinetest.Config{
		CPUs:         2,
		Memory:       2 << 30,
		Size:         d.size,
		Timeout:      2 * time.Minute,
		ScratchDir:   "/var/lib",
		Pause:        d.pause,
		PowerOff:     []string{"systemctl", "poweroff"},
		SharedKernel: "a container runs on its host's kernel",
	})
}

// size reads the limits the daemon holds the instance's container to, as
// someone with the daemon would (`docker inspect`).
func (d *Driver) size(ctx context.Context, inst machine.Instance) (int, uint64, error) {
	c, err := d.resolve(ctx, inst)
	if err != nil {
		return 0, 0, err
	}
	c, err = d.api.inspectContainer(ctx, c.ID)
	if err != nil {
		return 0, 0, err
	}
	return int(c.HostConfig.NanoCPUs / 1e9), uint64(c.HostConfig.Memory), nil //nolint:gosec // G115: a container's memory limit is not negative
}

// pause pauses the instance's container as someone with the daemon would
// (`docker pause`).
func (d *Driver) pause(ctx context.Context, inst machine.Instance) error {
	c, err := d.resolve(ctx, inst)
	if err != nil {
		return err
	}
	return d.api.pause(ctx, c.ID)
}

// mustNew is New, failing the test on an error.
func mustNew(t *testing.T, cfg machine.Config) *Driver {
	t.Helper()
	d, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// envNew is New with the configuration the command line reads from the
// environment, so a daemon test reaches the daemon $DOCKER_HOST names.
func envNew(t *testing.T, cfg machine.Config) *Driver {
	t.Helper()
	config, err := machine.ConfigFromValues("docker", machine.ConfigFromEnv("docker"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.DriverConfig = config
	return mustNew(t, cfg)
}

// TestNoBase refuses a fresh VM where no base is configured, before it asks
// the daemon anything.
func TestNoBase(t *testing.T) {
	_, err := mustNew(t, machine.Config{}).Create(t.Context(), machine.InstanceSpec{Name: "fresh"})
	if !errors.Is(err, machine.ErrUnsupported) || !strings.Contains(err.Error(), machine.BaseEnv) {
		t.Fatalf("a fresh VM with no base: %v", err)
	}
}

// TestCommittedRefused refuses every operation of a running VM on a
// committed one, a Docker image with no container, before it asks the
// daemon anything.
func TestCommittedRefused(t *testing.T) {
	d := mustNew(t, machine.Config{})
	inst := machine.Instance{ID: "sha256:0", Name: "frozen"}
	if _, err := d.Boot(t.Context(), inst, machine.BootOptions{}); !errors.Is(err, machine.ErrCommitted) {
		t.Errorf("boot: %v", err)
	}
	if _, err := d.Start(t.Context(), inst, machine.BootOptions{}); !errors.Is(err, machine.ErrCommitted) {
		t.Errorf("start: %v", err)
	}
	if _, err := d.Attach(t.Context(), inst); !errors.Is(err, machine.ErrNotRunning) {
		t.Errorf("attach: %v", err)
	}
	if _, err := d.Commit(t.Context(), inst); !errors.Is(err, machine.ErrCommitted) {
		t.Errorf("commit: %v", err)
	}
	if _, err := d.Service(t.Context(), inst); !errors.Is(err, machine.ErrNotRunning) {
		t.Errorf("service: %v", err)
	}
}

func TestDemux(t *testing.T) {
	frame := func(stream byte, s string) []byte {
		n := len(s)
		return append([]byte{stream, 0, 0, 0, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}, s...)
	}
	var stream []byte
	stream = append(stream, frame(1, "hello ")...)
	stream = append(stream, frame(2, "oops")...)
	stream = append(stream, frame(1, "world")...)

	c := &execConn{r: bufio.NewReader(bytes.NewReader(stream))}
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello world" || string(c.stderrBytes()) != "oops" {
		t.Fatalf("stdout %q, stderr %q", got, c.stderrBytes())
	}
}

func TestSplitRef(t *testing.T) {
	for ref, want := range map[string][2]string{
		"debian":                      {"debian", "latest"},
		"debian:sid":                  {"debian", "sid"},
		"localhost:5000/os/debian":    {"localhost:5000/os/debian", "latest"},
		"localhost:5000/os/debian:13": {"localhost:5000/os/debian", "13"},
		"debian@sha256:0123":          {"debian@sha256:0123", ""},
	} {
		if name, tag := splitRef(ref); name != want[0] || tag != want[1] {
			t.Errorf("splitRef(%q) = %q, %q", ref, name, tag)
		}
	}
}

func linuxAgent(t *testing.T) string {
	t.Helper()
	if agent := os.Getenv("DISCO_VM_TEST_BINARY"); agent != "" {
		return agent
	}
	agent := filepath.Join(t.TempDir(), "disco-vm")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", agent, "../../../cmd/disco-vm")
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	if runtime.GOOS == "linux" {
		build.Env = append(build.Env, "GOARCH="+runtime.GOARCH)
	} else {
		build.Env = append(build.Env, "GOARCH=amd64")
	}
	build.Stdout, build.Stderr = os.Stdout, os.Stderr
	if err := build.Run(); err != nil {
		t.Fatal(err)
	}
	return agent
}

// TestManagedLeavesTheOldOut lists a VM's container and a readying one of
// the pool's, and not a container from before ADR 26-11-03-606, an
// instance of an image, which labelImage names.
func TestManagedLeavesTheOldOut(t *testing.T) {
	d := mustNew(t, machine.Config{Pool: "p"})
	for _, c := range []struct {
		labels map[string]string
		want   bool
	}{
		{map[string]string{labelInstance: "dev", labelPool: "p", labelImage: ""}, true},
		{map[string]string{labelInstance: "dev", labelPool: "p"}, true},
		{map[string]string{labelInstance: "base-0a1b2c", labelPool: "p", labelImage: "debian:sid"}, true},
		{map[string]string{labelInstance: "dev", labelPool: "p", labelImage: "e2e/base"}, false},
		{map[string]string{labelInstance: "base-app", labelPool: "p", labelImage: "e2e/base"}, false},
		{map[string]string{labelInstance: "dev", labelPool: "q"}, false},
		{map[string]string{labelInstance: "dev", "ai.discobox.vm.project": "p"}, false},
	} {
		if got := d.managed(c.labels); got != c.want {
			t.Errorf("managed(%v) = %v, want %v", c.labels, got, c.want)
		}
	}
}

// The ID fallback for a container no longer at its normal name must still
// enforce both the pool/VM binding and the legacy mount guard.
func TestDestroyChecksLegacyMountsOnContainerReadByID(t *testing.T) {
	for _, tc := range []struct {
		name  string
		label string
		want  error
	}{
		{"renamed legacy VM", "dev", machine.ErrUnsupported},
		{"stale ID of another VM", "other", machine.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("a refused destroy sent %s %s", r.Method, r.URL)
					http.Error(w, "unexpected mutation", http.StatusInternalServerError)
					return
				}
				if !strings.HasSuffix(r.URL.Path, "/containers/legacy-id/json") {
					http.Error(w, "missing", http.StatusNotFound)
					return
				}
				raw := map[string]any{
					"Id":     "legacy-id",
					"Name":   "/renamed",
					"Config": map[string]any{"Labels": map[string]string{labelPool: "default", labelInstance: tc.label}},
					"Mounts": []map[string]string{{"Destination": "/.discobox/data"}},
				}
				if err := json.NewEncoder(w).Encode(raw); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			daemon := "tcp://" + strings.TrimPrefix(server.URL, "http://")
			d := newDriver(machine.Config{}, Config{}, HostDaemon(daemon, (machine.Config{}).Dialer()))
			err := d.Destroy(t.Context(), machine.Instance{Name: "dev", ID: "legacy-id"})
			if !errors.Is(err, tc.want) {
				t.Fatalf("destroy: %v, want %v", err, tc.want)
			}
		})
	}
}

func TestLegacyStorageBlocksDockerLifecycle(t *testing.T) {
	for _, signal := range []struct {
		name        string
		label       string
		destination string
	}{
		{name: "data label", label: labelData},
		{name: "cache label", label: labelCache},
		{name: "data mount", destination: "/.discobox/data"},
		{name: "cache mount", destination: "/.discobox/cache"},
	} {
		t.Run(signal.name, func(t *testing.T) {
			labels := map[string]string{labelPool: machine.DefaultPool, labelInstance: "legacy"}
			if signal.label != "" {
				labels[signal.label] = "legacy"
			}
			raw := map[string]any{"Id": "legacy-id", "Name": "/" + containerName(machine.DefaultPool, "legacy"), "Config": map[string]any{"Labels": labels}}
			if signal.destination != "" {
				raw["Mounts"] = []map[string]string{{"Destination": signal.destination}}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("legacy VM received mutation %s %s", r.Method, r.URL.Path)
					http.Error(w, "unexpected mutation", http.StatusInternalServerError)
					return
				}
				if !strings.HasSuffix(r.URL.Path, "/containers/"+containerName(machine.DefaultPool, "legacy")+"/json") {
					http.Error(w, "missing", http.StatusNotFound)
					return
				}
				if err := json.NewEncoder(w).Encode(raw); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			cfg := machine.Config{}
			d := newDriver(cfg, Config{}, HostDaemon("tcp://"+strings.TrimPrefix(server.URL, "http://"), cfg.Dialer()))
			ctx := t.Context()
			inst := machine.Instance{Name: "legacy", ID: "legacy-id"}
			_, startErr := d.Start(ctx, inst, machine.BootOptions{})
			_, bootErr := d.Boot(ctx, inst, machine.BootOptions{})
			_, commitErr := d.Commit(ctx, inst)
			destroyErr := d.Destroy(ctx, inst)
			for name, err := range map[string]error{"start": startErr, "boot": bootErr, "commit": commitErr, "destroy": destroyErr} {
				if !errors.Is(err, machine.ErrUnsupported) {
					t.Errorf("%s: %v, want ErrUnsupported", name, err)
				}
			}
			if got, err := d.Instance(ctx, inst.Name); err != nil || got.ID != inst.ID {
				t.Fatalf("legacy VM changed: %+v, %v", got, err)
			}
		})
	}
}

// A list reports the state of a container the daemon lists as settled, none
// for one that is between states, and a committed VM as stopped.
func TestAListReportsSettledStatesAlone(t *testing.T) {
	states := map[string]machine.State{
		"running":    machine.StateRunning,
		"paused":     machine.StatePaused,
		"created":    machine.StateStopped,
		"exited":     machine.StateStopped,
		"dead":       machine.StateStopped,
		"restarting": "", "removing": "", "novel": "",
	}
	var containers []containerSummary
	for state := range states {
		containers = append(containers, containerSummary{
			ID: state + "-id", Names: []string{"/" + containerName(machine.DefaultPool, state)}, State: state,
			Labels: map[string]string{labelPool: machine.DefaultPool, labelInstance: state},
		})
	}
	images := []map[string]any{{
		"Id":       "sha256:base",
		"RepoTags": []string{vmTag(machine.DefaultPool, "base")},
		"Labels":   map[string]string{labelPool: machine.DefaultPool, labelInstance: "base", labelCommitted: "true"},
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body any
		switch {
		case strings.HasSuffix(r.URL.Path, "/images/json"):
			body = images
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			body = containers
		default:
			t.Errorf("a list sent %s %s, one request more than the images' and the containers'", r.Method, r.URL)
			http.Error(w, "missing", http.StatusNotFound)
			return
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	cfg := machine.Config{}
	d := newDriver(cfg, Config{}, HostDaemon("tcp://"+strings.TrimPrefix(server.URL, "http://"), cfg.Dialer()))
	all, err := d.Instances(t.Context())
	if err != nil || len(all) != len(states)+1 {
		t.Fatalf("listed %+v, %v; want %d VMs", all, err, len(states)+1)
	}
	states["base"] = machine.StateStopped
	for _, inst := range all {
		if inst.State != states[inst.Name] {
			t.Errorf("%s is listed as %q, want %q", inst.Name, inst.State, states[inst.Name])
		}
	}
}
