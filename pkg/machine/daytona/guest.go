package daytona

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/discobox-ai/vm/internal/fsutil"
	"github.com/discobox-ai/vm/pkg/machine"
)

// The guest's operations are command lines run in toolbox sessions
// (POST /process/session/{id}/exec, runAsync), one session per process,
// waited out by reading the command until it has an exit code, its output
// streamed meanwhile and made whole from its logs. A command starts once its
// stdin is closed, reading what was written to it from a guest file. Exec
// has no terminal (ADR 26-12-03-648).

const (
	infoScript = `uname -m; hostname`
	// copyInScript extracts the tar at $2 into $1, creating it, and removes
	// the tar.
	copyInScript = `mkdir -p -- "$1" && tar -x -f "$2" -C "$1"; s=$?; rm -f -- "$2"; exit $s`
	// copyOutScript writes $1 as a tar rooted at its base name to $2, which
	// only its owner reads (a copy out of a root-only path stays so), and
	// gives it to the user sudo was run by (SUDO_USER), the toolbox's,
	// which downloads it: root's alone, the toolbox can't open it (403,
	// seen on Daytona). A missing path fails, and a tar that fails, or
	// can't be given, is removed.
	copyOutScript = `umask 077; test -e "$1" || { echo "$1: no such file or directory" >&2; exit 2; }; tar -c -f "$2" -C "$(dirname -- "$1")" -- "$(basename -- "$1")" || { s=$?; rm -f -- "$2"; exit $s; }; [ -z "${SUDO_USER:-}" ] || chown -- "$SUDO_USER" "$2" || { s=$?; rm -f -- "$2"; exit $s; }`
	// watchGrace is how long a machine's watch reads errors before it gives
	// the machine up.
	watchGrace = time.Minute
	// followGrace is how long a command's output stream gets to end after the
	// command has: the toolbox reads a command's log for a second after it
	// ends before it closes the stream, if it does.
	followGrace = 3 * time.Second
)

// vm is a running sandbox.
type vm struct {
	d  *Driver
	sb sandbox

	once sync.Once
	done chan struct{}
	err  error
}

var _ machine.Machine = (*vm)(nil)

func (d *Driver) machine(sb sandbox) *vm { return &vm{d: d, sb: sb, done: make(chan struct{})} }

// command is the line a session runs for req, as boxd's: run as root unless
// req names a user, in req's directory, with its variables, reading input
// (a guest file, or /dev/null). The session's shell opens input, so the user
// needs no access to it.
func command(req machine.ExecRequest, input string) string {
	user, dir := req.User, req.Dir
	if user == "" {
		user = "root"
	}
	if dir == "" {
		dir = "/"
	}
	// env's options end at "--", before the variables.
	words := append([]string{"sudo", "-n", "-H", "-u", user, "--", "env", "-C", dir, "--"}, req.Env...)
	words = append(words, req.Argv...)
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = quote(w)
	}
	return strings.Join(quoted, " ") + " <" + quote(input)
}

// quote makes s one shell word.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// script is the request that runs a script with sh, as root, with args after
// it as $1 and on.
func script(text string, args ...string) machine.ExecRequest {
	return machine.ExecRequest{Argv: append([]string{"sh", "-c", text, "sh"}, args...)}
}

func (m *vm) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	if len(req.Argv) == 0 {
		return nil, errors.New("daytona: exec: no command")
	}
	session := "dvm-" + fsutil.RandomHex(8)
	if err := m.d.api.createSession(ctx, m.sb, session); err != nil {
		return nil, execError(err)
	}
	return &process{m: m, session: session, req: req, started: make(chan struct{})}, nil
}

// execError is an exec's error: machine.ErrUnreachable where the toolbox
// did not answer for now, since nothing ran.
func execError(err error) error {
	if errors.Is(err, machine.ErrUnavailable) {
		return fmt.Errorf("daytona: exec: %w: %w", machine.ErrUnreachable, err)
	}
	return fmt.Errorf("daytona: exec: %w", err)
}

