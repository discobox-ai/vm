package boat

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
)

// TestFencesOnBoat checks Boat's network policy as the driver holds it,
// against Boat itself: what a fenced guest really reaches, which the
// conformance suite does not probe. A running VM is fenced and its fence
// replaced in place, an empty fence reaches nothing, and a VM fenced to
// another VM's address (a pool's host, ADR 26-12-01-532) reaches that VM
// and nothing else. It needs BOAT_API_KEY with network.write and Boat's
// $500/month plan (BOAT_NETWORK_CONTROLS=false skips it), and removes what
// it makes.
func TestFencesOnBoat(t *testing.T) {
	if os.Getenv(APIKeyEnv) == "" || os.Getenv(NetworkControlsEnv) == "false" {
		t.Skipf("set %s, and %s not false, to check fences against Boat", APIKeyEnv, NetworkControlsEnv)
	}
	config, err := machine.ConfigFromValues("boat", machine.ConfigFromEnv("boat"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: "fences", Keys: machine.KeyFromEnv("boat"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	run := fsutil.RandomHex(3)
	create := func(name string, egress *machine.Egress) machine.Instance {
		t.Helper()
		inst, err := d.Create(ctx, machine.InstanceSpec{Name: name + "-" + run, Egress: egress, Start: &machine.BootOptions{}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer ccancel()
			if err := d.Destroy(cctx, inst); err != nil {
				t.Errorf("destroy %s: %v", inst.Name, err)
			}
		})
		return inst
	}
	sh := func(inst machine.Instance, cmd string) string {
		t.Helper()
		m, err := d.Attach(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if _, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", cmd}}, nil, &out, &out); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		return strings.TrimSpace(out.String())
	}
	// reaches is the HTTP status the guest gets from url, or 000 where it
	// reaches nothing.
	reaches := func(inst machine.Instance, url string) string {
		return sh(inst, "curl -s -o /dev/null -w '%{http_code}' --max-time 10 '"+url+"' || true")
	}
	want := func(inst machine.Instance, url string, reached bool) {
		t.Helper()
		// A change is enforced before SetEgress returns; a connection a
		// former policy opened may take a moment to close.
		deadline := time.Now().Add(30 * time.Second)
		for {
			got := reaches(inst, url)
			// An HTTP 403 with no body is Boat's own answer to a host the
			// policy does not allow (seen Dec 9, 2026), not the host's.
			ok := got != "000" && got != "403"
			if ok == reached {
				t.Logf("%s: %s", url, got)
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s answers %s, want reached %v", url, got, reached)
			}
			time.Sleep(3 * time.Second)
		}
	}
	setEgress := func(inst machine.Instance, allow []string) {
		t.Helper()
		got, err := d.SetEgress(ctx, inst, machine.Egress{Allow: allow})
		if err != nil || !slices.Equal(got.Allow, allow) && len(allow)+len(got.Allow) > 0 {
			t.Fatalf("SetEgress %q: %+v, %v", allow, got, err)
		}
	}

	vm := create("guest", nil)
	want(vm, "https://example.org/", true)
	setEgress(vm, []string{"example.com"})
	want(vm, "https://example.com/", true)
	want(vm, "https://example.org/", false)
	setEgress(vm, []string{"example.org"})
	want(vm, "https://example.org/", true)
	want(vm, "https://example.com/", false)
	setEgress(vm, nil)
	want(vm, "https://example.org/", false)
	if got := sh(vm, "getent hosts example.org || echo none"); got != "none" {
		t.Errorf("an empty fence resolves example.org: %s", got)
	}

	// A pool's host: a VM whose guest serves a page on a port its own
	// firewall opens, and a VM fenced to the host's address alone.
	host := create("host", nil)
	sb, err := d.sandboxOf(ctx, host)
	if err != nil || sb.IP == nil {
		t.Fatalf("the host's address: %+v, %v", sb.IP, err)
	}
	addr := *sb.IP
	sh(host, "mkdir -p /tmp/w && echo HOST-MARKER >/tmp/w/index.html && cd /tmp/w && (nohup python3 -m http.server 8080 --bind :: >/dev/null 2>&1 &) && ufw allow 8080/tcp >/dev/null && sleep 2")
	url := fmt.Sprintf("http://%s:8080/", addr)
	if strings.Contains(addr, ":") {
		url = fmt.Sprintf("http://[%s]:8080/", addr)
	}
	member := create("member", &machine.Egress{Allow: []string{addr}})
	if got := sh(member, "curl -s --max-time 10 '"+url+"' || true"); got != "HOST-MARKER" {
		t.Fatalf("a VM fenced to its host's address %s gets %q from it, want its page", addr, got)
	}
	want(member, "https://example.com/", false)
}
