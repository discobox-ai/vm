package boat

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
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
		{2, 0, "small"},
		{0, 16 << 30, "large"},
	} {
		if got, err := sizeFor(c.cpus, c.memory); err != nil || got != c.want {
			t.Errorf("sizeFor(%d, %d) = %q, %v; want %q", c.cpus, c.memory, got, err, c.want)
		}
	}
	for _, c := range [][2]uint64{{2, 2 << 30}, {3, 4 << 30}, {32, 64 << 30}, {3, 0}, {0, 2 << 30}} {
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

// New takes Boat's one base, named or not, and refuses any other.
func TestNewTakesOnlyBoatsBase(t *testing.T) {
	for _, base := range []string{"", Base} {
		if _, err := New(machine.Config{Base: base, DriverConfig: json.RawMessage(`{}`)}); err != nil {
			t.Errorf("base %q: %v", base, err)
		}
	}
	_, err := New(machine.Config{Base: "ubuntu:24.04", DriverConfig: json.RawMessage(`{}`)})
	if !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("another base: %v, want ErrUnsupported", err)
	}
}

// A key issued without account rights is refused the limits, and Check
// still passes on the listing it could read.
func TestCheckPassesAKeyWithoutAccountRead(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	f.mu.Lock()
	f.noAccountRead = true
	f.mu.Unlock()
	if err := d.Check(context.Background()); err != nil {
		t.Fatalf("check with a key that may not read the account: %v", err)
	}
}