// process is a command in its own session. It starts once its stdin is
// closed: what was written is staged in a guest file (stdinFile), uploaded as
// it is written, and the command reads that file, or /dev/null where nothing
// was written. The toolbox takes a command's input only as text, by a call
// whose end of input its documents do not give (DESIGN.md).
type process struct {
	m       *vm
	session string
	req     machine.ExecRequest

	mu        sync.Mutex
	stdin     *io.PipeWriter // the upload being written, from the first Write
	stdinFile string
	uploaded  chan error
	closed    bool // CloseStdin has begun: no Write starts an upload after it

	stdinOnce sync.Once
	started   chan struct{} // closed once the command started, or failed to
	id        string
	startErr  error

	closeOnce sync.Once
}

var _ machine.Process = (*process)(nil)

// Write stages p for the command's stdin.
func (p *process) Write(b []byte) (int, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return 0, fmt.Errorf("daytona: stdin: %w", io.ErrClosedPipe)
	}
	if p.stdin == nil {
		pr, pw := io.Pipe()
		p.stdin, p.stdinFile, p.uploaded = pw, "/var/tmp/dvm-stdin-"+fsutil.RandomHex(8), make(chan error, 1)
		go func() {
			err := p.m.d.api.upload(context.Background(), p.m.sb, p.stdinFile, pr)
			pr.CloseWithError(err) // a write after a failed upload fails
			p.uploaded <- err
		}()
	}
	w := p.stdin
	p.mu.Unlock()
	return w.Write(b)
}

// CloseStdin ends the command's stdin, and starts it.
func (p *process) CloseStdin() error {
	p.stdinOnce.Do(func() {
		defer close(p.started)
		p.mu.Lock()
		p.closed = true // a Write racing this one starts no second upload
		w, file, uploaded := p.stdin, p.stdinFile, p.uploaded
		p.mu.Unlock()
		input := "/dev/null"
		if w != nil {
			_ = w.Close()
			if err := <-uploaded; err != nil {
				p.startErr = fmt.Errorf("daytona: exec: stdin: %w", err)
				return
			}
			input = file
		}
		p.id, p.startErr = p.m.d.api.execAsync(context.Background(), p.m.sb, p.session, command(p.req, input))
		if p.startErr != nil {
			p.startErr = execError(p.startErr)
		}
	})
	return nil
}

// Wait waits for the command to start (its stdin closed), then copies its
// output (a nil writer discards it, as archil's) until it exits, and
// returns its exit code.
//
// Output is streamed as the command writes it (api.follow), and made whole
// at the end: once the command has an exit code, the stream gets
// followGrace to end, and the command's full logs give whatever the stream
// did not. The toolbox may not close the stream when a command ends, and a
// stream that fails or never opens loses nothing.
func (p *process) Wait(stdout, stderr io.Writer) (int, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	<-p.started
	if p.startErr != nil {
		return -1, p.startErr
	}
	out, errOut := newStreamed(stdout), newStreamed(stderr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	streamed := make(chan struct{})
	go func() {
		defer close(streamed)
		_ = p.m.d.api.follow(ctx, p.m.sb, p.session, p.id, out, errOut)
	}()
	code, err := p.exitCode(ctx)
	if err == nil {
		select {
		case <-streamed:
		case <-time.After(p.m.d.followGrace):
		}
	}
	cancel()
	<-streamed
	if err != nil {
		return -1, err
	}
	logs, err := p.m.d.api.logs(context.Background(), p.m.sb, p.session, p.id)
	if err != nil {
		return -1, fmt.Errorf("daytona: exec: output: %w", err)
	}
	if err := out.finish(logs.Stdout); err != nil {
		return -1, fmt.Errorf("daytona: exec: stdout: %w", err)
	}
	if err := errOut.finish(logs.Stderr); err != nil {
		return -1, fmt.Errorf("daytona: exec: stderr: %w", err)
	}
	return code, nil
}

// exitCode reads the command until it has an exit code. A toolbox that
// does not answer for now (machine.ErrUnavailable) is read again for up to
// watchGrace: the command still runs.
func (p *process) exitCode(ctx context.Context) (int, error) {
	var failing time.Time
	for {
		cmd, err := p.m.d.api.command(ctx, p.m.sb, p.session, p.id)
		if errors.Is(err, machine.ErrUnavailable) {
			if failing.IsZero() {
				failing = time.Now()
			}
			if time.Since(failing) <= watchGrace {
				time.Sleep(p.m.d.poll)
				continue
			}
		}
		if err != nil {
			return -1, fmt.Errorf("daytona: exec: %w", err)
		}
		failing = time.Time{}
		if cmd.ExitCode != nil {
			return *cmd.ExitCode, nil
		}
		time.Sleep(p.m.d.poll)
	}
}

// streamed passes on what the stream gives, and follows it as the
// toolbox's log has it. A log is a JSON string, in which encoding/json
// writes every byte that isn't UTF-8 as U+FFFD, so it carries text whole
// and binary output only as text with replacements. logLen and sum are the
// length and hash of the log's form of what was streamed; partial is the
// start of a rune split across writes, not yet rendered; lossy is set once
// a byte was replaced.
type streamed struct {
	w       io.Writer
	sum     hash.Hash
	logLen  int
	partial []byte
	lossy   bool
}

func newStreamed(w io.Writer) *streamed { return &streamed{w: w, sum: sha256.New()} }

func (s *streamed) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	s.render(p[:n])
	return n, err
}

