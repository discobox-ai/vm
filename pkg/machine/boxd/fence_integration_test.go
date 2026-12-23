package boxd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
)

// probeScript answers, as one JSON object, what a guest reaches, of the
// peers it is given as "label=host" arguments: each name's addresses, whether
// each host's service answers, the records each resolver gives for an outside
// name, over UDP and TCP, and whether a public address answers.
const probeScript = `import json, os, random, re, socket, ssl, struct, sys, urllib.error, urllib.request
socket.setdefaulttimeout(5)
def attempt(f):
    try:
        return f()
    except Exception as e:
        return "error: %s: %s" % (type(e).__name__, e)
def http(url):
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    try:
        return opener.open(url, timeout=5).read().decode().strip()
    except urllib.error.HTTPError as e:
        return "answers %d" % e.code
def query(server, name, tcp):
    q = struct.pack(">HHHHHH", random.randrange(65536), 0x100, 1, 0, 0, 0)
    q += b"".join(bytes([len(l)]) + l.encode() for l in name.split(".")) + b"\0" + struct.pack(">HH", 1, 1)
    if tcp:
        s = socket.create_connection((server, 53), 5)
        s.sendall(struct.pack(">H", len(q)) + q)
        a = s.makefile("rb").read(2 + 12)[2:]
    else:
        s = socket.socket(socket.AF_INET6 if ":" in server else socket.AF_INET, socket.SOCK_DGRAM)
        s.sendto(q, (server, 53))
        a = s.recvfrom(4096)[0]
    h = struct.unpack(">HHHHHH", a[:12])
    # A query refused went no further. One answered with no records may have
    # been sent on, which carries the name out.
    return "refused" if h[1] & 15 == 5 else "answers" if h[3] else "no records"
servers = set(["8.8.8.8", "1.1.1.1", "127.0.0.53"])
for path in ("/etc/resolv.conf", "/run/systemd/resolve/resolv.conf"):
    if os.path.exists(path):
        servers.update(re.findall(r"^nameserver\s+(\S+)", open(path).read(), re.M))
for line in open("/proc/net/route").read().splitlines()[1:]:
    f = line.split()
    if f[1] == "00000000":
        servers.add(socket.inet_ntoa(struct.pack("<L", int(f[2], 16))))
out = {"peers": {}, "resolvers": {}}
hosts = dict(arg.split("=", 1) for arg in sys.argv[1:])
for label, host in hosts.items():
    out["peers"][label] = attempt(lambda: http("http://%s:PORT/" % host))
for s in sorted(servers):
    for tcp in (False, True):
        out["resolvers"][s + ("/tcp" if tcp else "/udp")] = attempt(lambda: query(s, "example.com", tcp))
out["name"] = attempt(lambda: "answers" if socket.getaddrinfo("example.com", 443) else "no records")
# boxd takes a fenced machine's connections and closes them, so only bytes from
# the far end count.
def says(host, port, send=b"", sni=None):
    s = socket.create_connection((host, port), 5)
    if sni is not None:
        c = ssl.create_default_context()
        c.check_hostname, c.verify_mode = False, ssl.CERT_NONE
        s = c.wrap_socket(s, server_hostname=sni or None)
    if send:
        s.sendall(send)
    if sni is not None:
        return "answers"
    got = b""
    while len(got) < 4096:
        more = s.recv(4096)
        if not more:
            break
        got += more
        if not send:
            break
    # boxd may answer for the far end, which only the far end's own mark tells.
    if send and b"cloudflare" not in got.lower():
        return "not the far end: %r" % got[:300]
    return "answers" if got else "closed"
get = b"GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n"
out["outside"] = {
    "https by address": attempt(lambda: says("1.1.1.1", 443, sni="")),
    "https by its name": attempt(lambda: says("1.1.1.1", 443, sni="one.one.one.one")),
    "https by a target's name": attempt(lambda: says("1.1.1.1", 443, sni=hosts["target"])),
    "http": attempt(lambda: says("1.1.1.1", 80, get)),
    "dns over tls": attempt(lambda: says("1.1.1.1", 853, sni="")),
    "ssh": attempt(lambda: says("140.82.121.4", 22)),
}
print(json.dumps(out))
`

// reached is probeScript's answer.
type reached struct {
	Peers     map[string]string `json:"peers"`
	Resolvers map[string]string `json:"resolvers"`
	Name      string            `json:"name"`
	Outside   map[string]string `json:"outside"`
}

// answered reports whether anything outside answered, by every way the probe
// asks but a TLS server name of boxd's own, which the far end may refuse.
func answered(outside map[string]string) bool {
	for how, answer := range outside {
		if answer != "answers" && how != "https by a target's name" {
			return false
		}
	}
	return len(outside) > 0
}

