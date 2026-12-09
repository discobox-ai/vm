package boat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

func TestSizeForTakesOnlyBoatsSizes(t *testing.T) {
	for _, c := range []struct {
		cpus   int
		memory uint64
		want   string
	}{
		{0, 0, "default"},
		{2, 4 << 30, "small"},
		{4, 8 << 30, "default"},
		{8, 16 << 30, "large"},
		{16, 32 << 30, "xlarge"},
	} {
		if got, err := sizeFor(c.cpus, c.memory); err != nil || got != c.want {
			t.Errorf("sizeFor(%d, %d) = %q, %v; want %q", c.cpus, c.memory, got, err, c.want)
		}
	}
	for _, c := range [][2]uint64{{2, 2 << 30}, {3, 4 << 30}, {32, 64 << 30}, {2, 0}} {
		if got, err := sizeFor(int(c[0]), c[1]); !errors.Is(err, machine.ErrUnsupported) {
			t.Errorf("sizeFor(%d, %d) = %q, %v; want ErrUnsupported", c[0], c[1], got, err)
		}
	}
}

func TestValidate(t *testing.T) {
	if err := Validate(json.RawMessage(`{}`)); err != nil {
		t.Fatalf("an empty configuration: %v", err)
	}
	if err := Validate(json.RawMessage(`{"baseUrl":"https://boat.example"}`)); err != nil {
		t.Fatalf("a base URL: %v", err)
	}
	if err := Validate(json.RawMessage(`{"region":"eu"}`)); err == nil {
		t.Fatal("a field the driver does not have was taken")
	}
}

func TestNewRefusesABase(t *testing.T) {
	_, err := New(machine.Config{Base: "ubuntu:24.04", DriverConfig: json.RawMessage(`{}`)})
	if !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("a base: %v, want ErrUnsupported", err)
	}
}

func TestARateLimitIsWaitedOut(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	f.mu.Lock()
	f.limitOnce = true
	f.mu.Unlock()
	started := time.Now()
	if err := d.Check(context.Background()); err != nil {
		t.Fatalf("check after a 429: %v", err)
	}
	if time.Since(started) < time.Second {
		t.Fatal("the call did not wait out the Retry-After")
	}
}

func TestTheConcurrencyCapIsErrCapacity(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	f.maxActive = 1
	d := f.driver(t, "p")
	ctx := context.Background()
	first, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), first) })
	started := time.Now()
	_, err = d.Create(ctx, machine.InstanceSpec{Name: "b"})
	if !errors.Is(err, machine.ErrCapacity) {
		t.Fatalf("a create past the cap: %v, want ErrCapacity", err)
	}
	if time.Since(started) > 10*time.Second {
		t.Fatal("a create past the cap waited for a slot")
	}
}

func TestDeleteNamesTheSandbox(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	deletes := f.requestsTo(http.MethodDelete, "/sandboxes/"+inst.ID)
	if len(deletes) != 1 || deletes[0].Header.Get("X-Ascii-Confirm-Delete") != inst.ID {
		t.Fatalf("deletes of %s: %d, want one confirming it", inst.ID, len(deletes))
	}
	if _, err := d.Instance(ctx, "a"); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("a VM destroyed: %v, want ErrNotFound", err)
	}
}

func TestAnErrorKeepsBoatsCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusConflict, "sandbox_running_stop_first", "Stop the sandbox first.")
	}))
	t.Cleanup(srv.Close)
	a := newAPI(Config{BaseURL: srv.URL}, machine.StaticKey(machine.Key{Secret: fakeKey}), nil)
	err := a.stop(context.Background(), "bx_23456789", false)
	if !isConflict(err) || !strings.Contains(err.Error(), "sandbox_running_stop_first") || !strings.Contains(err.Error(), "req_fake") {
		t.Fatalf("a conflict: %v", err)
	}
}