// render adds p to the log's form of what was streamed.
func (s *streamed) render(p []byte) {
	b := append(s.partial, p...)
	s.partial = nil
	for len(b) > 0 {
		r, size := utf8.DecodeRune(b)
		switch {
		case r == utf8.RuneError && size == 1 && !utf8.FullRune(b):
			s.partial = append([]byte(nil), b...)
			return
		case r == utf8.RuneError && size == 1:
			s.add([]byte(string(utf8.RuneError)))
			s.lossy = true
		default:
			s.add(b[:size])
		}
		b = b[size:]
	}
}

func (s *streamed) add(p []byte) {
	s.sum.Write(p)
	s.logLen += len(p)
}

// finish writes what of log, the command's whole output as its log has it,
// the stream did not give. It does so only where the log agrees with what
// was streamed, and only text: a rest after output that wasn't UTF-8, or
// one with U+FFFD in it, can't be told from replacements, so it is an
// error rather than output made up.
func (s *streamed) finish(log string) error {
	from := s.logLen // where the rest's first rune starts
	if partial := s.partial; len(partial) > 0 {
		s.partial = nil
		// A rune split where the stream stopped: the log has it whole if it
		// was one, and the stream gave its first bytes already. Otherwise
		// they were bytes that aren't UTF-8, each a U+FFFD in the log.
		if s.logLen < len(log) && strings.HasPrefix(log[s.logLen:], string(partial)) {
			s.add(partial)
		} else {
			for range partial {
				s.add([]byte(string(utf8.RuneError)))
			}
			s.lossy = true
		}
	}
	if s.logLen >= len(log) {
		return nil
	}
	if sum := sha256.Sum256([]byte(log[:s.logLen])); !bytes.Equal(sum[:], s.sum.Sum(nil)) {
		return errors.New("the stream stopped early, and the log doesn't agree with what it gave")
	}
	rest := log[s.logLen:]
	if s.lossy || strings.ContainsRune(log[from:], utf8.RuneError) {
		return errors.New("the stream stopped early in output that isn't text, which the log can't carry")
	}
	_, err := io.WriteString(s.w, rest)
	return err
}

