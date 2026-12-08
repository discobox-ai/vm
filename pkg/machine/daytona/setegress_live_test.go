package daytona

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
)

// probeScript prints the HTTP status the guest gets from https://$1, or 000
// where it reaches nothing, with whichever client the base has.
const probeScript = `host=$1
if command -v curl >/dev/null 2>&1; then
	curl -s -o /dev/null -w '%{http_code}' --max-time 10 "https://$host/" || true
	exit 0
fi
python3 - "$host" <<'PY'
import sys, urllib.request
try:
    print(urllib.request.urlopen("https://" + sys.argv[1] + "/", timeout=10).status, end="")
except urllib.error.HTTPError as e:
    print(e.code, end="")
except Exception:
    print("000", end="")
PY`

// TestSetEgressOnDaytona checks SetEgress against Daytona itself, for #263's
// review: an unfenced VM is fenced, a running VM's fence is replaced in place, the guest reaches the
// new host and not the old, the VM keeps its sandbox and stays running, an
// empty fence reaches nothing, and a stopped VM is refused with its policy
// kept. It needs DAYTONA_API_KEY and DAYTONA_REGION, as TestConformance
// does, and removes what it makes.
func TestSetEgressOnDaytona(t *testing.T) {
	if os.Getenv(APIKeyEnv) == "" || os.Getenv(RegionEnv) == "" {
		t.Skipf("set %s and %s to check SetEgress against Daytona", APIKeyEnv, RegionEnv)
	}
	config, err := machine.ConfigFromValues("daytona", machine.ConfigFromEnv("daytona"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: "setegress", Base: os.Getenv(machine.BaseEnv), Keys: machine.KeyFromEnv("daytona"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	name := "fence-" + fsutil.RandomHex(3)
	// The VM starts unfenced, so a base without systemd or curl can install
	// them, and SetEgress fences it the first time.
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: name, Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer ccancel()
		if err := d.Destroy(cctx, inst); err != nil {
			t.Errorf("destroy %s: %v", name, err)
		}
	})
	// reaches waits until the guest reaches host or not, as want says.
	reaches := func(host string, want bool) {
		t.Helper()
		m, err := d.Attach(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(90 * time.Second)
		for {
			var out []byte
			code, err := machine.Run(ctx, m, script(probeScript, host), nil, writerTo(&out), writerTo(&out))
			got := strings.TrimSpace(string(out))
			if err != nil || code != 0 {
				t.Fatalf("probe %s: %d, %v: %s", host, code, err, got)
			}
			if (got != "000") == want {
				t.Logf("%s: %s", host, got)
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s answers %q, want reached %v", host, got, want)
			}
			time.Sleep(3 * time.Second)
		}
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	install := script("command -v curl >/dev/null || { apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq curl ca-certificates; } >/dev/null 2>&1; command -v curl")
	if code, err := machine.Run(ctx, m, install, nil, writerTo(&out), writerTo(&out)); err != nil || code != 0 {
		t.Fatalf("install curl: %d, %v: %s", code, err, out)
	}
	if got, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"example.com"}}); err != nil || !slices.Equal(got.Allow, []string{"example.com"}) {
		t.Fatalf("the first fence: %+v, %v", got, err)
	}
	reaches("example.com", true)
	reaches("example.org", false)

	start := time.Now()
	got, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"example.org"}})
	if err != nil || !slices.Equal(got.Allow, []string{"example.org"}) {
		t.Fatalf("SetEgress: %+v, %v", got, err)
	}
	t.Logf("SetEgress returned in %s", time.Since(start).Round(time.Millisecond))
	p, err := d.api.network(ctx, inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	if p.AppliedRevision == nil {
		t.Errorf("Daytona reports no applied revision: %+v", p)
	} else {
		t.Logf("policy: status %s, desired revision %d, applied revision %d", p.Status, p.DesiredRevision, *p.AppliedRevision)
	}
	reaches("example.org", true)
	reaches("example.com", false)
	state, err := d.State(ctx, inst)
	if err != nil || state != machine.StateRunning {
		t.Fatalf("state after SetEgress: %v, %v, want running", state, err)
	}
	found, err := d.Instance(ctx, name)
	if err != nil || found.ID != inst.ID || found.Egress == nil || !slices.Equal(found.Egress.Allow, []string{"example.org"}) {
		t.Fatalf("the VM after SetEgress: %+v, %v, want sandbox %s fenced to example.org", found, err, inst.ID)
	}

	if _, err := d.SetEgress(ctx, inst, machine.Egress{}); err != nil {
		t.Fatalf("an empty fence: %v", err)
	}
	reaches("example.org", false)

	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	if state, err := d.State(ctx, inst); err != nil || state != machine.StateStopped {
		t.Fatalf("state after a kill: %v, %v, want stopped", state, err)
	}
	if _, err := d.SetEgress(ctx, inst, machine.Egress{Allow: []string{"example.net"}}); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("a stopped VM: %v, want ErrNotRunning", err)
	}
	if fence, err := d.fence(ctx, inst.ID); err != nil || fence == nil || len(fence.Allow) != 0 {
		t.Fatalf("a stopped VM's fence after a refused update: %+v, %v, want the empty fence kept", fence, err)
	}
}
