package boat

import (
	"bytes"
	"context"
	"errors"
	"io"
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

// TestACloseWhoseKillFailsSaysSoEveryTime: a Close whose kill failed says
// the process may still run, and a second Close gives the same answer,
// not nil.
func TestACloseWhoseKillFailsSaysSoEveryTime(t *testing.T) {
	_, _, _, m := running(t)
	p, err := m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"sleep", "300"}})
	if err != nil {
		t.Fatal(err)
	}
	sp, ok := p.(*sshProcess)
	if !ok {
		t.Fatalf("Exec returned a %T", p)
	}
	kill := sp.kill
	t.Cleanup(func() { _ = kill() })
	refused := errors.New("the kill was refused")
	sp.kill = func() error { return refused }
	for i := range 2 {
		if err := p.Close(); !errors.Is(err, refused) {
			t.Fatalf("Close %d = %v, want the kill's error", i+1, err)
		}
	}
}

// TestAKillWithNoPidfileFails: a process that wrote no pidfile may start
// yet, so a kill that finds none says so, and Close with it, rather than
// answer the process gone: a copy over exec takes a Close's nil as the
// process gone, and cleans up under it.
func TestAKillWithNoPidfileFails(t *testing.T) {
	_, _, _, m := running(t)
	gm, ok := m.(*guestMachine)
	if !ok {
		t.Fatalf("Attach returned a %T", m)
	}
	if err := gm.killProcess(pidDir + "/never-started"); err == nil {
		t.Fatal("a kill of a process that wrote no pidfile answered it gone")
	}
	if runtime.GOOS == "windows" {
		return
	}
	if _, err := exec.LookPath("sh"); err != nil {
		return
	}
	kill := exec.CommandContext(t.Context(), "sh", "-c", killScript, "sh", filepath.Join(t.TempDir(), "absent")) //nolint:gosec // G204: the test's own command
	if err := kill.Run(); err == nil || kill.ProcessState.ExitCode() != killNoPidfile {
		t.Fatalf("killScript with no pidfile: %v, want exit %d", err, killNoPidfile)
	}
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
// exit code pass through, its pidfile is removed by the next run once it
// has ended, and killScript ends it and what it started.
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
	run := func(pid string, argv ...string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), "sh", append([]string{"-c", execScript, "sh", dir, "", pid, envScript}, argv...)...) //nolint:gosec // G204: the test's own command
		cmd.Stdin = strings.NewReader("\n")                                                                                          // envScript's line, no variables
		return cmd
	}
	cmd := run(pid, "sh", "-c", `read x; echo "$x in $PWD"; exit 7`)
	cmd.Stdin = strings.NewReader("\nhi\n")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); cmd.ProcessState.ExitCode() != 7 {
		t.Fatalf("exit %v, want 7", err)
	}
	if got := strings.TrimSpace(out.String()); got != "hi in "+dir {
		t.Fatalf("output %q", got)
	}
	if code := run(filepath.Join(dir, "run", "p2"), "true").Run(); code != nil {
		t.Fatalf("true: %v", code)
	}
	if _, err := os.Stat(pid); !os.IsNotExist(err) {
		t.Fatalf("the pidfile of a command that ended is left after the next run: %v", err)
	}
	cmd = run(pid, "sh", "-c", "sleep 300 & sleep 300")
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

	// A command that ends and leaves a child holding its output: the
	// leader is gone (reaped by a parent, as sudo does in the guest), and
	// killScript still kills the child.
	pid = filepath.Join(dir, "run", "p3")
	cmd = exec.CommandContext(t.Context(), "sh", "-c", `sh "$@"; exit $?`, "sh", //nolint:gosec // G204: the test's own command
		"-c", execScript, "sh", dir, "", pid, envScript, "sh", "-c", "sleep 300 & echo started")
	cmd.Stdin = strings.NewReader("\n")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line := make([]byte, 8)
	if _, err := stdout.Read(line); err != nil {
		t.Fatal(err)
	}
	ended = make(chan error, 1)
	go func() { _, _ = io.Copy(io.Discard, stdout); ended <- cmd.Wait() }()
	select {
	case <-ended:
		t.Fatal("the output closed with the background child still running")
	case <-time.After(300 * time.Millisecond):
	}
	if code := run(filepath.Join(dir, "run", "p4"), "true").Run(); code != nil {
		t.Fatalf("true: %v", code)
	}
	if _, err := os.Stat(pid); err != nil {
		t.Fatalf("a later run removed the pidfile of a session still running: %v", err)
	}
	kill = exec.CommandContext(t.Context(), "sh", "-c", killScript, "sh", pid) //nolint:gosec // G204: the test's own command
	if out, err := kill.CombinedOutput(); err != nil {
		t.Fatalf("killScript: %v: %s", err, out)
	}
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the background child still holds the output after killScript")
	}
}

