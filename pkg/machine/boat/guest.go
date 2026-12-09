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

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/copyin"
)

// A boat guest's operations are SSH sessions, with no agent of disco-vm's
// in the guest (ADR 26-11-03-676). Boat's account is not root, so each runs
// execScript under sudo: as root, in the request's directory, with its
// variables; another account is sudo's -u. Copies are tar over a session,
// and a shutdown is a flush and Boat's stop.

// The scripts the driver runs, with sh, each taking its arguments as $1 on.
// A copy in runs copyin.Script (ADR 26-12-03-849).
const (
	// execScript runs its argv after $1 (the directory) and $2 (the
	// account, empty for root), in that directory, as that account with
	// its HOME. A directory that is not there exits 125.
	execScript = `dir=$1 user=$2
shift 2
cd -- "$dir" || exit 125
if [ -z "$user" ]; then exec "$@"; fi
exec sudo -n -H -u "$user" -- "$@"`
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

// command is the argv a session runs for req, as the account Boat lets in:
// execScript's under sudo, where that account is not root, which runs
// req's argv in its directory ("/" when empty), as root or as req.User,
// with req.Env set by env.
func command(sshUser string, req machine.ExecRequest) []string {
	dir := req.Dir
	if dir == "" {
		dir = "/"
	}
	var argv []string
	if sshUser != "root" {
		argv = []string{"sudo", "-n"}
	}
	argv = append(argv, "sh", "-c", execScript, "sh", dir, req.User)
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

// guestMachine is a running sandbox and an SSH connection to it. Nothing
// ties the sandbox to this process: Boat runs it, and any number of
// processes may hold one (Attach). It watches the sandbox's state only once
// something asks whether it stopped.
type guestMachine struct {
	d        *Driver
	id, name string

	// mu guards client and user, the connection and the account it is in.
	mu     sync.Mutex
	client *ssh.Client
	user   string

	done     chan struct{}
	err      error
	once     sync.Once
	watching sync.Once
	ctx      context.Context
	stop     context.CancelFunc
	killed   atomic.Bool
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

// connect opens the machine's SSH connection where it has none, or has one
// that broke.
func (m *guestMachine) connect(ctx context.Context) error {
	_, _, err := m.conn(ctx, nil)
	return err
}

// conn is the machine's SSH connection, a new one where it has none, or
// where it is broken, the one a caller found broken: another caller may
// have replaced it already, and that one is kept, so no caller closes a
// connection another's sessions use.
func (m *guestMachine) conn(ctx context.Context, broken *ssh.Client) (*ssh.Client, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client != nil && m.client != broken {
		return m.client, m.user, nil
	}
	if m.client != nil {
		_ = m.client.Close()
		m.client = nil
	}
	select {
	case <-m.done:
		return nil, "", fmt.Errorf("boat: %s is stopped: %w", m.name, machine.ErrNotRunning)
	default:
	}
	client, user, err := m.d.dialSSH(ctx, m.id)
	if err != nil {
		return nil, "", err
	}
	m.client, m.user = client, user
	return client, user, nil
}

// close ends the machine's SSH connection.
func (m *guestMachine) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client != nil {
		_ = m.client.Close()
		m.client = nil
	}
}

// readyLimit bounds a wait for a sandbox's SSH server to answer.
var readyLimit = 2 * time.Minute

// ready waits until the sandbox's SSH server takes the driver's key and
// runs a command, so a command run after a start reaches it. A sandbox
// that stops first ends the wait.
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

// Exec starts req in an SSH session. The process is not bound to ctx,
// which only bounds starting it. A connection that broke is opened again
// once.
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
	client, user, err := m.conn(ctx, nil)
	if err != nil {
		return nil, err
	}
	p, err := startProcess(client, commandLine(command(user, req)))
	if err == nil {
		return p, nil
	}
	// A refused session (past the server's MaxSessions) or command is no
	// broken connection, and the sessions on it still run: the connection
	// is replaced only if it no longer answers a keepalive in time.
	if alive(ctx, client) {
		return nil, fmt.Errorf("boat: a session on %s: %w", m.name, err)
	}
	if client, user, err = m.conn(ctx, client); err != nil {
		return nil, err
	}
	p, err = startProcess(client, commandLine(command(user, req)))
	if err != nil {
		return nil, fmt.Errorf("%w: boat: a session on %s: %w", machine.ErrUnreachable, m.name, err)
	}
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
				m.finish(fmt.Errorf("boat: gave up on %s: %w", m.name, err))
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
		m.close()
	})
}

// Kill stops the sandbox without a flush (Boat's forced stop) and waits for
// it to stop, for killLimit at most: a sandbox Boat leaves running or
// archiving is an error naming the state it last reported, not a wait
// without end, since a caller may kill with no deadline of its own.
func (m *guestMachine) Kill(ctx context.Context) error {
	m.watched()
	m.killed.Store(true)
	m.close()
	// A sandbox not read (a transient failure) is stopped anyway: one left
	// running would hold Kill until killLimit.
	if sb, err := m.d.api.sandbox(ctx, m.id); err != nil || sb.State != stateArchived && sb.State != stateArchiving {
		if err := m.d.api.stop(ctx, m.id, true); err != nil && !isNotFound(err) {
			return fmt.Errorf("boat: stop %s: %w", m.name, err)
		}
	}
	limit := time.NewTimer(m.killLimit)
	defer limit.Stop()
	select {
	case <-m.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-limit.C:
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

// keepaliveLimit bounds the wait for a keepalive's answer: a connection
// whose peer vanished without a reset would hold it until TCP gives up.
const keepaliveLimit = 5 * time.Second

// alive is whether client's connection answers a keepalive within
// keepaliveLimit, or before ctx ends. Any answer, a refusal included, is
// a connection that works.
func alive(ctx context.Context, client *ssh.Client) bool {
	answered := make(chan error, 1)
	go func() {
		_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
		answered <- err
	}()
	limit := time.NewTimer(keepaliveLimit)
	defer limit.Stop()
	select {
	case err := <-answered:
		return err == nil
	case <-limit.C:
		return false
	case <-ctx.Done():
		return false
	}
}
