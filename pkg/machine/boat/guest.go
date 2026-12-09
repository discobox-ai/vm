package boat

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/copyin"
)

// A boat guest's operations are SSH sessions, with no agent of disco-vm's
// in the guest (ADR 26-11-03-676), each on a connection of its own that
// ends with it: a handed-out machine holds no connection between calls
// (REVIEW.md). Boat's account is not root, so each runs execScript under
// sudo: as root, in the request's directory, with its variables; another
// account is sudo's -u. A process is killed as root, by its session's ID
// (killScript), since sudo forwards no SIGKILL. Copies are tar over a
// session, and a shutdown is a flush and Boat's stop.

// The scripts the driver runs, with sh, each taking its arguments as $1 on.
// A copy in runs copyin.Script (ADR 26-12-03-849).
const (
	// execScript runs its argv after $1 (the directory), $2 (the account,
	// empty for root) and $3 (the process's pidfile), in that directory,
	// as that account with its HOME, in a session of its own whose ID it
	// writes to the pidfile, with its start time, for killScript. The argv
	// is exec'd, never read as a shell builtin (echo, printf). The pidfile
	// outlives the command, so a child it left running (holding its
	// output) is killed too; each run removes the pidfiles of sessions
	// with no process left. A directory
	// that is not there, or a pidfile's that can't be made, exits 125.
	execScript = `dir=$1 user=$2 pid=$3
shift 3
cd -- "$dir" || exit 125
if [ -n "$user" ]; then set -- sudo -n -H -u "$user" -- "$@"; fi
mkdir -p -- "${pid%/*}" || exit 125
for f in "${pid%/*}"/*; do
	[ -f "$f" ] || continue
	read -r sid started <"$f" || continue
	pgrep -s "$sid" >/dev/null || rm -f -- "$f"
done
exec setsid -w sh -c 'echo "$$ $(cut -d" " -f22 /proc/$$/stat)" >"$0"; (exec "$@")' "$pid" "$@"`
	// killScript kills, as root, every process in the session whose ID the
	// pidfile $1 holds (execScript), its leader gone or still the one of
	// the recorded start time: a session's ID is not reused while it has a
	// process, so only a process of another start time at that ID means
	// the session ended and its ID was taken since. It waits a moment for
	// a process just started to write the pidfile.
	killScript = `f=$1 i=0
while [ ! -s "$f" ] && [ "$i" -lt 50 ]; do sleep 0.1; i=$((i+1)); done
[ -s "$f" ] || exit 0
read -r sid started <"$f"
now=$(cut -d" " -f22 "/proc/$sid/stat" 2>/dev/null)
if [ -z "$now" ] || [ "$now" = "$started" ]; then pkill -KILL -s "$sid"; fi
rm -f -- "$f"`
	// copyOutScript writes copyOutReady once the path is there, then tars
	// it to stdout, so a missing path is an error before any stream.
	copyOutScript = `if [ ! -e "$1" ] && [ ! -L "$1" ]; then echo "$1: no such file or directory" >&2; exit 1; fi
printf R
exec tar -c -f - -C "$(dirname -- "$1")" -- "$(basename -- "$1")"`
	copyOutReady = 'R'
	infoScript   = `uname -m; hostname`
	// syncScript flushes the guest's writes before a stop.
	syncScript = `sync`
)

// pidDir holds the guest's pidfiles (execScript), on a tmpfs that a stop
// clears.
const pidDir = "/run/disco-vm"

// command is the argv a session runs for req, as the account Boat lets in:
// execScript's under sudo, where that account is not root, which runs
// req's argv in its directory ("/" when empty), as root or as req.User,
// with req.Env set by env, its session's ID in pid.
func command(sshUser, pid string, req machine.ExecRequest) []string {
	dir := req.Dir
	if dir == "" {
		dir = "/"
	}
	var argv []string
	if sshUser != "root" {
		argv = []string{"sudo", "-n"}
	}
	argv = append(argv, "sh", "-c", execScript, "sh", dir, req.User, pid)
	if len(req.Env) > 0 {
		argv = append(append(argv, "env"), req.Env...)
	}
	return append(argv, req.Argv...)
}

