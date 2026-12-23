package archil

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

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/internal/execcopy"
)

// An archil guest's operations are Archil's process API, with no agent of
// disco-vm's in the guest (ADR 26-11-03-676), each entering systemd's
// namespaces (systemd.go, ADR 26-11-20-447). A process runs as root, in the
// request's directory, with its variables, its argv one quoted command line;
// another account is runuser's. A copy is
// tar over such a process (execcopy, ADR 26-12-16-612). A shutdown is a
// flush and Archil's stop.

// The script Info runs, with sh, as root.
const (
	infoScript = `uname -m; hostname`
)

// quote makes s one shell word.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func quoteAll(words []string) string {
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = quote(w)
	}
	return strings.Join(quoted, " ")
}

// command is the line a process runs for req: enterScript's, which runs
// its argv in systemd's namespaces, in its directory ("/" when empty), as
// root or as another account, with that account's HOME. The process itself
// starts in Archil's namespaces, at "/".
func command(req machine.ExecRequest) string {
	dir := req.Dir
	if dir == "" {
		dir = "/"
	}
	return "exec " + quoteAll(append([]string{"sh", "-c", enterScript, "sh", dir, req.User}, req.Argv...))
}

// envOf is a request's variables as the process API takes them.
func envOf(req machine.ExecRequest) map[string]string {
	env := map[string]string{}
	for _, kv := range req.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// script is the request that runs a script with sh, with args after it as $1
// and on.
func script(text string, args ...string) machine.ExecRequest {
	return machine.ExecRequest{Argv: append([]string{"sh", "-c", text, "sh"}, args...)}
}

// guestMachine is a running sandbox. Nothing ties it to this process: Archil
// runs it, and any number of processes may hold one (Attach). It watches the
// sandbox's state only once something asks whether it stopped.
type guestMachine struct {
	api      *api
	id, name string
	done     chan struct{}
	err      error
	once     sync.Once
	watching sync.Once
	ctx      context.Context
	stop     context.CancelFunc
	killed   atomic.Bool
	// last is the status watch or stopEnded last read, so a Kill that runs
	// out of time says what Archil was answering.
	last atomic.Value
	// killLimit bounds Kill, from its call until the sandbox has stopped.
	killLimit time.Duration
	// startLimit bounds the wait for a start under way before a stop.
	startLimit time.Duration
}

var _ machine.Machine = (*guestMachine)(nil)

func newMachine(a *api, id, name string) *guestMachine {
	ctx, stop := context.WithCancel(context.Background())
	return &guestMachine{api: a, id: id, name: name, done: make(chan struct{}), ctx: ctx, stop: stop, killLimit: waitLimit, startLimit: pendingLimit}
}

// Exec starts req through the process API. The process is not bound to ctx,
// which only bounds starting it. One that asks for ExactOutput is an exact
// process (startProcess): it fails at the first output Archil drops.
func (m *guestMachine) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	if len(req.Argv) == 0 {
		return nil, errors.New("archil: exec of nothing")
	}
	select {
	case <-m.done:
		return nil, fmt.Errorf("archil: %s is stopped", m.name)
	default:
	}
	p, err := m.api.startProcess(ctx, m.id, command(req), "/", envOf(req), true, req.ExactOutput)
	if err != nil {
		return nil, err
	}
	return &execProcess{p: p}, nil
}

// execProcess is a process as machine.Process.
type execProcess struct {
	p *process

	closeOnce sync.Once
	closeErr  error
}

func (e *execProcess) Write(b []byte) (int, error)                { return e.p.Write(b) }
func (e *execProcess) CloseStdin() error                          { return e.p.CloseStdin() }
func (e *execProcess) Wait(stdout, stderr io.Writer) (int, error) { return e.p.Wait(stdout, stderr) }

// Close kills the process if it still runs, and ends its connection.
func (e *execProcess) Close() error {
	e.closeOnce.Do(func() { e.closeErr = e.p.Kill() })
	return e.closeErr
}

