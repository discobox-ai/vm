package machinetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// guestServer is the program the suite runs in a guest as its service: it
// listens where the guest's service file says and answers every request with
// its argument.
const guestServer = "github.com/discobox-ai/vm/internal/e2e/testdata/guestserver"

// serve has inst's service answer every request with answer, until the
// returned func or the end of t. In a guest that is a machine of its own it
// is guestServer, built here for the guest and run there. In a stand-in's
// (Config.HostGuest) it is this process, which listens where the guest would.
func serve(ctx context.Context, t *testing.T, cfg Config, driver machine.Driver, inst machine.Instance, m machine.Machine, answer string) func() {
	t.Helper()
	address, err := driver.Listen(ctx, inst)
	if err != nil {
		t.Fatalf("where %s's service listens: %v", inst.Name, err)
	}
	if cfg.HostGuest != "" {
		l, err := guest.Listen(address)
		if err != nil {
			t.Fatalf("listen on %s as %s's service: %v", address, inst.Name, err)
		}
		server := &http.Server{
			Handler:           http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, answer) }),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() { _ = server.Serve(l) }()
		stop := sync.OnceFunc(func() { _ = server.Close() })
		t.Cleanup(stop)
		return stop
	}
	info, err := m.Info(ctx)
	if err != nil {
		t.Fatalf("info of %s: %v", inst.Name, err)
	}
	// The engine writes it at every start, and the suite starts VMs with none.
	if err := guest.SetService(ctx, m, info.OS, address); err != nil {
		t.Fatalf("tell %s where its service listens: %v", inst.Name, err)
	}
	binary := filepath.Join(t.TempDir(), "guestserver")
	build := exec.CommandContext(ctx, "go", "build", "-o", binary, guestServer)
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+info.OS, "GOARCH="+info.Arch)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the guest's server for %s/%s: %v\n%s", info.OS, info.Arch, err, out)
	}
	body, err := os.ReadFile(binary) //nolint:gosec // G304: the suite's own build.
	if err != nil {
		t.Fatal(err)
	}
	dir := strings.TrimRight(cfg.ScratchDir, "/") + "/disco-vm-guestserver"
	if err := m.CopyTo(ctx, dir, tarOf(t, "guestserver", string(body))); err != nil {
		t.Fatalf("copy the server into %s: %v", inst.Name, err)
	}
	serveCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var out bytes.Buffer
		argv := []string{"sh", "-c", `chmod +x "$0" && exec "$0" "$1"`, dir + "/guestserver", answer}
		code, err := machine.Run(serveCtx, m, machine.ExecRequest{Argv: argv}, nil, &out, &out)
		if serveCtx.Err() == nil {
			t.Logf("%s's server ended: exit %d, %v\n%s", inst.Name, code, err, out.String())
		}
	}()
	stop := sync.OnceFunc(func() { cancel(); <-done })
	t.Cleanup(stop)
	return stop
}

// askService is what a GET of a service prints in m's guest: at the relay to
// the one instance it is fenced to where the driver has one
// (Config.GuestAgent), and otherwise at service's pool URL, with its
// credential. A service not reached prints no answer.
func askService(ctx context.Context, t *testing.T, cfg Config, guestOS machine.OS, m machine.Machine, service machine.Service) string {
	t.Helper()
	return askServiceAt(ctx, t, cfg, guestOS, m, service, "")
}

// askServiceFenced is askService from a fenced guest, which dials the
// service's host at Config.FencedAddress where no resolver answers it one.
func askServiceFenced(ctx context.Context, t *testing.T, cfg Config, guestOS machine.OS, m machine.Machine, service machine.Service) string {
	t.Helper()
	return askServiceAt(ctx, t, cfg, guestOS, m, service, cfg.FencedAddress)
}

// askFronted is what a fenced guest gets for a service it may not reach, asked
// through its target's connection: the target's name in TLS, and the other's
// in the Host header, with the other's credential.
func askFronted(ctx context.Context, t *testing.T, cfg Config, m machine.Machine, target, other machine.Service) string {
	t.Helper()
	to, err := url.Parse(target.PoolURL)
	if err != nil {
		t.Fatal("a pool URL that does not parse")
	}
	u, err := url.Parse(other.PoolURL)
	if err != nil {
		t.Fatal("a pool URL that does not parse")
	}
	argv := []string{"curl", "-sSk", "--http1.1", "--noproxy", "*", "--connect-timeout", "10", "--max-time", "20", "--connect-to", to.Hostname() + "::" + cfg.FencedAddress + ":", "-H", "Host: " + u.Host}
	if c := other.Credential; c != nil && !c.InURL() {
		argv = append(argv, "-H", c.Header+": "+c.Token)
	}
	return runAsk(ctx, t, m, append(argv, target.PoolURL))
}