// script is the request that runs a script with sh, with args after it as $1
// and on.
func script(text string, args ...string) machine.ExecRequest {
	return machine.ExecRequest{Argv: append([]string{"sh", "-c", text, "sh"}, args...)}
}

// guestMachine is a running sandbox, reached over SSH a connection per
// operation. Nothing ties the sandbox to this process: Boat runs it, and
// any number of processes may hold one (Attach). It watches the sandbox's
// state only once something asks whether it stopped.
type guestMachine struct {
	d        *Driver
	id, name string

	// mu guards target, where the SSH server is once the driver's key is
	// installed.
	mu     sync.Mutex
	target *sshTarget

	done     chan struct{}
	err      error
	once     sync.Once
	watching sync.Once
	ctx      context.Context
	stop     context.CancelFunc
	killed   atomic.Bool
	// lost is why watch gave the sandbox up unread, where it did.
	lost atomic.Pointer[error]
	// last is the state watch last read, so a Kill that runs out of time
	// says what Boat was answering.
	last atomic.Value
	// killLimit bounds Kill's wait for the sandbox to stop.
	killLimit time.Duration
}

var _ machine.Machine = (*guestMachine)(nil)

func newMachine(d *Driver, sb sandbox, name string) *guestMachine {
	ctx, stop := context.WithCancel(context.Background())
	return &guestMachine{d: d, id: sb.ID, name: name, done: make(chan struct{}), ctx: ctx, stop: stop, killLimit: waitLimit}
}

// dial opens an SSH connection for one operation, which closes it when it
// ends. The driver's key is installed once (target); a dial that fails
// with it installed installs it again and tries once more, as a resume or
// a fork changes the host key.
func (m *guestMachine) dial(ctx context.Context) (*ssh.Client, string, error) {
	return m.dialFor(ctx, false)
}

// dialFor is dial, on a machine read stopped too where evenStopped.
func (m *guestMachine) dialFor(ctx context.Context, evenStopped bool) (*ssh.Client, string, error) {
	select {
	case <-m.done:
		if !evenStopped {
			return nil, "", fmt.Errorf("boat: %s is stopped: %w", m.name, machine.ErrNotRunning)
		}
	default:
	}
	m.mu.Lock()
	t := m.target
	m.mu.Unlock()
	if t != nil {
		if client, err := m.d.dialSSH(ctx, m.id, *t); err == nil {
			return client, t.user, nil
		}
	}
	nt, err := m.d.installKey(ctx, m.id)
	if err != nil {
		return nil, "", err
	}
	client, err := m.d.dialSSH(ctx, m.id, nt)
	if err != nil {
		return nil, "", err
	}
	m.mu.Lock()
	m.target = &nt
	m.mu.Unlock()
	return client, nt.user, nil
}

// processKillLimit bounds a kill of one process (killProcess).
const processKillLimit = 15 * time.Second

// killProcess kills, as root, the process whose pidfile is pid, and
// everything it started in its session (killScript). A machine stopped
// has nothing left to kill, unless its state was lost (watch), when the
// guest may still run.
func (m *guestMachine) killProcess(pid string) error {
	ctx, cancel := context.WithTimeout(context.Background(), processKillLimit)
	defer cancel()
	var err error
	for range 2 {
		if err = m.killOnce(ctx, pid); err == nil || errors.Is(err, machine.ErrNotRunning) {
			return nil
		}
	}
	return fmt.Errorf("boat: kill a process on %s: %w", m.name, err)
}