// Close deletes the process's session, which ends a command still running,
// and the staged stdin. A Wait still waiting for the command to start ends
// with an error.
func (p *process) Close() error {
	var err error
	p.closeOnce.Do(func() {
		p.stdinOnce.Do(func() {
			p.startErr = fmt.Errorf("daytona: exec: closed before its stdin was: %w", io.ErrClosedPipe)
			p.mu.Lock()
			if p.stdin != nil {
				_ = p.stdin.CloseWithError(io.ErrClosedPipe)
			}
			p.mu.Unlock()
			close(p.started)
		})
		err = p.m.d.api.deleteSession(context.Background(), p.m.sb, p.session)
		if isNotFound(err) {
			err = nil
		}
		p.mu.Lock()
		file := p.stdinFile
		p.mu.Unlock()
		if file != "" {
			p.m.remove(file)
		}
	})
	return err
}

// run runs req to completion and fails on any exit but 0, with what the
// command printed to stderr.
func (m *vm) run(ctx context.Context, req machine.ExecRequest, stdout io.Writer) error {
	var stderr bytes.Buffer
	code, err := machine.Run(ctx, m, req, nil, stdout, &stderr)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr.Bytes()))
	}
	return err
}

// CopyTo uploads the tar to a file in the guest's /var/tmp, then extracts
// it, since the toolbox takes no stdin a tar could stream through.
func (m *vm) CopyTo(ctx context.Context, dir string, tarStream io.Reader) error {
	tmp := "/var/tmp/dvm-copy-" + fsutil.RandomHex(8) + ".tar"
	if err := m.d.api.upload(ctx, m.sb, tmp, tarStream); err != nil {
		m.remove(tmp) // a part of it may have arrived
		return fmt.Errorf("daytona: copy into %s: %w", dir, err)
	}
	if err := m.run(ctx, script(copyInScript, dir, tmp), io.Discard); err != nil {
		// The script removes the tar itself, unless it never ran to its end:
		// a cancel deletes its session, or the toolbox failed.
		m.remove(tmp)
		return fmt.Errorf("daytona: copy into %s: %w", dir, err)
	}
	return nil
}

// CopyFrom writes path as a tar to a file in the guest's /var/tmp, then
// downloads it; closing the stream removes the file.
func (m *vm) CopyFrom(ctx context.Context, path string) (io.ReadCloser, error) {
	tmp := "/var/tmp/dvm-copy-" + fsutil.RandomHex(8) + ".tar"
	if err := m.run(ctx, script(copyOutScript, path, tmp), io.Discard); err != nil {
		m.remove(tmp) // as CopyTo: the script may have made it and not ended
		return nil, fmt.Errorf("daytona: copy from %s: %w", path, err)
	}
	body, err := m.d.api.download(ctx, m.sb, tmp)
	if err != nil {
		m.remove(tmp)
		return nil, fmt.Errorf("daytona: copy from %s: %w", path, err)
	}
	return &copyStream{ReadCloser: body, close: func() { m.remove(tmp) }}, nil
}

// remove deletes a guest file the driver made, ignoring a failure. It
// outlives the caller's context, which a cancel has ended, but not
// callTimeout: a cleanup never holds its caller up for longer.
func (m *vm) remove(path string) {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	_ = m.run(ctx, machine.ExecRequest{Argv: []string{"rm", "-f", "--", path}}, io.Discard)
}

// copyStream is CopyFrom's tar, whose Close removes the guest's copy.
type copyStream struct {
	io.ReadCloser
	close func()
	once  sync.Once
}

func (s *copyStream) Close() error {
	err := s.ReadCloser.Close()
	s.once.Do(s.close)
	return err
}