// A key without the ssh action fails a start at once, naming the refusal,
// rather than waiting out the SSH server's limit.
func TestAKeyWithoutSSHFailsAStartAtOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	f.mu.Lock()
	f.noSSH = true
	f.mu.Unlock()
	started := time.Now()
	_, err := d.Create(context.Background(), machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if !errors.Is(err, machine.ErrUnauthorized) || !strings.Contains(err.Error(), "cannot perform ssh") {
		t.Fatalf("a start with a key refused ssh: %v, want ErrUnauthorized naming ssh", err)
	}
	if waited := time.Since(started); waited > readyLimit/2 {
		t.Fatalf("a refused key failed after %s, waiting out the SSH server's limit", waited)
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
	words, err := unquote(commandLine(command("user", "/run/disco-vm/p", req)))
	if err != nil {
		t.Fatal(err)
	}
	want := append([]string{"sudo", "-n", "sh", "-c", execScript, "sh", "/tmp", "ubuntu", "/run/disco-vm/p", envScript}, req.Argv...)
	if strings.Join(words, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("command line %q, want %q", words, want)
	}
	if words, _ := unquote(commandLine(command("root", "/run/disco-vm/p", machine.ExecRequest{Argv: []string{"true"}}))); words[0] != "sh" {
		t.Fatalf("as root: %q, want no sudo", words)
	}
}

// TestACommitKeepsTheStoppedSandbox: the committed VM is the VM's stopped
// sandbox itself (ADR 26-12-08-916 §5): a commit forks nothing and deletes
// nothing, and a copy of it is a fork of that sandbox.
func TestACommitKeepsTheStoppedSandbox(t *testing.T) {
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
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if committed.ID != inst.ID || committed.Name != inst.Name {
		t.Fatalf("committed %+v: want the VM's own sandbox %s", committed, inst.ID)
	}
	f.mu.Lock()
	var calls []string
	for _, r := range f.requests {
		if r.Method == http.MethodDelete || strings.HasSuffix(r.URL.Path, "/fork") {
			calls = append(calls, r.Method+" "+r.URL.Path)
		}
	}
	f.mu.Unlock()
	if len(calls) != 0 {
		t.Fatalf("a commit made calls %v; want no fork and no delete", calls)
	}
	all, err := d.listed(ctx, d.poolLabels("vm"))
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].ID != inst.ID || all[0].State != stateArchived {
		t.Fatalf("after the commit the VM's sandboxes are %+v; want %s alone, stopped", all, inst.ID)
	}
	copied, err := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &committed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), copied) })
	if copied.ID == inst.ID || copied.From != "vm" {
		t.Fatalf("a copy of the committed VM is %+v: want a fork of its own, from vm", copied)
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

// TestACopyWithNoSizeKeepsTheCommittedVMsSize: a VM made from a committed
// VM with no size asked is forked at the committed VM's size, not Boat's
// default.
func TestACopyWithNoSizeKeepsTheCommittedVMsSize(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	ctx := context.Background()
	src, err := d.Create(ctx, machine.InstanceSpec{Name: "src", CPUs: 2, Memory: 4 << 30})
	if err != nil {
		t.Fatal(err)
	}
	committed, err := d.Commit(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	cp, err := d.Create(ctx, machine.InstanceSpec{Name: "cp", From: &committed})
	if err != nil {
		t.Fatal(err)
	}
	if cp.CPUs != 2 || cp.Memory != 4<<30 {
		t.Fatalf("a copy with no size asked has %d CPUs and %d bytes, want the committed VM's 2 and 4 GiB", cp.CPUs, cp.Memory)
	}
	for _, i := range []machine.Instance{cp, committed} {
		if err := d.Destroy(ctx, i); err != nil {
			t.Fatal(err)
		}
	}
}

// TestAMembersCapIsCapacity: an organization's cap on a member's sandboxes
// is a concurrency cap, machine.ErrCapacity at once, as the account's is.
func TestAMembersCapIsCapacity(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	f.mu.Lock()
	f.limitCode = codeMemberLimitReached
	f.mu.Unlock()
	if _, err := d.Create(context.Background(), machine.InstanceSpec{Name: "vm"}); !errors.Is(err, machine.ErrCapacity) {
		t.Fatalf("a create past a member's cap: %v, want ErrCapacity", err)
	}
}

// TestARateLimitedCreateRetriesUnderANewKey: a 429 made nothing, so its
// retry takes an idempotency key of its own.
func TestARateLimitedCreateRetriesUnderANewKey(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	f.mu.Lock()
	f.limitCode = "rate_limited"
	f.mu.Unlock()
	inst, err := d.Create(context.Background(), machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	creates := f.requestsTo(http.MethodPost, "/api/v1/sandboxes")
	if len(creates) != 2 || creates[0].Header.Get("Idempotency-Key") == creates[1].Header.Get("Idempotency-Key") {
		t.Fatalf("%d creates, want the limited one and a retry under a key of its own", len(creates))
	}
}

// TestKillStopsASandboxItCouldNotRead: a read that fails is no reason to
// leave the sandbox running.
func TestKillStopsASandboxItCouldNotRead(t *testing.T) {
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
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.failReads[inst.ID] = 1
	f.mu.Unlock()
	killCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := m.Kill(killCtx); err != nil {
		t.Fatalf("kill after a failed read: %v", err)
	}
	if st, err := d.State(ctx, inst); err != nil || st != machine.StateStopped {
		t.Fatalf("after kill the VM is %v, %v; want stopped", st, err)
	}
}

// TestKillIsBoundedWhileTheSandboxWontStop: killLimit bounds the whole
// Kill, the stop Boat will not yet take included, and the engine waits
// longer for it (Capabilities.KillLimit), so a Boat stop still under way is
// not abandoned and a Kill that runs out returns its own error (vm#385).
func TestKillIsBoundedWhileTheSandboxWontStop(t *testing.T) {
	if limit := (&Driver{}).Capabilities().KillLimit; limit <= waitLimit {
		t.Fatalf("Capabilities.KillLimit %s, want more than Kill's own bound, %s", limit, waitLimit)
	}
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
	setState := func(state string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			if s.id == inst.ID {
				s.state, s.next = state, ""
			}
		}
	}
	t.Cleanup(func() { setState(stateReady); _ = d.Destroy(context.Background(), inst) })
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	gm, ok := m.(*guestMachine)
	if !ok {
		t.Fatalf("Attach gave a %T", m)
	}
	// A sandbox Boat holds as still provisioning: its stop is refused 409,
	// and the kill tries again until its bound.
	setState("provisioning")
	gm.killLimit = 3 * time.Second
	start := time.Now()
	err = gm.Kill(ctx)
	if err == nil || !strings.Contains(err.Error(), "was not stopped within 3s") || !strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("a kill of a sandbox that will not stop: %v, want an error naming its bound", err)
	}
	if took := time.Since(start); took < gm.killLimit || took > gm.killLimit+5*time.Second {
		t.Fatalf("a kill bounded by %s returned after %s", gm.killLimit, took.Round(time.Second))
	}
}

// TestACallWhoseAnswerIsLostLeavesNothing: Boat takes a create or fork and
// its answer is lost (a 502), so the driver has no ID for what it made. It
// finds the sandbox by the token it labeled it with, behind a lagging
// listing, and removes it: a failed create or copy leaves nothing
// but the VM as it was.
func TestACallWhoseAnswerIsLostLeavesNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f := newFakeAPI(t, t.TempDir())
	f.lag = 50 * time.Millisecond
	d := f.driver(t, "p")
	ctx := context.Background()
	lose := func() {
		f.mu.Lock()
		f.loseAnswer = true
		f.mu.Unlock()
	}
	// only waits out the listing's lag, so a sandbox left is listed.
	only := func(name, want string) {
		t.Helper()
		time.Sleep(3 * f.lag)
		all, err := d.listed(ctx, d.poolLabels(name))
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, sb := range all {
			ids = append(ids, sb.ID)
		}
		if want == "" && len(ids) != 0 || want != "" && (len(ids) != 1 || ids[0] != want) {
			t.Fatalf("VM %s's sandboxes are %v; want %q alone", name, ids, want)
		}
	}

	lose()
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "fresh"}); err == nil {
		t.Fatal("a create whose answer was lost succeeded")
	}
	only("fresh", "")

	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), committed) })
	lose()
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "copy", From: &committed}); err == nil {
		t.Fatal("a copy whose fork's answer was lost succeeded")
	}
	only("copy", "")
	only("vm", committed.ID)

	for _, c := range f.requestsTo(http.MethodPost, "/fork") {
		if c.Header.Get("Idempotency-Key") == "" {
			t.Fatalf("a fork sent no idempotency key")
		}
	}
}

