package boat

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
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
// and nothing else. A fenced VM's commit keeps its fence, and its copies
// hold the fence their spec asks, or none; an unfenced VM's commit and
// copy stay unfenced. It needs BOAT_API_KEY with network.write and Boat's
// $500/month plan (BOAT_NETWORK_CONTROLS=false skips it), and removes what
// it makes. task test:boat doesn't run it: run it with go test -run
// TestFencesOnBoat -timeout 40m, since go test's default 10 minutes is
// shorter than its 30, and a test timed out skips its cleanup, leaving VMs
// on a paid account.
func TestFencesOnBoat(t *testing.T) {
	// Off as the driver reads it: 0 and FALSE too.
	on, err := strconv.ParseBool(os.Getenv(NetworkControlsEnv))
	if os.Getenv(APIKeyEnv) == "" || err == nil && !on {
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
	// One handle for each VM, attached once: a new handle's first command
	// waits until the fence is enforced, which would hide a SetEgress that
	// returned before it was. A handle that already ran a command asks the
	// guest at once.
	handles := map[string]machine.Machine{}
	sh := func(inst machine.Instance, cmd string) string {
		t.Helper()
		m := handles[inst.ID]
		if m == nil {
			var err error
			if m, err = d.Attach(ctx, inst); err != nil {
				t.Fatal(err)
			}
			handles[inst.ID] = m
		}
		var out, errs bytes.Buffer
		start := time.Now()
		code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", cmd}}, nil, &out, &errs)
		if err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		if out.Len() == 0 {
			// Seen now and then on Dec 9, 2026, never outside this test:
			// say what came with it, so the next one tells us more.
			t.Logf("%s: no output (exit %d after %v, stderr %q)", cmd, code, time.Since(start).Round(time.Millisecond), errs.String())
		}
		out.Write(errs.Bytes())
		// Every command here ends in a fallback that exits 0, so another
		// code is the shell's own failure, not the network's answer.
		if code != 0 {
			t.Fatalf("%s: exit %d, output %q", cmd, code, out.String())
		}
		return strings.TrimSpace(out.String())
	}
	// reaches is the HTTP status the guest gets from url, 000 where it
	// reaches nothing, its body's size, and curl's exit code: a status curl didn't print (a
	// curl killed, or its output lost) is no answer either way.
	reaches := func(inst machine.Instance, url string) string {
		return sh(inst, "code=$(curl -s -o /dev/null -w '%{http_code} size=%{size_download}' --max-time 10 '"+url+"'); echo \"${code:-none} rc=$?\"")
	}
	want := func(inst machine.Instance, url string, reached bool) {
		t.Helper()
		// A fence is enforced before SetEgress or a create returns, so the
		// first answer past it fails, and only a host it allows is asked
		// again.
		deadline := time.Now().Add(30 * time.Second)
		for {
			got := reaches(inst, url)
			code, _, _ := strings.Cut(got, " ")
			// An HTTP 403 with no body is Boat's own answer to a host the
			// policy does not allow (seen Dec 9, 2026). One with a body is
			// the host's, past the fence.
			ok := code != "000" && !strings.HasPrefix(got, "403 size=0 ")
			// An empty answer, seen now and then on Dec 9, 2026 with exit 0
			// (not with a plain echo), is no answer: ask again.
			if code != "none" && code != "" && ok == reached {
				t.Logf("%s: %s", url, got)
				return
			}
			past := ok && !reached && code != "none" && code != ""
			if past || time.Now().After(deadline) {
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
		// Enforced as SetEgress returns, not later.
		n, err := d.api.network(ctx, inst.ID)
		if err != nil || n.Status != netEnforced {
			t.Fatalf("right after SetEgress %q the policy reads %+v, %v; want %s", allow, n, err, netEnforced)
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
	// A name the guest hasn't looked up, so none of its resolver's cache
	// answers.
	got := ""
	for range 3 {
		// An empty answer is no answer (want), so ask again.
		if got = sh(vm, "getent hosts iana.org || echo none"); got != "" {
			break
		}
	}
	if got != "none" {
		t.Errorf("an empty fence resolves iana.org: %q", got)
	}

	// A pool's host: a VM whose guest serves a page on a port its own
	// firewall opens, and a VM fenced to the host's address alone.
	host := create("host", nil)
	sb, err := d.sandboxOf(ctx, host)
	if err != nil || sb.IP == nil {
		t.Fatalf("the host's address: %+v, %v", sb.IP, err)
	}
	addr := *sb.IP
	sh(host, "mkdir -p /tmp/w && echo HOST-MARKER >/tmp/w/index.html && cd /tmp/w && (nohup setsid python3 -m http.server 8080 --bind :: >/tmp/w.log 2>&1 &) && ufw allow 8080/tcp >/dev/null; "+
		"for i in $(seq 30); do curl -s -m 2 http://[::1]:8080/ | grep -q HOST-MARKER && exit 0; sleep 1; done; echo the server did not start; cat /tmp/w.log; exit 1")
	url := fmt.Sprintf("http://%s:8080/", addr)
	if strings.Contains(addr, ":") {
		url = fmt.Sprintf("http://[%s]:8080/", addr)
	}
	member := create("member", &machine.Egress{Allow: []string{addr}})
	// The fence is enforced when the create returns; a moment more for the
	// first connection across Boat's hosts.
	got = ""
	for range 6 {
		if got = sh(member, "curl -sS --max-time 10 '"+url+"' 2>&1; echo \" rc=$?\""); strings.HasPrefix(got, "HOST-MARKER") {
			break
		}
		time.Sleep(5 * time.Second)
	}
	if !strings.HasPrefix(got, "HOST-MARKER") {
		t.Fatalf("a VM fenced to its host's address %s gets %q from it, want its page", addr, got)
	}
	t.Logf("the host's page through the fence: %s", got)
	want(member, "https://example.com/", false)

	// A fenced VM committed and copied: the commit's fork keeps the fence,
	// a copy holds its spec's fence and never the committed VM's, so one
	// asked none is open and one asked a fence holds it. An unfenced VM's
	// commit and copy are read as well: what source Boat gives them
	// decides whether a copy of an unfenced VM needs network.write.
	stop := func(inst machine.Instance) {
		t.Helper()
		m, err := d.Attach(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.Shutdown(ctx, false); err != nil {
			t.Fatalf("shut down %s: %v", inst.Name, err)
		}
		select {
		case <-m.Done():
		case <-ctx.Done():
			t.Fatalf("%s did not stop: %v", inst.Name, ctx.Err())
		}
	}
	policy := func(what string, inst machine.Instance) sandboxNetwork {
		t.Helper()
		n, err := d.api.network(ctx, inst.ID)
		if err != nil {
			t.Fatalf("the policy of %s: %v", what, err)
		}
		t.Logf("%s (%s): mode %s, allow %v, source %q, status %s", what, inst.ID, n.Mode, n.Allow, n.Source, n.Status)
		return n
	}
	fence := &machine.Egress{Allow: []string{"example.com"}}
	copyOf := func(name string, from machine.Instance, egress *machine.Egress) machine.Instance {
		t.Helper()
		inst, err := d.Create(ctx, machine.InstanceSpec{Name: name + "-" + run, From: &from, Egress: egress, Start: &machine.BootOptions{}})
		if err != nil {
			t.Fatalf("copy %s: %v", from.Name, err)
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

	walled := create("walled", fence)
	want(walled, "https://example.com/", true)
	want(walled, "https://example.org/", false)
	stop(walled)
	frozen, err := d.Commit(ctx, walled)
	if err != nil {
		t.Fatalf("commit a fenced VM: %v", err)
	}
	if n := policy("a fenced VM's commit", frozen); !holds(n, fence) {
		t.Errorf("a fenced VM's commit holds %s %v (%s), want its fence", n.Mode, n.Allow, n.Source)
	}
	if frozen.Egress == nil || !slices.Equal(frozen.Egress.Allow, fence.Allow) {
		t.Errorf("a fenced VM's commit reads fence %+v, want %v", frozen.Egress, fence.Allow)
	}
	openCopy := copyOf("open-copy", frozen, nil)
	if n := policy("a fenced VM's copy asked no fence", openCopy); fenceOf(n) != nil {
		t.Errorf("a fenced VM's copy asked no fence holds %s %v (%s), want none", n.Mode, n.Allow, n.Source)
	}
	want(openCopy, "https://example.org/", true)
	other := &machine.Egress{Allow: []string{"example.org"}}
	walledCopy := copyOf("walled-copy", frozen, other)
	if n := policy("a fenced VM's copy asked another fence", walledCopy); !holds(n, other) {
		t.Errorf("a fenced VM's copy asked %v holds %s %v (%s)", other.Allow, n.Mode, n.Allow, n.Source)
	}
	want(walledCopy, "https://example.org/", true)
	want(walledCopy, "https://example.com/", false)

	plain := create("plain", nil)
	stop(plain)
	plainFrozen, err := d.Commit(ctx, plain)
	if err != nil {
		t.Fatalf("commit an unfenced VM: %v", err)
	}
	// Not the VM's own policy, open or not: one of its own would need
	// network.write to replace in a copy.
	if n := policy("an unfenced VM's commit", plainFrozen); fenceOf(n) != nil || n.own() {
		t.Errorf("an unfenced VM's commit holds %s %v (%s), want no policy of its own", n.Mode, n.Allow, n.Source)
	}
	plainCopy := copyOf("plain-copy", plainFrozen, nil)
	// Not the VM's own policy, open or not: one of its own would need
	// network.write to replace in a copy.
	if n := policy("an unfenced VM's copy", plainCopy); fenceOf(n) != nil || n.own() {
		t.Errorf("an unfenced VM's copy holds %s %v (%s), want no policy of its own", n.Mode, n.Allow, n.Source)
	}
	want(plainCopy, "https://example.org/", true)
}