// CopyTo copies over Exec: Archil has no file copy that meets Guest's contract.
func (m *guestMachine) CopyTo(ctx context.Context, dir string, tarStream io.Reader) error {
	return execcopy.CopyTo(ctx, m, dir, tarStream)
}

// CopyFrom copies over Exec, as CopyTo does.
func (m *guestMachine) CopyFrom(ctx context.Context, path string) (io.ReadCloser, error) {
	return execcopy.CopyFrom(ctx, m, path)
}

func (m *guestMachine) Info(ctx context.Context) (machine.GuestInfo, error) {
	var out, stderr bytes.Buffer
	// infoScript only reads, so a lost connection runs it again.
	err := rerunLost(ctx, func() error {
		out.Reset()
		stderr.Reset()
		code, err := machine.Run(ctx, m, script(infoScript), nil, &out, &stderr)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr.Bytes()))
		}
		return err
	})
	if err != nil {
		return machine.GuestInfo{}, fmt.Errorf("archil: info: %w", err)
	}
	lines := strings.Fields(out.String())
	if len(lines) != 2 {
		return machine.GuestInfo{}, fmt.Errorf("archil: info: the guest answered %q", out.String())
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[lines[0]]
	if arch == "" {
		arch = lines[0]
	}
	return machine.GuestInfo{OS: string(machine.Linux), Arch: arch, Hostname: lines[1]}, nil
}

// Shutdown kills systemd and flushes the guest's writes, the data volume's
// with Archil's client (haltScript), then asks Archil's stop, which
// checkpoints the disk; it returns once Archil has accepted it, and Done
// closes when Archil says the sandbox stopped. Nothing in the guest is shut
// down: a discobox has no shutdown to run, and Archil's stop of a guest
// still running systemd waited out its grace, about 30 s (vm#217). A flush
// that fails is an error, and no stop is asked: the caller's fallback is
// Kill. Where the sandbox holds a port token, a request can start it again, so
// Shutdown returns once the stop has been seen through, or errStartedAgain;
// one not seen through when ctx ends is left to Done. A paused sandbox runs
// nothing to flush and is stopped as it is; one still pausing is waited for,
// and flushed if Archil gives the pause up. A reboot is refused: Archil has
// none, and a stop and a start would leave the start in a goroutine of this
// process.
func (m *guestMachine) Shutdown(ctx context.Context, reboot bool) error {
	if reboot {
		return fmt.Errorf("archil: a reboot: %w", machine.ErrUnsupported)
	}
	s, err := m.api.sandbox(ctx, m.id)
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("archil: %s: %w", m.name, err)
	}
	if err == nil {
		if s, err = m.startEnded(ctx, s); err != nil {
			return err
		}
		if s, err = m.api.pauseEnded(ctx, s); err != nil {
			return err
		}
	}
	if s.Status == "running" {
		if err := m.api.halt(ctx, m.id, m.name, dataDiskPath); err != nil {
			return err
		}
	}
	ran, err := m.stopSandbox(ctx)
	if err != nil {
		return err
	}
	if !m.holdsTokens(ctx) {
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, m.killLimit)
	defer cancel()
	switch err := m.stopEnded(wait, ran); {
	case errors.Is(err, errStartedAgain):
		return err
	case err == nil:
		// Done is closed here, so the caller does not wait for the watcher
		// to see what this has, within a timeout that may be nearly spent.
		// A sandbox that failed is left to the watcher, which says why.
		if last, _ := m.last.Load().(string); last == "stopped" || last == "exited" {
			m.finish(nil)
		}
	case wait.Err() == nil:
		// The stop asked again of one that was starting failed.
		return err
	}
	return nil
}