// killOnce is one try of killProcess, bounded by ctx in every step.
func (m *guestMachine) killOnce(ctx context.Context, pid string) error {
	done := make(chan error, 1)
	var client *ssh.Client
	var returned bool
	var mu sync.Mutex
	go func() {
		c, user, err := m.dialFor(ctx, m.lost.Load() != nil)
		if err != nil {
			done <- err
			return
		}
		// The client is closed here whatever happens: killOnce may have
		// returned (its limit reached) before the dial ended, and then its
		// own close found no client to close.
		defer func() { _ = c.Close() }()
		mu.Lock()
		if returned {
			mu.Unlock()
			done <- ctx.Err()
			return
		}
		client = c
		mu.Unlock()
		session, err := c.NewSession()
		if err != nil {
			done <- err
			return
		}
		var argv []string
		if user != "root" {
			argv = []string{"sudo", "-n"}
		}
		done <- session.Run(commandLine(append(argv, "sh", "-c", killScript, "sh", pid)))
	}()
	defer func() {
		mu.Lock()
		returned = true
		if client != nil {
			_ = client.Close()
		}
		mu.Unlock()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// readyLimit bounds a wait for a sandbox's SSH server to answer.
var readyLimit = 2 * time.Minute

// ready waits until the sandbox's SSH server takes the driver's key and
// runs a command, so a command run after a start reaches it. A sandbox
// that stops first ends the wait, and so does a key Boat refuses (a key
// issued without the ssh action is refused installing the driver's SSH
// key, 403 api_key_action_forbidden, seen live Dec 9, 2026): waiting
// changes neither.
func (m *guestMachine) ready(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, readyLimit)
	defer cancel()
	var last error
	for {
		code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit %d", code)
		}
		if err == nil {
			return nil
		}
		if errors.Is(err, machine.ErrUnauthorized) {
			return fmt.Errorf("boat: %s's SSH server: %w", m.name, err)
		}
		last = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("boat: %s's SSH server did not answer within %s: %w (last: %w)", m.name, readyLimit, ctx.Err(), last)
		case <-time.After(m.d.poll):
		}
		if sb, err := m.d.api.sandbox(ctx, m.id); err == nil && !up(sb.State) && !starting[sb.State] {
			return fmt.Errorf("boat: %s is %s before its SSH server answered", m.name, sb.State)
		}
	}
}

// Exec starts req in an SSH session on a connection of its own. The
// process is not bound to ctx, which only bounds starting it.
func (m *guestMachine) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	return m.start(ctx, req)
}

// start is Exec, as the session's own process.
func (m *guestMachine) start(ctx context.Context, req machine.ExecRequest) (*sshProcess, error) {
	if len(req.Argv) == 0 {
		return nil, errors.New("boat: exec of nothing")
	}
	select {
	case <-m.done:
		return nil, fmt.Errorf("boat: %s is stopped: %w", m.name, machine.ErrNotRunning)
	default:
	}
	client, user, err := m.dial(ctx)
	if err != nil {
		return nil, err
	}
	// A session that fails to start is not tried again: its command may
	// have reached the server.
	pid := pidDir + "/" + fsutil.RandomHex(16)
	p, err := startProcess(client, commandLine(command(user, pid, req)))
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("boat: a session on %s: %w", m.name, err)
	}
	p.client = client
	p.kill = func() error { return m.killProcess(pid) }
	return p, nil
}

func (m *guestMachine) CopyTo(ctx context.Context, dir string, tarStream io.Reader) error {
	in, err := copyin.Stream(ctx, tarStream)
	if err != nil {
		return fmt.Errorf("boat: copy into %s: %w", dir, err)
	}
	defer in.Close()
	var stderr bytes.Buffer
	code, err := machine.Run(ctx, m, script(copyin.Script, dir), in, io.Discard, &stderr)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr.Bytes()))
	}
	if err != nil {
		return fmt.Errorf("boat: copy into %s: %w", dir, err)
	}
	return nil
}

