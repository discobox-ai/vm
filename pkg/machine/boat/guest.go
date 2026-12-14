package boat

import (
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
	"github.com/discobox-ai/vm/pkg/machine/internal/execcopy"
)

// A boat guest's operations are SSH sessions, with no agent of disco-vm's
// in the guest (ADR 26-11-03-676), each on a connection of its own that
// ends with it: a handed-out machine holds no connection between calls
// (REVIEW.md). Boat's account is not root, so each runs execScript under
// sudo: as root, in the request's directory; another account is sudo's -u.
// The request's variables come on stdin, read after the last sudo
// (envScript), so that sudo's logged line never holds them. A process is killed as root, by its session's ID
// (killScript), since sudo forwards no SIGKILL. A copy is tar over such a
// session (execcopy, ADR 26-12-16-612), and a session drops none of a
// process's output, so it meets ExactOutput by doing nothing. A shutdown
// is a flush and Boat's stop.

// The scripts the driver runs, with sh, each taking its arguments as $1 on.
const (
	// execScript runs its argv after $1 (the directory), $2 (the account,
	// empty for root), $3 (the process's pidfile) and $4 (envScript), in
	// that directory, as that account with its HOME, in a session of its
	// own whose ID it writes to the pidfile, with its start time, for
	// killScript. The argv runs under envScript, last of all, so the
	// request's variables are read from stdin by the account that runs it
	// and never pass through sudo. The argv is exec'd, never read as a
	// shell builtin (echo, printf). The pidfile
	// outlives the command, so a child it left running (holding its
	// output) is killed too; each run removes the pidfiles of sessions
	// with no process left. A directory
	// that is not there, or a pidfile's that can't be made, exits 125.
	execScript = `dir=$1 user=$2 pid=$3 envs=$4
shift 4
cd -- "$dir" || exit 125
set -- sh -c "$envs" sh "$@"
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
	// a process just started to write the pidfile, and exits
	// killNoPidfile with none by then: the process may start yet, so it is
	// not known gone. A pidfile is also gone once a kill removed it (a
	// retry after a first try's answer was lost) or a later Exec swept it
	// (its session ended), so a process already gone can read as one that
	// may still run. That errs safe: a copy then leaves its stage to the
	// guest's own cleanup rather than remove it under a live process.
	killScript = `f=$1 i=0
while [ ! -s "$f" ] && [ "$i" -lt 50 ]; do sleep 0.1; i=$((i+1)); done
[ -s "$f" ] || exit 3
read -r sid started <"$f"
now=$(cut -d" " -f22 "/proc/$sid/stat" 2>/dev/null)
if [ -z "$now" ] || [ "$now" = "$started" ]; then pkill -KILL -s "$sid"; fi
rm -f -- "$f"`
	// envScript runs the argv after it ($1 on) with the request's
	// variables, which it reads from the first line of stdin (envLine). sh's
	// read takes a pipe a byte at a time, so the request's own input is left
	// whole after the line. The line's words, each a quoted K=V, go before
	// the argv, and env runs them: its options end at "--", before the
	// variables. env reads every leading word with a "=" as a variable, and
	// "--" does not end that, so the argv comes after /bin/sh -c 'exec
	// "$@"' (e), which execs it: a program whose path holds "=" still runs,
	// never a builtin. Its own variables (nl, e, v) are not exported. A stdin
	// that ends before the line's newline runs nothing, exit 127, rather
	// than the command without its variables.
	envScript = `nl='
'
e='exec "$@"'
IFS= read -r v || { echo "disco-vm: no variables line on stdin" >&2; exit 127; }
eval "set -- $v"' /bin/sh -c "$e" sh "$@"'
exec env -- "$@"`
	infoScript = `uname -m; hostname`
	// syncScript flushes the guest's writes before a stop.
	syncScript = `sync`
)

// killNoPidfile is killScript's exit when no pidfile appeared.
const killNoPidfile = 3

// pidDir holds the guest's pidfiles (execScript), on a tmpfs that a stop
// clears.
const pidDir = "/run/disco-vm"

// command is the argv a session runs for req, as the account Boat lets in:
// execScript's under sudo, where that account is not root, which runs
// req's argv in its directory ("/" when empty), as root or as req.User,
// its session's ID in pid. req.Env is not on it: sudo writes its command
// line to the guest's journal (COMMAND=), and each variable it lets
// through too (ENV=, so --preserve-env is no way round it). The variables
// come on the session's stdin (envLine), ahead of the request's input, and
// envScript, the last thing run, reads them there and gives them to env.
func command(sshUser, pid string, req machine.ExecRequest) []string {
	dir := req.Dir
	if dir == "" {
		dir = "/"
	}
	var argv []string
	if sshUser != "root" {
		argv = []string{"sudo", "-n"}
	}
	argv = append(argv, "sh", "-c", execScript, "sh", dir, req.User, pid, envScript)
	return append(argv, req.Argv...)
}

// envLine is the line envScript reads: each of env, a K=V, one quoted word,
// a newline in it written "$nl" so that the line is one line, and a newline
// at its end.
func envLine(env []string) []byte {
	words := make([]string, len(env))
	for i, kv := range env {
		words[i] = strings.ReplaceAll(quote(kv), "\n", `'"$nl"'`)
	}
	return []byte(strings.Join(words, " ") + "\n")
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
	// fenced is set once the sandbox's fence was read enforced since it
	// booted, which the first command run in the guest waits for.
	fenced atomic.Bool
	// lost is why watch gave the sandbox up unread, where it did.
	lost atomic.Pointer[error]
	// last is the state watch last read, so a Kill that runs out of time
	// says what Boat was answering.
	last atomic.Value
	// killLimit bounds Kill, from its call until the sandbox has stopped.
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
	m.reached(nt)
	return client, nt.user, nil
}

// reached keeps the target a dial got through to. It is held to the one kept
// now, not the dial's first, as another operation may have kept an earlier
// boot's meanwhile.
func (m *guestMachine) reached(nt sshTarget) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.target != nil && !bytes.Equal(m.target.host.Marshal(), nt.host.Marshal()) {
		// Boat makes a host key at each resume: this is another boot, whose
		// fence may not be enforced yet.
		m.fenced.Store(false)
	}
	m.target = &nt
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
		err = session.Run(commandLine(append(argv, "sh", "-c", killScript, "sh", pid)))
		if exit, ok := errors.AsType[*ssh.ExitError](err); ok && exit.ExitStatus() == killNoPidfile {
			err = errors.New("no pidfile was written, so the process may start yet")
		}
		done <- err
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
	return m.start(ctx, req, true)
}

// ownCommands is the machine for the driver's own commands, which don't wait
// for the guest's fence: a VM whose fence can't be read is still flushed
// before a stop.
type ownCommands struct{ *guestMachine }

func (m ownCommands) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	return m.start(ctx, req, false)
}

// awaitFence waits, once for each boot, until the guest's fence is enforced:
// Attach returns a VM another process may still be starting. One not
// enforced in time is ErrUnreachable, as nothing ran.
func (m *guestMachine) awaitFence(ctx context.Context) error {
	if m.fenced.Load() {
		return nil
	}
	m.mu.Lock()
	t := m.target
	m.mu.Unlock()
	err := m.d.enforcedAsSaved(ctx, m.id)
	switch {
	case err == nil:
		// Another operation may have found the next boot meanwhile.
		m.mu.Lock()
		if m.target == t {
			m.fenced.Store(true)
		}
		m.mu.Unlock()
	case !lasting(err):
		err = fmt.Errorf("%w: %w", machine.ErrUnreachable, err)
	}
	return err
}

// start is Exec, as the session's own process, once the guest's fence is
// enforced where fenced.
func (m *guestMachine) start(ctx context.Context, req machine.ExecRequest, fenced bool) (*sshProcess, error) {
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
	if fenced {
		if err := m.awaitFence(ctx); err != nil {
			_ = client.Close()
			return nil, err
		}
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
	// envScript's line comes first on stdin, before the request's own
	// input, which Write sends only once this returns.
	if _, err := p.stdin.Write(envLine(req.Env)); err != nil {
		closeErr := p.Close()
		return nil, fmt.Errorf("boat: the variables of a session on %s: %w", m.name, errors.Join(err, closeErr))
	}
	return p, nil
}

// CopyTo copies over Exec: Boat has no file copy that meets Guest's contract.
func (m *guestMachine) CopyTo(ctx context.Context, dir string, tarStream io.Reader) error {
	return execcopy.CopyTo(ctx, m, dir, tarStream)
}

// CopyFrom copies over Exec, as CopyTo does.
func (m *guestMachine) CopyFrom(ctx context.Context, path string) (io.ReadCloser, error) {
	return execcopy.CopyFrom(ctx, m, path)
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
		code, err := machine.Run(ctx, ownCommands{m}, script(syncScript), nil, io.Discard, &stderr)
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
// it to stop, all within killLimit: a sandbox Boat leaves running or
// archiving, or will not yet take a stop, is an error naming its bound, not
// a wait without end, since a caller may kill with no deadline of its own.
// One whose state could no longer be read is an error too, as it may still
// run. The driver reports killLimit, and a margin, as its
// Capabilities.KillLimit, so the engine does not give up first (vm#385).
func (m *guestMachine) Kill(ctx context.Context) error {
	m.watched()
	m.killed.Store(true)
	limit, cancel := context.WithTimeout(ctx, m.killLimit)
	defer cancel()
	// A sandbox not read (a transient failure), or still archiving, is
	// stopped anyway: Boat's forced stop ends a graceful one under way.
	if sb, err := m.d.api.sandbox(limit, m.id); err != nil || sb.State != stateArchived {
		if err := m.d.stopWhenAble(limit, m.id, true); err != nil {
			if ctx.Err() == nil && limit.Err() != nil {
				return fmt.Errorf("boat: %s was not stopped within %s and may still be running: %w", m.name, m.killLimit, err)
			}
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
		// A sandbox that stopped as the bound ran out has stopped.
		select {
		case <-m.done:
			if lost := m.lost.Load(); lost != nil {
				return fmt.Errorf("boat: %s was stopped, but may still be running: %w", m.name, *lost)
			}
			return nil
		default:
		}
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