// startEnded is s, read again once Archil is done starting it, so that a
// start under way when a stop is asked is not taken for one after it. It waits
// up to startLimit, and returns a sandbox still pending then, whose stop Archil
// may still take. A read that fails is tried again.
func (m *guestMachine) startEnded(ctx context.Context, s sandbox) (sandbox, error) {
	deadline := time.Now().Add(m.startLimit)
	for s.Status == "pending" && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return s, fmt.Errorf("archil: %s is still starting: %w", m.name, ctx.Err())
		case <-time.After(time.Second):
		}
		if now, err := m.api.sandbox(ctx, m.id); err == nil {
			s = now
		} else if isNotFound(err) {
			break
		}
	}
	return s, nil
}

// stillStarting stands for the running_at of a stop asked of a sandbox still
// starting, which has none to compare with: stopEnded asks the stop again once
// the sandbox runs.
var stillStarting time.Time

// stopSandbox asks Archil to stop the sandbox, as it is: running, or
// paused. One still pausing is waited for, since Archil refuses its stop. A
// stop Archil refuses, as stopAccepted reads a 409, is an error. It returns
// when the sandbox had last started running before the ask, which stopEnded
// needs, so a sandbox that cannot be read is not asked to stop. One still
// starting returns stillStarting.
func (m *guestMachine) stopSandbox(ctx context.Context) (time.Time, error) {
	s, err := m.api.sandbox(ctx, m.id)
	// One bad answer is not a reason to fail a stop, so the read is tried
	// three times.
	for try := 1; err != nil && !isNotFound(err) && try < 3; try++ {
		select {
		case <-ctx.Done():
			return time.Time{}, fmt.Errorf("archil: stop %s: %w", m.name, err)
		case <-time.After(time.Second):
		}
		s, err = m.api.sandbox(ctx, m.id)
	}
	switch {
	case isNotFound(err):
		return time.Time{}, nil
	case err != nil:
		return time.Time{}, fmt.Errorf("archil: stop %s: %w", m.name, err)
	}
	if s, err = m.api.pauseEnded(ctx, s); err != nil {
		return time.Time{}, err
	}
	ran := s.RunningAt
	if s.Status == "pending" {
		ran = stillStarting
	}
	if err := m.api.stopAccepted(ctx, m.id); err != nil && !isNotFound(err) {
		return time.Time{}, fmt.Errorf("archil: stop %s: %w", m.name, err)
	}
	return ran, nil
}

// errStartedAgain is a stop that did not last.
var errStartedAgain = errors.New("running again after its stop")

// stopEnded polls until the stop just asked of the sandbox has ended: nil once
// it is no longer running, errStartedAgain once it runs with a later
// running_at than ran, which a stop that is only slow does not, or ctx's
// error. Archil starts a sandbox again within about a second of its stop
// where a request with a port token waits on it (vm#403), so one that holds a
// token is taken for stopped only when the next poll finds it so too. It
// polls for its own caller alone: the machine's watcher says only that a stop
// was seen, and outlives the call.
func (m *guestMachine) stopEnded(ctx context.Context, ran time.Time) error {
	// confirming says the last poll found a sandbox with a token stopped.
	confirming := false
	for {
		s, err := m.api.sandbox(ctx, m.id)
		switch {
		case isNotFound(err):
			return nil
		case err == nil:
			m.last.Store(s.Status)
			switch s.Status {
			case "running":
				switch {
				case ran.Equal(stillStarting):
					// The start under way has ended, or one since. A stop
					// asked now has a running_at to judge it by.
					ran = s.RunningAt
					m.api.haltQuietly(ctx, m.id, m.name, dataDiskPath)
					if err := m.api.stopAccepted(ctx, m.id); err != nil && !isNotFound(err) {
						return fmt.Errorf("archil: stop %s: %w", m.name, err)
					}
				case s.RunningAt.After(ran):
					return m.startedAgain(ctx)
				}
			case "stopped", "exited":
				if confirming || !m.holdsTokens(ctx) {
					return nil
				}
			case "failed", "deleted", "deleting":
				return nil
			}
			confirming = s.Status == "stopped" || s.Status == "exited"
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// holdsTokens reports whether a request could start the sandbox: it has a
// port token, or its tokens cannot be listed.
func (m *guestMachine) holdsTokens(ctx context.Context) bool {
	tokens, err := m.api.portTokens(ctx, m.id)
	return err != nil || len(tokens) > 0
}

// startedAgain is errStartedAgain with what started the sandbox, as far as
// its tokens tell.
func (m *guestMachine) startedAgain(ctx context.Context) error {
	if !m.holdsTokens(ctx) {
		return fmt.Errorf("archil: %s is %w: something started it again", m.name, errStartedAgain)
	}
	return fmt.Errorf("archil: %s is %w: a request with a port token started it, and may go on starting it until the token is revoked or expires", m.name, errStartedAgain)
}

// waitReady waits until a process runs in the sandbox, so a command run after
// Start reaches it. A sandbox that stops first ends the wait. It asks
// Archil itself rather than through Done, which would leave the machine
// watched.
func (m *guestMachine) waitReady(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var last error
	for {
		code, _, stderr, err := m.api.run(ctx, m.id, "true", "", nil)
		if err == nil && code != 0 {
			err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr))
		}
		if err == nil {
			return nil
		}
		last = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("archil: %s did not answer: %w (last: %w)", m.name, ctx.Err(), last)
		case <-time.After(time.Second):
		}
		if s, err := m.api.sandbox(ctx, m.id); err == nil && s.Status != "running" && s.Status != "pending" {
			return fmt.Errorf("archil: %s is %s before it answered", m.name, s.Status)
		}
	}
}