// TestARefusedResumeIsNotTakenBack: a resume Boat refused (another caller
// started the VM first) did nothing, so Start sends no stop, which would
// stop the other caller's VM.
func TestARefusedResumeIsNotTakenBack(t *testing.T) {
	if testing.Short() {
		t.Skip("boots the fake's guests")
	}
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p")
	inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	stops := len(f.requestsTo(http.MethodPost, "/stop"))
	f.mu.Lock()
	f.refuseResume = true
	f.mu.Unlock()
	if _, err := d.Start(t.Context(), inst, machine.BootOptions{}); err == nil {
		t.Fatal("a refused resume started")
	}
	if n := len(f.requestsTo(http.MethodPost, "/stop")); n != stops {
		t.Fatalf("%d stops after a refused resume, want none", n-stops)
	}
	if st, err := d.State(t.Context(), inst); err != nil || st != machine.StateRunning {
		t.Fatalf("the other caller's VM is %v, %v; want running", st, err)
	}
}

// TestACommandLineRunsInARealShell passes command's line to this host's
// sh, as the guest's SSH server does, with envLine's line ahead of the
// input on its stdin, as root and, through a stand-in sudo that runs its
// command as is, as another account: a backslash reaches the program, which
// is exec'd, not read as a shell builtin; the request's variables and its
// input arrive unchanged; and nothing of the variables reaches sudo, whose
// arguments and environment the stand-in records, as sudo logs them (vm#354).
func TestACommandLineRunsInARealShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no sh")
	}
	for _, tool := range []string{"sh", "setsid", "pkill", "printf"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s, which Boat's Ubuntu has", tool)
		}
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// sudo -n [-H -u USER --] ARGV: record the arguments and the
	// environment, drop the options, run ARGV.
	sudoLog := filepath.Join(dir, "sudo.log")
	stub := "#!/bin/sh\n{ printf '%s\\n' \"$@\"; env; } >>\"$SUDO_LOG\"\nshift\nif [ \"$1\" = -H ]; then shift 4; fi\nexec \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "sudo"), []byte(stub), 0o755); err != nil { //nolint:gosec // G306: an executable stand-in
		t.Fatal(err)
	}
	// A program whose path holds "=", which env would take for a variable.
	if err := os.MkdirAll(filepath.Join(dir, "a=b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a=b", "t"), []byte("#!/bin/sh\necho ran \"$@\"\n"), 0o755); err != nil { //nolint:gosec // G306: an executable stand-in
		t.Fatal(err)
	}
	printf, _ := exec.LookPath("printf")
	shell := func(sshUser string, req machine.ExecRequest, stdin string) ([]byte, error) {
		line := commandLine(command(sshUser, filepath.Join(dir, "run", "p"), req))
		cmd := exec.CommandContext(t.Context(), "sh", "-c", line) //nolint:gosec // G204: the test's own command
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+filepath.Dir(printf)+":/usr/bin:/bin", "SUDO_LOG="+sudoLog)
		cmd.Stdin = strings.NewReader(stdin)
		return cmd.CombinedOutput()
	}
	// A value with every character envLine quotes: a ', a newline, a
	// literal "$nl", a $ and a %.
	secret := "s3cret 'q' \"$nl\" $HOME %s\nline2" //nolint:gosec // G101: a test value whose path the test follows, not a credential
	env := []string{"SECRET=" + secret, "EMPTY=", "PATH=" + bin + ":" + filepath.Dir(printf) + ":/usr/bin:/bin"}
	for _, c := range []struct{ sshUser, user string }{{"root", ""}, {"user", ""}, {"user", "someone"}} {
		for _, run := range []struct {
			argv []string
			want string
		}{
			{[]string{"printf", `%s|%q`, `a\nb`, "c d"}, `a\nb|'c d'`},
			{[]string{"echo", `a\nb`}, "a\\nb\n"},
			{[]string{"./a=b/t", "x=y"}, "ran x=y\n"},
		} {
			req := machine.ExecRequest{Argv: run.argv, Dir: dir, User: c.user}
			out, err := shell(c.sshUser, req, string(envLine(nil)))
			if err != nil || string(out) != run.want {
				t.Errorf("%q as %s (user %q): %q, %v; want %q from the program", run.argv, c.sshUser, c.user, out, err, run.want)
			}
		}
		req := machine.ExecRequest{
			Argv: []string{"sh", "-c", `read -r x; printf '%s|%s|%s' "$SECRET" "${EMPTY-unset}" "$x"`},
			Env:  env, Dir: dir, User: c.user,
		}
		want := secret + "||the input"
		if out, err := shell(c.sshUser, req, string(envLine(env))+"the input\n"); err != nil || string(out) != want {
			t.Errorf("variables as %s (user %q): %q, %v; want %q", c.sshUser, c.user, out, err, want)
		}
		// A stdin that ends before the line runs nothing.
		req.Argv = []string{"sh", "-c", "echo ran"}
		if out, err := shell(c.sshUser, req, ""); err == nil || strings.Contains(string(out), "ran") {
			t.Errorf("no variables line as %s (user %q): %q, %v; want exit 127 and nothing run", c.sshUser, c.user, out, err)
		}
	}
	logged, err := os.ReadFile(sudoLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), "-u\nsomeone\n") {
		t.Fatalf("the stand-in sudo did not record the run as another account: %q", logged)
	}
	if strings.Contains(string(logged), "s3cret") || strings.Contains(string(logged), "line2") {
		t.Fatalf("a variable reached sudo's arguments or environment: %q", logged)
	}
}
