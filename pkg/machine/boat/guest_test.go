package boat

import (
	"bytes"
	"context"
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
)

// sshOf is the fake SSH server of the sandbox id, while it runs.
func (f *fakeAPI) sshOf(t *testing.T, id string) *fakeSSH {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.id == id && s.ssh != nil {
			return s.ssh
		}
	}
	t.Fatalf("sandbox %s runs no SSH server", id)
	return nil
}

// eventually waits up to five seconds for ok.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); {
		if time.Now().After(deadline) {
			t.Fatalf("after 5s, %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// running starts a VM on the fake and attaches to it.
func running(t *testing.T) (*fakeAPI, *Driver, machine.Instance, machine.Machine) {
	t.Helper()
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	return f, d, inst, m
}

// TestClosingAProcessKillsIt: the fake, as sudo does, ignores a signal
// sent over SSH, so a process ends only by killScript.
func TestClosingAProcessKillsIt(t *testing.T) {
	f, _, inst, m := running(t)
	srv := f.sshOf(t, inst.ID)
	p, err := m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"sleep", "300"}})
	if err != nil {
		t.Fatal(err)
	}
	procs := func() int { srv.mu.Lock(); defer srv.mu.Unlock(); return len(srv.procs) }
	eventually(t, "the process never ran", func() bool { return procs() == 1 })
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the process still runs after its Close", func() bool { return procs() == 0 })
}

// TestAMachineHoldsNoConnectionBetweenCalls: each operation dials, and its
// connection closes once it ends (REVIEW.md).
func TestAMachineHoldsNoConnectionBetweenCalls(t *testing.T) {
	f, _, inst, m := running(t)
	srv := f.sshOf(t, inst.ID)
	for range 2 {
		if code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); err != nil || code != 0 {
			t.Fatalf("true: %d, %v", code, err)
		}
	}
	open := func() int { srv.mu.Lock(); defer srv.mu.Unlock(); return srv.open }
	eventually(t, "a connection is still open between calls", func() bool { return open() == 0 })
	if _, err := m.Info(t.Context()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "Info's connection is still open", func() bool { return open() == 0 })
}

// TestAVMWhoseSSHIsDownCanStillBeStopped: Attach reads Boat alone, so a
// guest that does not answer is still killed.
func TestAVMWhoseSSHIsDownCanStillBeStopped(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	srv := f.sshOf(t, inst.ID)
	_ = srv.ln.Close()
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatalf("attach to a VM whose SSH server is down: %v", err)
	}
	if err := m.Kill(ctx); err != nil {
		t.Fatal(err)
	}
	if st, err := d.State(ctx, inst); err != nil || st != machine.StateStopped {
		t.Fatalf("after kill the VM is %v, %v; want stopped", st, err)
	}
}

// TestAStopWaitsUntilASandboxTakesIt: Boat refuses a stop of a sandbox
// still provisioning (409), so one is asked again until it is taken.
func TestAStopWaitsUntilASandboxTakesIt(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	if err := d.api.resume(ctx, inst.ID); err != nil {
		t.Fatal(err)
	}
	if err := d.stopWhenAble(ctx, inst.ID, true); err != nil {
		t.Fatalf("stop of a sandbox provisioning: %v", err)
	}
	if _, err := waitFor(ctx, d.api, inst.ID, d.poll, isState(stateArchived)); err != nil {
		t.Fatal(err)
	}
	if stops := f.requestsTo(http.MethodPost, "/stop"); len(stops) < 3 {
		t.Fatalf("%d stops, want Create's, the refused one, and the one taken", len(stops))
	}
}

// TestAListingCutShortFails: Boat saying it has more with no cursor is no
// complete listing, and an empty page with a cursor is read on.
func TestAListingCutShortFails(t *testing.T) {
	pages := map[string]string{
		"":   `{"sandboxes":[],"pageInfo":{"hasMore":true,"nextCursor":"c1"}}`,
		"c1": `{"sandboxes":[{"id":"bx_a","state":"archived"}],"pageInfo":{"hasMore":false,"nextCursor":null}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(pages[r.URL.Query().Get("cursor")]))
	}))
	t.Cleanup(srv.Close)
	a := newAPI(Config{BaseURL: srv.URL}, machine.StaticKey(machine.Key{Secret: fakeKey}), nil)
	if all, err := a.sandboxes(t.Context(), nil); err != nil || len(all) != 1 {
		t.Fatalf("past an empty page: %v, %v; want bx_a", all, err)
	}
	pages[""] = `{"sandboxes":[{"id":"bx_a","state":"archived"}],"pageInfo":{"hasMore":true,"nextCursor":null}}`
	if all, err := a.sandboxes(t.Context(), nil); err == nil {
		t.Fatalf("more with no cursor read as complete: %v", all)
	}
}

// TestTheGuestScriptsRunInAShell runs execScript and killScript with this
// host's sh, as the guest's root (no sudo): a command's input, output and
// exit code pass through, its pidfile goes once it ends, and killScript
// ends it and what it started.
func TestTheGuestScriptsRunInAShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no sh")
	}
	for _, tool := range []string{"sh", "setsid", "pkill"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s, which Boat's Ubuntu has", tool)
		}
	}
	dir := t.TempDir()
	pid := filepath.Join(dir, "run", "p1")
	run := func(argv ...string) *exec.Cmd {
		return exec.CommandContext(t.Context(), "sh", append([]string{"-c", execScript, "sh", dir, "", pid}, argv...)...) //nolint:gosec // G204: the test's own command
	}
	cmd := run("sh", "-c", `read x; echo "$x in $PWD"; exit 7`)
	cmd.Stdin = strings.NewReader("hi\n")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); cmd.ProcessState.ExitCode() != 7 {
		t.Fatalf("exit %v, want 7", err)
	}
	if got := strings.TrimSpace(out.String()); got != "hi in "+dir {
		t.Fatalf("output %q", got)
	}
	if _, err := os.Stat(pid); !os.IsNotExist(err) {
		t.Fatalf("the pidfile is left after the command ended: %v", err)
	}
	if code := run("true").Run(); code != nil {
		t.Fatalf("true: %v", code)
	}
	cmd = run("sh", "-c", "sleep 300 & sleep 300")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	kill := exec.CommandContext(t.Context(), "sh", "-c", killScript, "sh", pid) //nolint:gosec // G204: the test's own command
	if out, err := kill.CombinedOutput(); err != nil {
		t.Fatalf("killScript: %v: %s", err, out)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the command still runs after killScript")
	}
	if _, err := os.Stat(pid); !os.IsNotExist(err) {
		t.Fatalf("the pidfile is left after the kill: %v", err)
	}
}