func (m *guestMachine) watched() <-chan struct{} {
	m.watching.Do(func() { go m.watch() })
	return m.done
}

// watch polls the sandbox's state until it is not running. One with a port
// token is taken for stopped only when two polls find it so, as stopEnded's
// are. A remote API that stops answering gives the machine up after a while
// rather than hold its caller forever.
func (m *guestMachine) watch() {
	failing := time.Time{}
	// confirming says the last poll found a sandbox with a token stopped.
	confirming := false
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
		s, err := m.api.sandbox(m.ctx, m.id)
		switch {
		case isNotFound(err):
			m.finish(fmt.Errorf("archil: sandbox of %s was deleted", m.name))
			return
		case err != nil:
			if failing.IsZero() {
				failing = time.Now()
			} else if time.Since(failing) > 5*time.Minute {
				m.finish(fmt.Errorf("archil: gave up on %s: %w", m.name, err))
				return
			}
			continue
		}
		failing = time.Time{}
		m.last.Store(s.Status)
		switch s.Status {
		case "stopped", "exited":
			// The listing is bounded: the watcher has no caller to give up.
			ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
			done := confirming || !m.holdsTokens(ctx)
			cancel()
			if done {
				m.finish(nil)
				return
			}
		case "failed", "deleted", "deleting":
			m.finish(fmt.Errorf("archil: %s is %s: %s", m.name, s.Status, s.ExitReason))
			return
		}
		confirming = s.Status == "stopped" || s.Status == "exited"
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

// Kill kills systemd where the guest answers, without a flush, then stops
// the sandbox through Archil and waits for it to stop, all within killLimit:
// a sandbox Archil leaves running or stopping is an error naming the status
// it last reported, not a wait without end (vm#256), since a caller may kill
// with no deadline of its own. The driver reports killLimit, and a margin,
// as its Capabilities.KillLimit, so the engine does not give up first
// (vm#385). One that is running again after the stop is errStartedAgain, and
// Kill does not close Done.
func (m *guestMachine) Kill(ctx context.Context) error {
	m.killed.Store(true)
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, m.killLimit)
	defer cancel()
	// bounded says a wait that ran out of killLimit, not the caller's ctx,
	// left the sandbox as it was.
	bounded := func(err error) error {
		if parent.Err() == nil && ctx.Err() != nil {
			return fmt.Errorf("archil: %s was not stopped within %s and may still be running: %w", m.name, m.killLimit, err)
		}
		return err
	}
	if s, err := m.api.sandbox(ctx, m.id); err == nil {
		if s, err = m.startEnded(ctx, s); err != nil {
			return bounded(err)
		}
		if s, err = m.api.pauseEnded(ctx, s); err != nil {
			return bounded(err)
		}
		if s.Status == "running" {
			m.api.haltQuietly(ctx, m.id, m.name, "")
		}
	}
	ran, err := m.stopSandbox(ctx)
	if err != nil {
		return bounded(err)
	}
	err = m.stopEnded(ctx, ran)
	switch {
	case err == nil:
		m.finish(nil)
		return nil
	case errors.Is(err, errStartedAgain):
		return err
	case parent.Err() != nil:
		return parent.Err()
	case ctx.Err() == nil:
		// The stop asked again of one that was starting failed.
		return err
	}
	last, _ := m.last.Load().(string)
	if last == "" {
		last = "unknown"
	}
	return fmt.Errorf("archil: %s did not stop within %s and may still be running: Archil last reported it %s", m.name, m.killLimit, last)
}