func (m *vm) Info(ctx context.Context) (machine.GuestInfo, error) {
	var out bytes.Buffer
	if err := m.run(ctx, script(infoScript), &out); err != nil {
		return machine.GuestInfo{}, fmt.Errorf("daytona: info: %w", err)
	}
	lines := strings.Fields(out.String())
	if len(lines) != 2 {
		return machine.GuestInfo{}, fmt.Errorf("daytona: info: the guest answered %q", out.String())
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[lines[0]]
	if arch == "" {
		arch = lines[0]
	}
	return machine.GuestInfo{OS: string(machine.Linux), Arch: arch, Hostname: lines[1]}, nil
}

// Shutdown flushes the guest's writes and asks Daytona to stop the sandbox,
// returning once Daytona has accepted; Done closes when it has stopped. A
// flush that fails is an error, and no stop is asked: the caller's fallback
// is Kill. A reboot is unsupported.
func (m *vm) Shutdown(ctx context.Context, reboot bool) error {
	if reboot {
		return fmt.Errorf("daytona: a reboot: %w", machine.ErrUnsupported)
	}
	if err := m.run(ctx, machine.ExecRequest{Argv: []string{"sync"}}, io.Discard); err != nil {
		return fmt.Errorf("daytona: shutdown %s: flush: %w", m.sb.Name, err)
	}
	if err := m.d.api.stop(ctx, m.sb.ID, false); err != nil && !isNotFound(err) {
		return fmt.Errorf("daytona: shutdown %s: %w", m.sb.Name, err)
	}
	return nil
}

// Kill force-stops the sandbox and waits until it has stopped. A stop
// Daytona refuses because the sandbox has already stopped is no error.
func (m *vm) Kill(ctx context.Context) error {
	if err := m.d.api.stop(ctx, m.sb.ID, true); err != nil && !isNotFound(err) {
		if sb, readErr := m.d.api.sandbox(ctx, m.sb.ID); readErr != nil || sb.State != stateStopped {
			return fmt.Errorf("daytona: kill %s: %w", m.sb.Name, err)
		}
	}
	m.watch()
	select {
	case <-m.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(waitLimit):
		return fmt.Errorf("daytona: kill %s: still running after %s; it may still be running", m.sb.Name, waitLimit)
	}
}

// Pause is not done yet: Capabilities does not report it.
func (*vm) Pause(context.Context) error {
	return fmt.Errorf("daytona: pause: %w", machine.ErrUnsupported)
}

func (m *vm) Done() <-chan struct{} { m.watch(); return m.done }

func (m *vm) Err() error {
	m.watch()
	select {
	case <-m.done:
		return m.err
	default:
		return nil
	}
}

// Dial is unsupported: the driver lists no ports.
func (*vm) Dial(context.Context, uint32) (net.Conn, error) {
	return nil, fmt.Errorf("daytona: a guest port: %w", machine.ErrUnsupported)
}

// live are the states of a sandbox that runs, or is moving between running
// states (a resize, a snapshot, a fork, a pause or resume, a stop not yet
// done), or whose state Daytona doesn't know for now (unknown): the watch
// keeps reading while it is in one, so a VM is not given up as gone while
// Daytona has lost sight of it.
var live = map[string]bool{
	stateStarted: true, "starting": true, "stopping": true, statePausing: true, statePaused: true,
	"resuming": true, "resizing": true, "snapshotting": true, "forking": true, "unknown": true,
}

// watch starts, once, reading the sandbox until it is no longer live, or
// Daytona has not answered for watchGrace, which gives the machine up with
// an error. A sandbox that ends in Daytona's error state is the machine's
// error.
func (m *vm) watch() {
	m.once.Do(func() {
		go func() {
			defer close(m.done)
			var failing time.Time
			for {
				sb, err := m.d.api.sandbox(context.Background(), m.sb.ID)
				switch {
				case isNotFound(err):
					return
				case err != nil:
					if failing.IsZero() {
						failing = time.Now()
					} else if time.Since(failing) > watchGrace {
						m.err = fmt.Errorf("daytona: gave %s up: Daytona has not answered for %s, and it may still be running: %w", m.sb.Name, watchGrace, err)
						return
					}
				case sb.State == stateError:
					m.err = fmt.Errorf("daytona: %s is in error: %s", m.sb.Name, sb.ErrorReason)
					return
				case !live[sb.State]:
					return
				default:
					failing = time.Time{}
				}
				time.Sleep(m.d.poll)
			}
		}()
	})
}
