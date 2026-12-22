package daytona

import (
	"context"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/guest"
	"github.com/discobox-ai/vm/pkg/machine"
)

// serveScript runs an HTTP server on guest.ServicePort under systemd, as a
// unit of its own that outlives the exec, with whichever server the base
// has.
const serveScript = `port=$1
if command -v python3 >/dev/null 2>&1; then
	exec systemd-run --unit=disco-vm-token-check --collect python3 -m http.server "$port" --bind 0.0.0.0 --directory /
fi
exec systemd-run --unit=disco-vm-token-check --collect busybox httpd -f -p "$port" -h /`

// TestTokensAfterACommit checks against Daytona itself what its signed
// preview URLs answer: a URL as given reaches the service, one with a wrong
// token does not, a stopped VM is not woken even by its own URL, and after a
// commit no URL from before reaches the committed VM or a VM made from it.
// It needs DAYTONA_API_KEY and DAYTONA_REGION, as TestConformance does, and
// removes what it makes.
func TestTokensAfterACommit(t *testing.T) {
	if os.Getenv(APIKeyEnv) == "" || os.Getenv(RegionEnv) == "" {
		t.Skipf("set %s and %s to check tokens against Daytona", APIKeyEnv, RegionEnv)
	}
	config, err := machine.ConfigFromValues("daytona", machine.ConfigFromEnv("daytona"))
	if err != nil {
		t.Fatal(err)
	}
	d, err := New(machine.Config{Pool: "tokens", Base: os.Getenv(machine.BaseEnv), Keys: machine.KeyFromEnv("daytona"), DriverConfig: config})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Minute)
	defer cancel()
	suffix := fsutil.RandomHex(3)
	var made []string
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer ccancel()
		for _, name := range made {
			if inst, err := d.Instance(cctx, name); err == nil {
				if err := d.Destroy(cctx, inst); err != nil {
					t.Errorf("destroy %s: %v", name, err)
				}
			}
		}
	})
	client := &http.Client{Timeout: 30 * time.Second}
	// status is what url answers, 0 where no connection is made. No log
	// or failure names the URL, which holds its token.
	status := func(url string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal("a URL no request can be made for")
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	// serve starts the guest's server and waits until a fresh URL reaches
	// it, and returns the VM's service.
	serve := func(inst machine.Instance) machine.Service {
		t.Helper()
		m, err := d.Attach(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
		var out []byte
		code, err := machine.Run(ctx, m, script(serveScript, strconv.Itoa(int(guest.ServicePort))), nil, writerTo(&out), writerTo(&out))
		if err != nil || code != 0 {
			t.Fatalf("serve in %s: %d, %v: %s", inst.Name, code, err, out)
		}
		svc, err := d.Service(ctx, inst)
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Minute)
		for {
			got := status(svc.IngressURL)
			if got == http.StatusOK {
				return svc
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s's server answers %d at a fresh URL", inst.Name, got)
			}
			time.Sleep(2 * time.Second)
		}
	}
	want := func(what, url string, codes ...int) {
		t.Helper()
		got := status(url)
		if slices.Contains(codes, got) {
			t.Logf("%s: %d", what, got)
			return
		}
		t.Errorf("%s: %d, want one of %v", what, got, codes)
	}
	// wrong is svc's URL with another token of its length in its token's
	// place.
	wrong := func(svc machine.Service) string {
		return strings.Replace(svc.IngressURL, svc.Credential.Token, strings.Repeat("0", len(svc.Credential.Token)), 1)
	}
	// refused is every way a URL with no honored token is refused before
	// the guest, whose server answers / with 200: Daytona answers 404.
	refused := []int{http.StatusNotFound}
	// stays checks a VM asked for at its URL stays stopped.
	stays := func(what string, inst machine.Instance) {
		t.Helper()
		time.Sleep(10 * time.Second)
		sb, err := d.api.sandbox(ctx, inst.ID)
		if err != nil || sb.Status != statusStopped {
			t.Errorf("%s: %s is %q (%v), want stopped", what, inst.Name, sb.Status, err)
		}
	}

	src := "src-" + suffix
	made = append(made, src)
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: src, Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	old := serve(inst)
	t.Logf("%s (%s) serves, its URL until %s", src, inst.ID, old.Credential.Expires)
	want("a live URL with a wrong token", wrong(old), refused...)
	want("a live URL as given", old.IngressURL, http.StatusOK)
	// A hostname with no token in it names no sandbox: Daytona's proxy
	// fails to reach it, and the guest's server, which answers 200, never
	// sees it.
	want("a live URL with its token removed", strings.Replace(old.IngressURL, old.Credential.Token, "", 1), http.StatusBadGateway)

	if err := d.stopAndWait(ctx, inst.ID); err != nil {
		t.Fatal(err)
	}
	want("a stopped VM's URL", old.IngressURL, http.StatusConflict)
	stays("after its own URL", inst)
	stopped, err := d.Service(ctx, inst)
	if err != nil {
		t.Fatalf("the service of a stopped VM: %v", err)
	}
	want("a stopped VM's URL, made while it is stopped", stopped.IngressURL, http.StatusConflict)
	stays("after a URL made while stopped", inst)

	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("committed %s: %s, a fork of %s", src, committed.ID, inst.ID)
	want("the URL from before a commit", old.IngressURL, refused...)

	// The committed VM, started: the caller never starts one, so this is the
	// worst case, a replacement running under the VM's name.
	if _, err := d.Start(ctx, committed, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	repl := serve(committed)
	want("the URL from before a commit, the committed VM running", old.IngressURL, refused...)
	want("the committed VM's URL with a wrong token", wrong(repl), refused...)
	want("the committed VM's fresh URL", repl.IngressURL, http.StatusOK)
	if err := d.stopAndWait(ctx, committed.ID); err != nil {
		t.Fatal(err)
	}

	child := "child-" + suffix
	made = append(made, child)
	from := committed
	cinst, err := d.Create(ctx, machine.InstanceSpec{Name: child, From: &from, Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	csvc := serve(cinst)
	want("a VM made from the committed one, at its fresh URL", csvc.IngressURL, http.StatusOK)
	want("the committed VM's URL, stopped, with a VM made from it running", repl.IngressURL, http.StatusConflict)
	stays("after a VM was made from it", committed)

	if err := d.Destroy(ctx, cinst); err != nil {
		t.Fatal(err)
	}
	want("a destroyed VM's URL", csvc.IngressURL, refused...)
}

// appendWriter appends to *b.
type appendWriter struct{ b *[]byte }

func (w appendWriter) Write(p []byte) (int, error) { *w.b = append(*w.b, p...); return len(p), nil }

// writerTo is an appendWriter to *b.
func writerTo(b *[]byte) appendWriter { return appendWriter{b} }