// CopyFrom's session is bound to ctx, unlike Exec's, until its tar has been
// read to the end: a canceled copy ends it, and fails the stream with ctx's
// error.
func (m *guestMachine) CopyFrom(ctx context.Context, path string) (io.ReadCloser, error) {
	p, err := m.start(ctx, script(copyOutScript, path))
	if err != nil {
		return nil, err
	}
	_ = p.CloseStdin()
	stop := context.AfterFunc(ctx, func() { _ = p.Close() })
	unbind := func(err error) error {
		if !stop() && err != nil {
			return fmt.Errorf("boat: copy from %s: %w", path, context.Cause(ctx))
		}
		return err
	}
	out := bufio.NewReader(p.stdout)
	var stderr bytes.Buffer
	stderrDone := make(chan struct{})
	go func() { defer close(stderrDone); _, _ = io.Copy(&stderr, p.stderr) }()
	finish := func(err error) error {
		if err != nil {
			_ = p.Close()
		}
		_, _ = io.Copy(io.Discard, out)
		<-stderrDone
		werr := p.session.Wait()
		p.waited(werr)
		if exit, ok := errors.AsType[*ssh.ExitError](werr); ok && err == nil {
			err = fmt.Errorf("exit %d", exit.ExitStatus())
		} else if werr != nil && err == nil {
			err = werr
		}
		if err == nil {
			return nil
		}
		if msg := bytes.TrimSpace(stderr.Bytes()); len(msg) > 0 {
			return fmt.Errorf("boat: copy from %s: %w: %s", path, err, msg)
		}
		return fmt.Errorf("boat: copy from %s: %w", path, err)
	}
	ready, err := out.ReadByte()
	switch {
	case err != nil:
		err := finish(nil)
		if err == nil {
			err = fmt.Errorf("boat: copy from %s: the guest sent nothing", path)
		}
		return nil, unbind(err)
	case ready != copyOutReady:
		return nil, unbind(finish(fmt.Errorf("the guest answered %q before the tar", ready)))
	}
	reader, writer := io.Pipe()
	go func() {
		_, err := io.Copy(writer, out)
		writer.CloseWithError(unbind(finish(err)))
	}()
	return &copyStream{PipeReader: reader, process: p}, nil
}

// copyStream is CopyFrom's tar, whose Close ends the session.
type copyStream struct {
	*io.PipeReader
	process machine.Process
}

func (s *copyStream) Close() error {
	_ = s.process.Close()
	return s.PipeReader.Close()
}

func (m *guestMachine) Info(ctx context.Context) (machine.GuestInfo, error) {
	var out, stderr bytes.Buffer
	code, err := machine.Run(ctx, m, script(infoScript), nil, &out, &stderr)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr.Bytes()))
	}
	if err != nil {
		return machine.GuestInfo{}, fmt.Errorf("boat: info: %w", err)
	}
	lines := strings.Fields(out.String())
	if len(lines) != 2 {
		return machine.GuestInfo{}, fmt.Errorf("boat: info: the guest answered %q", out.String())
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[lines[0]]
	if arch == "" {
		arch = lines[0]
	}
	return machine.GuestInfo{OS: string(machine.Linux), Arch: arch, Hostname: lines[1]}, nil
}

// Shutdown flushes the guest's writes, then asks Boat's stop; it returns
// once Boat has accepted it, and Done closes when Boat reads the sandbox
// archived. A flush that fails is an error, and no stop is asked: the
// caller's fallback is Kill. A reboot is refused: a stop and a resume would
// leave the resume in a goroutine of this process.
func (m *guestMachine) Shutdown(ctx context.Context, reboot bool) error {
	if reboot {
		return fmt.Errorf("boat: a reboot: %w", machine.ErrUnsupported)
	}
	sb, err := m.d.api.sandbox(ctx, m.id)
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("boat: %s: %w", m.name, err)
	}
	if err == nil && up(sb.State) {
		var stderr bytes.Buffer
		code, err := machine.Run(ctx, m, script(syncScript), nil, io.Discard, &stderr)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr.Bytes()))
		}
		if err != nil {
			return fmt.Errorf("boat: flush %s: %w", m.name, err)
		}
	}
	m.watched()
	if err := m.d.api.stop(ctx, m.id, false); err != nil && !isNotFound(err) {
		return fmt.Errorf("boat: stop %s: %w", m.name, err)
	}
	return nil
}