func askServiceAt(ctx context.Context, t *testing.T, cfg Config, guestOS machine.OS, m machine.Machine, service machine.Service, address string) string {
	t.Helper()
	var argv []string
	if cfg.GuestAgent != "" {
		argv = askPort(cfg, guestOS, guest.TargetPort)
	} else {
		argv = []string{"curl", "-sSk", "--http1.1", "--noproxy", "*", "--connect-timeout", "10", "--max-time", "20"}
		if c := service.Credential; c != nil && !c.InURL() {
			argv = append(argv, "-H", c.Header+": "+c.Token)
		}
		if address != "" {
			u, err := url.Parse(service.PoolURL)
			if err != nil {
				t.Fatal("a pool URL that does not parse")
			}
			argv = append(argv, "--connect-to", u.Hostname()+"::"+address+":")
		}
		argv = append(argv, service.PoolURL)
	}
	return runAsk(ctx, t, m, argv)
}

// askPort is the command that sends a GET to a port of the host's.
func askPort(cfg Config, guestOS machine.OS, port uint32) []string {
	if guestOS == machine.Windows {
		return []string{"powershell", "-NoProfile", "-Command", fmt.Sprintf("\"GET / HTTP/1.0`r`nHost: guest`r`n`r`n\" | & '%s' dial-host %d", cfg.GuestAgent, port)}
	}
	return []string{"/bin/sh", "-c", `printf 'GET / HTTP/1.0\r\nHost: guest\r\n\r\n' | "$0" dial-host "$1"`, cfg.GuestAgent, fmt.Sprint(port)}
}

func runAsk(ctx context.Context, t *testing.T, m machine.Machine, argv []string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var out bytes.Buffer
	if _, err := machine.Run(ctx, m, machine.ExecRequest{Argv: argv}, nil, &out, &out); err != nil {
		t.Fatalf("ask from inside the guest: %v\n%s", err, out.String())
	}
	return out.String()
}

// reaches asks until the answer is want, for up to a minute: a service just
// started may not listen yet.
func reaches(t *testing.T, what, want string, ask func() string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		got := ask()
		if strings.Contains(got, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is not reached: %q, want %q", what, got, want)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// getSocketURL is the body of a GET at a URL of this host's, a socket's or a
// loopback address, or the error as text.
func getSocketURL(ctx context.Context, socket string) string {
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return machine.DialURL(ctx, socket) },
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://guest/", nil)
	if err != nil {
		return err.Error()
	}
	resp, err := client.Do(req)
	if err != nil {
		return err.Error()
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// refusedEgress fails t unless a create of spec is refused with want, and
// makes nothing.
func refusedEgress(ctx context.Context, t *testing.T, driver machine.Driver, spec machine.InstanceSpec, want error, what string) {
	t.Helper()
	inst, err := driver.Create(ctx, spec)
	if err == nil {
		remove(t, driver, inst)
	}
	if !errors.Is(err, want) {
		t.Fatalf("a create fenced to %s: %v, want %v", what, err, want)
	}
	if left, err := driver.Instance(ctx, spec.Name); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("a refused create fenced to %s left %+v: %v, want ErrNotFound", what, left, err)
	}
}

// resolveScript looks for a name resolved, or a resolver that answers, from
// inside a fenced guest, and exits 1 at any, and 2 where the guest has not the
// tools to look. It asks the guest's own resolver
// for a name, then sends a DNS query for example.com over UDP and TCP to every
// resolver resolv.conf names and to 8.8.8.8 and 1.1.1.1. A resolver of the
// provider's own may refuse the query (REFUSED, RCODE 5), as boxd's does, which
// also names the target. Any other reply fails, one with no records included:
// the resolver may have sent the name on, which carries data out.
const resolveScript = `
for tool in timeout getent od awk tr head; do
	command -v $tool >/dev/null || { echo "no $tool to look for a resolver with"; exit 2; }
done
open=0
if timeout 10 getent hosts example.com; then echo "example.com resolved"; open=1; fi
query='\x12\x34\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\x07example\x03com\x00\x00\x01\x00\x01'
# ask PROTO RESOLVER prints the first bytes of the reply, a TCP one's length
# left out, or "connected" for a TCP connection with no reply.
ask() {
	timeout 5 bash -c '
		exec 3<>"/dev/$0/$1/53" || exit
		if [ "$0" = udp ]; then printf "$2" >&3; head -c 8 <&3 | od -An -v -tu1; exit; fi
		echo connected
		printf "\x00\x1d$2" >&3; head -c 10 <&3 | od -An -v -tu1 -j 2
	' "$1" "$2" "$query" 2>/dev/null
}
for r in $(awk '$1 == "nameserver" {print $2}' /etc/resolv.conf) 8.8.8.8 1.1.1.1; do
	for proto in udp tcp; do
		reply=$(ask $proto "$r" | tr -s ' \n' ' ')
		[ -z "$reply" ] && continue
		# The fourth byte's low half is the RCODE.
		set -- ${reply#connected}
		if [ $(( ${4:-0} & 15 )) = 5 ] && [ "$r" != 8.8.8.8 ] && [ "$r" != 1.1.1.1 ]; then continue; fi
		echo "$r answered over $proto: $reply"; open=1
	done
done
exit $open
`