func TestARefusedKeyIsUnauthorized(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	config := json.RawMessage(`{"baseUrl":"` + f.srv.URL + `"}`)
	d, err := New(machine.Config{Pool: "p", DriverConfig: config, Keys: machine.StaticKey(machine.Key{Secret: "boat_wrong"})})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Check(context.Background()); !errors.Is(err, machine.ErrUnauthorized) {
		t.Fatalf("check with a key Boat refuses: %v, want ErrUnauthorized", err)
	}
}

func TestNoRedirectIsFollowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	a := newAPI(Config{BaseURL: srv.URL}, machine.StaticKey(machine.Key{Secret: fakeKey}), nil)
	if _, err := a.sandbox(context.Background(), "bx_23456789"); err == nil || !strings.Contains(err.Error(), "refused a redirect") {
		t.Fatalf("a redirect: %v", err)
	}
}

func TestCommandLineRoundTrips(t *testing.T) {
	req := machine.ExecRequest{Argv: []string{"sh", "-c", `echo "it's $X"`}, Env: []string{"X=a b"}, Dir: "/tmp", User: "ubuntu"}
	words, err := unquote(commandLine(command("user", req)))
	if err != nil {
		t.Fatal(err)
	}
	want := append([]string{"sudo", "-n", "sh", "-c", execScript, "sh", "/tmp", "ubuntu", "env", "X=a b"}, req.Argv...)
	if strings.Join(words, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("command line %q, want %q", words, want)
	}
	if words, _ := unquote(commandLine(command("root", machine.ExecRequest{Argv: []string{"true"}}))); words[0] != "sh" {
		t.Fatalf("as root: %q, want no sudo", words)
	}
}

// TestACommitRemovesAForkLeftByAnEarlierOne: a commit cut short leaves its
// fork beside the VM, newer, so not the VM; the next commit removes it, and
// the VM is the one fork left.
func TestACommitRemovesAForkLeftByAnEarlierOne(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	old, err := d.sandboxOf(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	// The fork of a commit that stopped before it deleted the old sandbox.
	left, err := d.api.fork(ctx, old.ID, forkSandbox{Labels: old.Labels}, "left")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.waitListed(ctx, "vm", left, true); err != nil {
		t.Fatal(err)
	}
	if vm, err := d.Instance(ctx, "vm"); err != nil || vm.ID != old.ID {
		t.Fatalf("with a commit's fork left, the VM is %+v, %v; want sandbox %s", vm, err, old.ID)
	}
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if committed.ID == old.ID || committed.ID == left {
		t.Fatalf("committed %+v: want a new fork, not %s or %s", committed, old.ID, left)
	}
	all, err := d.listed(ctx, d.poolLabels("vm"))
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].ID != committed.ID || all[0].State != stateArchived {
		t.Fatalf("after the commit the VM's sandboxes are %+v; want %s alone, stopped", all, committed.ID)
	}
	if err := d.Destroy(ctx, committed); err != nil {
		t.Fatal(err)
	}
}

func TestACommitOfARunningVMIsRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	if _, err := d.Commit(ctx, inst); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("a commit of a running VM: %v, want refused", err)
	}
	if forks := f.requestsTo(http.MethodPost, "/fork"); len(forks) != 0 {
		t.Fatalf("a refused commit forked %d times", len(forks))
	}
}

// TestAFreeTrialGetsAnAutoStop: Boat refuses a free trial's sandbox that
// never stops, so the driver asks again with two hours, and keeps that for
// every later create, fork and resume.
func TestAFreeTrialGetsAnAutoStop(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f := newFakeAPI(t, t.TempDir())
	f.trial = true
	d := f.driver(t, "p")
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	creates := f.requestsTo(http.MethodPost, "/api/v1/sandboxes")
	if len(creates) != 2 || creates[0].Header.Get("Idempotency-Key") == creates[1].Header.Get("Idempotency-Key") {
		t.Fatalf("%d creates, want the refused one and one with an auto-stop under a key of its own", len(creates))
	}
	if resumes := f.requestsTo(http.MethodPost, "/resume"); len(resumes) != 1 {
		t.Fatalf("%d resumes, want one, taken with the auto-stop learned at the create", len(resumes))
	}
}