// TestARefusedCreateLooksForNothing: a create Boat refused made nothing,
// so the driver reads no listing for it.
func TestARefusedCreateLooksForNothing(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	cause := &apiError{Status: http.StatusBadRequest, Code: "invalid_request"}
	id, err := d.made(context.Background(), "vm", "token", statusError(cause))
	if id != "" || err == nil {
		t.Fatalf("made = %q, %v; want nothing and the refusal", id, err)
	}
	if lists := f.requestsTo(http.MethodGet, "/sandboxes"); len(lists) != 0 {
		t.Fatalf("a refused create read %d listings", len(lists))
	}
}

// hostedToken takes the token of a private port relayed to the guest's
// loopback at an https URL, as Boat answers one, and refuses any other
// answer without naming its URL, which holds the token.
func TestHostedTokenTakesOnlyAPrivateHTTPSPort(t *testing.T) {
	const token = "tok3n"
	ok := hosted{URL: "https://swift-otter-9021-7302.on.boat.dev?_token=" + token, Protected: true, Access: "private", Localhost: true}
	if got, err := hostedToken(ok); err != nil || got != token {
		t.Fatalf("hostedToken(%+v) = %q, %v; want %q", ok, got, err, token)
	}
	for what, h := range map[string]hosted{
		"http":         {URL: "http://swift-otter-9021-7302.on.boat.dev?_token=" + token, Protected: true, Access: "private", Localhost: true},
		"public":       {URL: "https://swift-otter-9021-7302.on.boat.dev", Access: "public", Localhost: true},
		"no token":     {URL: "https://swift-otter-9021-7302.on.boat.dev", Protected: true, Access: "private", Localhost: true},
		"not loopback": {URL: ok.URL, Protected: true, Access: "private"},
		"encoded":      {URL: "https://swift-otter-9021-7302.on.boat.dev?_token=a%2Bb", Protected: true, Access: "private", Localhost: true},
	} {
		_, err := hostedToken(h)
		if err == nil {
			t.Errorf("%s: hostedToken(%+v) took it", what, h)
		} else if strings.Contains(err.Error(), "on.boat.dev") || strings.Contains(err.Error(), token) {
			t.Errorf("%s: an error that holds the URL: %v", what, err)
		}
	}
}