// Pause pauses the sandbox through Archil (its caller pause), which
// snapshots its memory and processes, and returns once Archil says it is
// paused. One paused is left so, and one still pausing is waited out; one
// still starting is paused once it runs. A pause Archil gives up, the
// sandbox running again, is an error at once. One stopped is
// machine.ErrNotRunning.
func (m *guestMachine) Pause(ctx context.Context) error {
	s, err := m.api.sandbox(ctx, m.id)
	if err != nil {
		return fmt.Errorf("archil: %s: %w", m.name, err)
	}
	switch s.Status {
	case "paused":
		return nil
	case "pausing":
		return m.waitPaused(ctx)
	case "pending":
		// Archil pauses a sandbox only once it runs.
		if _, err := m.api.waitFor(ctx, m.id, "running"); err != nil {
			return err
		}
	case "running":
	default:
		return fmt.Errorf("archil: %s is %s: %w", m.name, s.Status, machine.ErrNotRunning)
	}
	if err := m.api.pause(ctx, m.id); err != nil {
		if !isConflict(err) {
			return fmt.Errorf("archil: pause %s: %w", m.name, err)
		}
		// A conflict is a sandbox that changed under the call, or one
		// Archil will not pause as it is: one running, or starting, is
		// refused, and has no pause to wait for.
		s, serr := m.api.sandbox(ctx, m.id)
		switch {
		case serr != nil:
			return fmt.Errorf("archil: pause %s: %w", m.name, errors.Join(err, serr))
		case s.Status == "running" || s.Status == "pending":
			return fmt.Errorf("archil: pause %s: %w", m.name, err)
		}
	}
	// Archil's docs say a sandbox whose pause it has taken reports pausing
	// until it is paused, so one running was given up.
	return m.waitPaused(ctx)
}

// waitPaused waits until the sandbox, whose pause Archil has taken, is
// paused, and says how the pause ended where it is not.
func (m *guestMachine) waitPaused(ctx context.Context) error {
	s, err := m.api.waitFor(ctx, m.id, "paused", "running", "stopped", "exited")
	switch {
	case err != nil:
		return err
	case s.Status == "paused":
		return nil
	case s.Status == "running":
		return fmt.Errorf("archil: pause %s: Archil gave the pause up, and the sandbox is running again", m.name)
	}
	return fmt.Errorf("archil: %s is %s, not paused: %w", m.name, s.Status, machine.ErrNotRunning)
}

func (m *guestMachine) Done() <-chan struct{} { return m.watched() }

func (m *guestMachine) Err() error {
	<-m.watched()
	return m.err
}

// Dial is unsupported: Archil reaches no port of a sandbox but the ones it
// exposes publicly.
func (m *guestMachine) Dial(context.Context, uint32) (net.Conn, error) {
	return nil, fmt.Errorf("archil: a guest port: %w", machine.ErrUnsupported)
}