func (m *guestMachine) watched() <-chan struct{} {
	m.watching.Do(func() { go m.watch() })
	return m.done
}

// watch polls the sandbox's state until it stops. An API that stops
// answering gives the machine up after a while rather than hold its caller
// forever.
func (m *guestMachine) watch() {
	failing := time.Time{}
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(m.d.poll * 2):
		}
		sb, err := m.d.api.sandbox(m.ctx, m.id)
		switch {
		case isNotFound(err):
			m.finish(fmt.Errorf("boat: sandbox of %s was deleted", m.name))
			return
		case err != nil:
			if failing.IsZero() {
				failing = time.Now()
			} else if time.Since(failing) > 5*time.Minute {
				lost := fmt.Errorf("boat: gave up on %s, its state unread: %w", m.name, err)
				m.lost.Store(&lost)
				m.finish(lost)
				return
			}
			continue
		}
		failing = time.Time{}
		m.last.Store(sb.State)
		switch sb.State {
		case stateArchived:
			m.finish(nil)
			return
		case stateError, stateCancelled:
			m.finish(fmt.Errorf("boat: %s is %s: %s", m.name, sb.State, sb.reason()))
			return
		}
	}
}

func (m *guestMachine) finish(err error) {
	m.once.Do(func() {
		if !m.killed.Load() {
			m.err = err
		}
		m.stop()
		close(m.done)
	})
}

// Kill stops the sandbox without a flush (Boat's forced stop) and waits for
// it to stop, for killLimit at most: a sandbox Boat leaves running or
// archiving is an error naming the state it last reported, not a wait
// without end, since a caller may kill with no deadline of its own. One
// whose state could no longer be read is an error too, as it may still
// run.
func (m *guestMachine) Kill(ctx context.Context) error {
	m.watched()
	m.killed.Store(true)
	limit, cancel := context.WithTimeout(ctx, m.killLimit)
	defer cancel()
	// A sandbox not read (a transient failure), or still archiving, is
	// stopped anyway: Boat's forced stop ends a graceful one under way.
	if sb, err := m.d.api.sandbox(limit, m.id); err != nil || sb.State != stateArchived {
		if err := m.d.stopWhenAble(limit, m.id, true); err != nil {
			return fmt.Errorf("boat: stop %s: %w", m.name, err)
		}
	}
	select {
	case <-m.done:
		if lost := m.lost.Load(); lost != nil {
			return fmt.Errorf("boat: %s was stopped, but may still be running: %w", m.name, *lost)
		}
		return nil
	case <-limit.Done():
		if err := ctx.Err(); err != nil {
			return err
		}
		last, _ := m.last.Load().(string)
		if last == "" {
			last = "unknown"
		}
		return fmt.Errorf("boat: %s did not stop within %s and may still be running: Boat last reported it %s", m.name, m.killLimit, last)
	}
}

// Pause is unsupported: Boat has no pause. A stop keeps the disk, and its
// memory for about 10 minutes only (Boat's docs, read Dec 8, 2026), so no
// stop is a pause.
func (m *guestMachine) Pause(context.Context) error {
	return fmt.Errorf("boat: a pause: %w", machine.ErrUnsupported)
}

func (m *guestMachine) Done() <-chan struct{} { return m.watched() }

func (m *guestMachine) Err() error {
	<-m.watched()
	return m.err
}

// Dial is unsupported: the driver reaches no guest port yet.
func (m *guestMachine) Dial(context.Context, uint32) (net.Conn, error) {
	return nil, fmt.Errorf("boat: a guest port: %w", machine.ErrUnsupported)
}