// Service gives the port's hosted URL, as both URLs by default, with its
// token in the URL as the shared credential: the same at every call, with
// no ID and no expiry; and asks Boat to relay the port to the guest's
// loopback, where Listen has the service.
func TestServiceGivesTheSharedPortToken(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	// Boat hosts a port of a running sandbox alone; a created VM is
	// stopped, and its guest is not needed here, only Boat's reading.
	setState := func(state string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			if s.id == inst.ID {
				s.state = state
			}
		}
	}
	if _, err := d.Service(ctx, inst); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("Service of a created, stopped VM: %v, want ErrNotRunning", err)
	}
	setState(stateRunning)
	first, err := d.Service(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	c := first.Credential
	switch {
	case c == nil || !c.InURL() || c.ID != "" || !c.Expires.IsZero():
		t.Fatalf("a credential of %+v: want one in the URL with no ID and no expiry", c)
	case first.IngressURL == "" || first.PoolURL != "":
		t.Fatalf("a service of ingress %t and pool %t: want the ingress URL alone", first.IngressURL != "", first.PoolURL != "")
	case c.Check(first.IngressURL) != nil:
		t.Fatalf("a credential its URL can't carry: %v", c.Check(first.IngressURL))
	}
	again, err := d.Service(ctx, inst)
	if err != nil || again.IngressURL != first.IngressURL || again.Credential == nil || *again.Credential != *c {
		t.Fatalf("a second Service: %v, %v; want the first's URL and credential", again.Credential != nil, err)
	}
	f.mu.Lock()
	hosts := slices.Clone(f.hosts)
	f.mu.Unlock()
	if want := []fakeHost{{7302, true}, {7302, true}}; !slices.Equal(hosts, want) {
		t.Fatalf("hosted %+v: want port 7302 relayed to the guest's loopback, at each call", hosts)
	}
	if listen, err := d.Listen(ctx, inst); err != nil || listen != "tcp:127.0.0.1:7302" {
		t.Fatalf("Listen: %q, %v; want the guest's loopback", listen, err)
	}
	if err := d.RevokeCredential(ctx, "any"); !errors.Is(err, machine.ErrUnsupported) {
		t.Fatalf("RevokeCredential: %v, want ErrUnsupported", err)
	}
	// A VM that stops between the driver's read and its host call: Boat
	// answers 400 machine_not_running, which is ErrNotRunning too.
	f.mu.Lock()
	f.stopAtHost = true
	f.mu.Unlock()
	if _, err := d.Service(ctx, inst); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("Service of a VM stopped at its host call: %v, want ErrNotRunning", err)
	}
	// A VM stopped after its port was hosted answers ErrNotRunning.
	setState(stateArchived)
	if _, err := d.Service(ctx, inst); !errors.Is(err, machine.ErrNotRunning) {
		t.Fatalf("Service of a stopped VM: %v, want ErrNotRunning", err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
}

// TestIngressAskedOffIsTheVMsOwn: a VM whose ingress URL is asked off is
// given no URL, and no port is hosted for it, and a copy of it, asked nothing, takes its
// ingress from its own spec, not its source's label (ADR 26-12-08-916 §8).
func TestIngressAskedOffIsTheVMsOwn(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	ctx := context.Background()
	off := machine.URLRequests{Ingress: machine.URLRequest{Mode: machine.URLOff, Strict: true}}
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", URLs: off})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	// Stopped, it is given no URL either, and no error: there is none to
	// give, running or not.
	if s, err := d.Service(ctx, inst); err != nil || s.IngressURL != "" || s.PoolURL != "" {
		t.Fatalf("service of a stopped VM asked for no ingress URL: ingress %t, pool %t, %v; want none, and no error", s.IngressURL != "", s.PoolURL != "", err)
	}
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	copied, err := d.Create(ctx, machine.InstanceSpec{Name: "b", From: &committed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), copied) })
	// Boat hosts a port of a running sandbox alone; the guests are not
	// needed here, only Boat's reading.
	f.mu.Lock()
	for _, s := range f.sandboxes {
		s.state = stateRunning
	}
	f.mu.Unlock()
	s, err := d.Service(ctx, inst)
	if err != nil || s.IngressURL != "" || s.PoolURL != "" || s.Credential != nil {
		t.Fatalf("service of a VM asked for no ingress URL: ingress %t, pool %t, credential %t, %v; want none", s.IngressURL != "", s.PoolURL != "", s.Credential != nil, err)
	}
	f.mu.Lock()
	hosted := len(f.hosts)
	f.mu.Unlock()
	if hosted != 0 {
		t.Fatalf("hosted %d ports for a VM asked for no ingress URL, want none", hosted)
	}
	s, err = d.Service(ctx, copied)
	if err != nil || s.IngressURL == "" || s.PoolURL != "" {
		t.Fatalf("service of its copy, asked nothing: ingress %t, pool %t, %v; want the ingress URL alone", s.IngressURL != "", s.PoolURL != "", err)
	}
}