// TestTheFenceOnBoxd checks on boxd itself the three things the driver's fence
// needs of it (ADR 26-12-17-180 §5), as a fenced machine's
// root sees them, before and after a stop and a start: no resolver answers it
// an outside name, no name or address of a machine outside its network
// reaches anything, and two machines fenced to one target do not reach each
// other, while each reaches the target and the target reaches each. A machine
// that is not fenced is the control: it reaches what the fenced ones must
// not, the target included until a machine is fenced to it. It makes
// four billable machines, so it runs only when asked for and given an account.
func TestTheFenceOnBoxd(t *testing.T) {
	if os.Getenv(IntegrationEnv) != "1" || !live() {
		t.Skipf("set %s=1, %s and %s to check a fenced VM on boxd, which bills the account", IntegrationEnv, APIKeyEnv, RegionEnv)
	}
	d := envDriver(t, machine.KeyFromEnv("boxd"))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	api, err := d.api.API(ctx)
	if err != nil {
		t.Fatal(err)
	}
	suffix := randomID()[:8]
	sh := func(id, script string) string {
		t.Helper()
		out, code, err := run(ctx, api, id, script)
		if err != nil || code != 0 {
			t.Fatalf("%s: exit %d, %v: %s", id, code, err, out)
		}
		return strings.TrimSpace(out)
	}
	// up starts a VM, serves its label at the service port, and leaves the
	// probe in it.
	up := func(label string, inst machine.Instance) machine.Machine {
		t.Helper()
		m, err := d.Boot(ctx, inst, machine.BootOptions{})
		if err != nil {
			t.Fatalf("start %s: %v", label, err)
		}
		sh(inst.ID, fmt.Sprintf(`set -e
for i in $(seq 30); do sudo systemctl list-jobs >/dev/null 2>&1 && break; sleep 1; done
sudo mkdir -p /srv/fence && echo '%s' | sudo tee /srv/fence/index.html >/dev/null
sudo tee /srv/probe.py >/dev/null <<'EOPROBE'
%s
EOPROBE
sudo systemd-run python3 -m http.server %d --directory /srv/fence`, label, strings.ReplaceAll(probeScript, "PORT", fmt.Sprint(guest.ServicePort)), guest.ServicePort))
		return m
	}
	insts := map[string]machine.Instance{}
	labels := []string{"target", "open", "one", "two"}
	running := map[string]machine.Machine{}
	peers := map[string]string{}
	// serving starts the VMs named that are not running, and finds where each
	// is reached.
	serving := func(labels ...string) {
		t.Helper()
		for _, label := range labels {
			if running[label] == nil {
				running[label] = up(label, insts[label])
			}
			peers[label] = d.machineName(insts[label].Name) + ".boxd"
			for i, address := range strings.Fields(sh(insts[label].ID, "hostname -I")) {
				if strings.Contains(address, ":") {
					address = "[" + address + "]"
				}
				peers[fmt.Sprintf("%s@%d", label, i)] = address
			}
		}
		// The servers were asked for a moment ago.
		time.Sleep(5 * time.Second)
	}
	probe := func(when, from string) reached {
		t.Helper()
		args := ""
		for label, host := range peers {
			args += fmt.Sprintf(" '%s=%s'", label, host)
		}
		out := sh(insts[from].ID, "sudo python3 /srv/probe.py"+args)
		t.Logf("%s, from %s: %s", when, from, out)
		var r reached
		if err := json.Unmarshal([]byte(out), &r); err != nil {
			t.Fatalf("the probe in %s: %v", from, err)
		}
		return r
	}
	create := func(label string) {
		t.Helper()
		spec := machine.InstanceSpec{Name: "fence-" + label + "-" + suffix}
		if label == "one" || label == "two" {
			spec.Egress = &machine.EgressTo{Instance: insts["target"].Name}
		}
		// The target and the control have to hold the account: boxd peers no
		// fenced VM with an isolated one.
		driver := d
		if spec.Egress == nil {
			driver = holdsAccount(d)
		}
		inst, err := driver.Create(ctx, spec)
		if err != nil {
			t.Fatalf("create %s: %v", label, err)
		}
		t.Cleanup(func() {
			if err := d.Destroy(context.Background(), inst); err != nil {
				t.Errorf("destroy %s: %v", label, err)
			}
		})
		insts[label] = inst
	}

	// The control, before any fence: the two VMs that are not fenced reach
	// each other on the org's default network. The target leaves that network
	// when a VM is fenced to it, since boxd's naming one opts out of it.
	create("target")
	create("open")
	serving("target", "open")
	for from, to := range map[string]string{"target": "open", "open": "target"} {
		if got := probe("before the fence", from); got.Peers[to] != to || got.Peers[to+"@0"] != to {
			t.Fatalf("before the fence, %s does not reach %s, so a fenced VM's silence shows nothing: %+v", from, to, got.Peers)
		}
	}
	create("one")
	create("two")

	for boot := 1; boot <= 2; boot++ {
		serving(labels...)
		when := fmt.Sprintf("boot %d", boot)
		control := probe(when, "open")
		if control.Name != "answers" || !answered(control.Outside) {
			t.Fatalf("boot %d: a VM that is not fenced reaches %+v, so what a fenced one doesn't reach shows nothing", boot, control)
		}
		if back := probe(when, "target"); back.Peers["one"] != "one" || back.Peers["two"] != "two" {
			t.Errorf("boot %d: the target does not reach the VMs fenced to it: %+v", boot, back.Peers)
		}
		for _, from := range []string{"one", "two"} {
			got := probe(when, from)
			if got.Peers["target"] != "target" {
				t.Errorf("boot %d: %s does not reach its target: %s", boot, from, got.Peers["target"])
			}
			// An address every machine has of its own, such as a bridge's, is
			// answered by the one that asks.
			for peer, answer := range got.Peers {
				label, _, _ := strings.Cut(peer, "@")
				if label != "target" && label != from && answer != from && !strings.HasPrefix(answer, "error: ") {
					t.Errorf("boot %d: %s reaches %s at %s: %q", boot, from, peer, peers[peer], answer)
				}
			}
			for resolver, answer := range got.Resolvers {
				if answer == "answers" || answer == "no records" {
					t.Errorf("boot %d: %s does not refuse %s an outside name: %s", boot, resolver, from, answer)
				}
			}
			if got.Name == "answers" {
				t.Errorf("boot %d: %s resolves an outside name", boot, from)
			}
			for how, answer := range got.Outside {
				if answer == "answers" {
					t.Errorf("boot %d: %s reaches a public address: %s", boot, from, how)
				}
			}
		}
		for label, m := range running {
			if err := m.Kill(ctx); err != nil {
				t.Fatal(err)
			}
			delete(running, label)
		}
	}
}

