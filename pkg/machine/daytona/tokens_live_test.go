package daytona

import (
	"context"
	"net/http"
	"os"
	"strconv"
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

// TestTokensAfterACommit checks against Daytona itself what a commit does to
// service tokens, for #263's review: a token from before a commit is refused
// at the committed VM's URL and at the URL of a VM made from it, and a fresh
// token of each is accepted; a live URL answers 401 to no token and to a
// wrong one. It needs DAYTONA_API_KEY and DAYTONA_REGION, as TestConformance
// does, and removes what it makes.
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
	status := func(url string, cred *machine.Credential, token string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if cred != nil {
			req.Header.Set(cred.Header, token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	// serve starts the guest's server and waits until a fresh token reaches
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
			got := status(svc.PoolURL, svc.Credential, svc.Credential.Token)
			if got == http.StatusOK {
				return svc
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s's server answers %d with a fresh token", inst.Name, got)
			}
			time.Sleep(2 * time.Second)
		}
	}
	want := func(what, url string, cred *machine.Credential, token string, codes ...int) {
		t.Helper()
		got := status(url, cred, token)
		for _, c := range codes {
			if got == c {
				t.Logf("%s: %d", what, got)
				return
			}
		}
		t.Errorf("%s: %d, want one of %v", what, got, codes)
	}

	src := "src-" + suffix
	made = append(made, src)
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: src, Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	old := serve(inst)
	t.Logf("%s (%s) serves at %s", src, inst.ID, old.PoolURL)
	want("a live URL with no token", old.PoolURL, nil, "", http.StatusUnauthorized)
	want("a live URL with a wrong token", old.PoolURL, old.Credential, "not-"+old.Credential.Token, http.StatusUnauthorized)
	want("a live URL with its token", old.PoolURL, old.Credential, old.Credential.Token, http.StatusOK)

	if err := d.stopAndWait(ctx, inst.ID); err != nil {
		t.Fatal(err)
	}
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("committed %s: %s, a fork of %s", src, committed.ID, inst.ID)
	want("the old sandbox's URL with the token from before", old.PoolURL, old.Credential, old.Credential.Token, http.StatusNotFound, http.StatusUnauthorized)

	// The committed VM, started: the caller never starts one, so this is the
	// worst case, a replacement running under the VM's name.
	if _, err := d.Start(ctx, committed, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	repl := serve(committed)
	t.Logf("the committed VM serves at %s", repl.PoolURL)
	want("the committed VM's URL with the token from before", repl.PoolURL, repl.Credential, old.Credential.Token, http.StatusUnauthorized)
	want("the committed VM's URL with no token", repl.PoolURL, nil, "", http.StatusUnauthorized)
	want("the committed VM's URL with its fresh token", repl.PoolURL, repl.Credential, repl.Credential.Token, http.StatusOK)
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
	t.Logf("%s (%s), made from the committed VM, serves at %s", child, cinst.ID, csvc.PoolURL)
	want("a VM made from the committed one, with the token from before the commit", csvc.PoolURL, csvc.Credential, old.Credential.Token, http.StatusUnauthorized)
	want("a VM made from the committed one, with the committed VM's token", csvc.PoolURL, csvc.Credential, repl.Credential.Token, http.StatusUnauthorized)
	want("a VM made from the committed one, with a wrong token", csvc.PoolURL, csvc.Credential, "not-"+csvc.Credential.Token, http.StatusUnauthorized)
	want("a VM made from the committed one, with its fresh token", csvc.PoolURL, csvc.Credential, csvc.Credential.Token, http.StatusOK)
}

// appendWriter appends to *b.
type appendWriter struct{ b *[]byte }

func (w appendWriter) Write(p []byte) (int, error) { *w.b = append(*w.b, p...); return len(p), nil }

// writerTo is an appendWriter to *b.
func writerTo(b *[]byte) appendWriter { return appendWriter{b} }