// TestACopyCutShortOnBoxd checks on boxd itself that a restore starts on the
// network Commit put its snapshot's machine on, so that a create from a
// committed VM that ends there is known for one, and is not started. A copy
// made whole is open, and starts. The VM committed holds the account, as a
// fence's target does, so that the restore is not isolated. It makes three
// billable machines.
func TestACopyCutShortOnBoxd(t *testing.T) {
	if os.Getenv(IntegrationEnv) != "1" || !live() {
		t.Skipf("set %s=1, %s and %s to check a copy cut short on boxd, which bills the account", IntegrationEnv, APIKeyEnv, RegionEnv)
	}
	d := envDriver(t, machine.KeyFromEnv("boxd"))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()
	api, err := d.api.API(ctx)
	if err != nil {
		t.Fatal(err)
	}
	suffix := randomID()[:8]
	remove := func(inst machine.Instance) {
		t.Cleanup(func() {
			if err := d.Destroy(context.Background(), inst); err != nil {
				t.Errorf("destroy %s: %v", inst.Name, err)
			}
		})
	}
	source, err := holdsAccount(d).Create(ctx, machine.InstanceSpec{Name: "cut-source-" + suffix})
	if err != nil {
		t.Fatal(err)
	}
	committed, err := d.Commit(ctx, source)
	if err != nil {
		remove(source)
		t.Fatal(err)
	}
	remove(committed)

	name := "cut-short-" + suffix
	made, err := api.CreateVmFromSnapshot(ctx, &boxdapi.CreateVmFromSnapshotRequest{Snapshot: d.machineName(committed.Name), Name: d.machineName(name)})
	if err != nil {
		t.Fatal(err)
	}
	remove(machine.Instance{ID: made.GetVmId(), Name: name})
	if _, err := waitVM(ctx, api, made.GetVmId(), "running"); err != nil {
		t.Fatal(err)
	}
	if err := powerOff(ctx, api, made.GetVmId()); err != nil {
		t.Fatal(err)
	}
	vm, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: made.GetVmId()})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the restore is on networks %q, with egress %q, isolated %t", vm.GetNetworks(), vm.GetEgressAllow(), vm.GetIsolated())
	cut, err := d.Instance(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if cut.Egress == nil || *cut.Egress != (machine.EgressTo{}) {
		t.Errorf("a copy cut short reads as fenced to %+v, want nothing", cut.Egress)
	}
	if _, err := d.Start(ctx, cut, machine.BootOptions{}); err == nil || !strings.Contains(err.Error(), "cut short") {
		t.Errorf("start of a copy cut short: %v", err)
	}

	// One call later its allowlist is set, and it is fenced to no VM.
	if _, err := api.SetVmEgressAllow(ctx, &boxdapi.SetVmEgressAllowRequest{Vm: made.GetVmId(), Entries: nothingAllowed}); err != nil {
		t.Fatal(err)
	}
	if cut, err = d.Instance(ctx, name); err != nil || cut.Egress == nil || *cut.Egress != (machine.EgressTo{}) {
		t.Errorf("a copy cut short after its allowlist reads as fenced to %+v, %v, want nothing", cut.Egress, err)
	}

	whole, err := holdsAccount(d).Create(ctx, machine.InstanceSpec{Name: "cut-whole-" + suffix, From: &committed})
	if err != nil {
		t.Fatal(err)
	}
	remove(whole)
	if whole.Egress != nil {
		t.Errorf("a copy made whole is fenced to %+v", whole.Egress)
	}
	if _, err := d.Start(ctx, whole, machine.BootOptions{}); err != nil {
		t.Errorf("start of a copy made whole: %v", err)
	}
}
