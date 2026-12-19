package daytona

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

// A daytona guest's operations are the toolbox's processes, with no agent
// of disco-vm's in the guest (ADR 26-11-03-676), each entering systemd's
// namespaces (systemd.go). A process runs as root, in the request's
// directory, with its variables; another account is runuser's. A copy is
// tar over such a process (execcopy, ADR 26-12-16-612). A shutdown is a
// flush and Daytona's stop.

// The script Info runs, with sh, as root.
const (
	infoScript = `uname -m; hostname`
)

// command is the argv a process runs for req: enterScript's, which runs
// its argv in systemd's namespaces, in its directory ("/" when empty), as
// root or as another account, with that account's HOME. The process itself
// starts in the toolbox's namespaces, at "/".
func command(req machine.ExecRequest) []string {
	dir := req.Dir
	if dir == "" {
		dir = "/"
	}
	return append([]string{"sh", "-c", enterScript, "sh", dir, req.User}, req.Argv...)
}

// envOf is a request's variables as the toolbox takes them.
func envOf(req machine.ExecRequest) map[string]string {
	if len(req.Env) == 0 {
		return nil
	}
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

// guestMachine is a running sandbox. Nothing ties it to this process:
// Daytona runs it, and any number of processes may hold one (Attach). It
// watches the sandbox's status only once something asks whether it
// stopped.
type guestMachine struct {
	api            *api
	id, name, base string
	done           chan struct{}
	err            error
	once           sync.Once
	watching       sync.Once
	ctx            context.Context
	stop           context.CancelFunc
	killed         atomic.Bool
	// last is the status watch last read, so a Kill that runs out of time
	// says what Daytona was answering.
	last atomic.Value
	// killLimit bounds Kill, from its call until the sandbox has stopped.
	killLimit time.Duration
	// poll is how often watch reads the sandbox.
	poll time.Duration
}

var _ machine.Machine = (*guestMachine)(nil)

func newMachine(a *api, sb sandbox, name string, poll time.Duration) *guestMachine {
	ctx, stop := context.WithCancel(context.Background())
	return &guestMachine{api: a, id: sb.ID, name: name, base: sb.ToolboxURL, done: make(chan struct{}), ctx: ctx, stop: stop, killLimit: waitLimit, poll: poll}
}

// Exec starts req as a toolbox process. The process is not bound to ctx,
// which only bounds starting it.
func (m *guestMachine) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	if len(req.Argv) == 0 {
		return nil, errors.New("daytona: exec of nothing")
	}
	select {
	case <-m.done:
		return nil, fmt.Errorf("daytona: %s is stopped", m.name)
	default:
	}
	p, err := m.api.startProcess(ctx, m.id, m.base, command(req), "/", envOf(req), true)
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

// Close kills the process if it still runs, and ends its output stream.
func (e *execProcess) Close() error {
	e.closeOnce.Do(func() { e.closeErr = e.p.Kill() })
	return e.closeErr
}

// CopyTo copies over Exec: Daytona has no file copy that meets Guest's contract.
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

// Shutdown kills systemd and flushes the guest's writes (haltScript), then
// asks Daytona's stop; it returns once Daytona has accepted it, and Done
// closes when Daytona says the sandbox stopped. Nothing in the guest is
// shut down in order: a discobox has no shutdown to run. A flush that fails
// is an error, and no stop is asked: the caller's fallback is Kill. A
// paused sandbox runs nothing to flush and is stopped as it is. A reboot is
// refused: a stop and a start would leave the start in a goroutine of this
// process.
func (m *guestMachine) Shutdown(ctx context.Context, reboot bool) error {
	if reboot {
		return fmt.Errorf("daytona: a reboot: %w", machine.ErrUnsupported)
	}
	sb, err := m.api.sandbox(ctx, m.id)
	if err != nil && !isNotFound(err) {
		return fmt.Errorf("daytona: %s: %w", m.name, err)
	}
	if err == nil && sb.runs() {
		if err := m.halt(ctx); err != nil {
			return err
		}
	}
	return m.stopSandbox(ctx)
}

// stopSandbox asks Daytona to stop the sandbox, as it is: running, or
// paused. One still pausing is waited for first.
func (m *guestMachine) stopSandbox(ctx context.Context) error {
	if sb, err := m.api.sandbox(ctx, m.id); err == nil && sb.Status == statusPausing {
		if _, err := waitFor(ctx, m.api, m.id, m.poll, statusPaused); err != nil {
			return err
		}
	}
	if err := m.api.stop(ctx, m.id); err != nil && !isNotFound(err) {
		return fmt.Errorf("daytona: stop %s: %w", m.name, err)
	}
	return nil
}

// readyLimit bounds a wait for a sandbox's toolbox to answer, and
// readyAttempt each try of it.
var (
	readyLimit   = time.Minute
	readyAttempt = 30 * time.Second
)

// errDeaf is a running sandbox whose toolbox did not answer within
// readyLimit.
var errDeaf = errors.New("its toolbox did not answer")

// waitReady waits until a process runs in the sandbox, so a command run
// after a start reaches it. A sandbox that stops first ends the wait. One
// still running whose toolbox never answered is errDeaf.
func (m *guestMachine) waitReady(ctx context.Context) error {
	return m.waitReadyFor(ctx, readyLimit)
}

// waitReadyFor is waitReady, waiting up to limit.
func (m *guestMachine) waitReadyFor(ctx context.Context, limit time.Duration) error {
	parent := ctx
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
	var last error
	for {
		// Each attempt is bounded on its own, so one call that hangs
		// leaves time for the next.
		attempt, cancelAttempt := context.WithTimeout(ctx, readyAttempt)
		code, _, stderr, err := m.api.run(attempt, m.id, m.base, []string{"true"}, nil)
		cancelAttempt()
		if err == nil && code != 0 {
			err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr))
		}
		if err == nil {
			return nil
		}
		last = err
		select {
		case <-ctx.Done():
			// Daytona is asked only where this wait's limit ran out: a
			// caller that canceled, or whose own deadline passed, should
			// not wait on one more call.
			report := ""
			if parent.Err() == nil {
				report = m.reported()
			}
			return fmt.Errorf("daytona: %s: %w within %s: %w (last: %w)%s", m.name, errDeaf, limit, ctx.Err(), last, report)
		case <-time.After(m.poll):
		}
		if sb, err := m.api.sandbox(ctx, m.id); err == nil && sb.Status != statusRunning && !starting[sb.Status] {
			return fmt.Errorf("daytona: %s is %s before it answered", m.name, sb.Status)
		}
	}
}

// reported is what Daytona says of the sandbox once its toolbox stayed
// silent, as a suffix for the error: its status and how long ago it last
// started (a resume moves it, Dec 11, 2026). A deaf toolbox is seen under a
// sandbox Daytona reads as running, so the status in the error tells a
// reader whether Daytona flags anything. Empty where the read fails.
func (m *guestMachine) reported() string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sb, err := m.api.sandbox(ctx, m.id)
	if err != nil {
		return ""
	}
	since := ""
	if age := time.Since(sb.Started); !sb.Started.IsZero() && age >= 0 {
		since = ", started " + age.Round(time.Second).String() + " ago"
	}
	msg := ""
	if sb.Error != "" {
		msg = ": " + sb.Error
	}
	return fmt.Sprintf(" [Daytona reports the sandbox %s%s%s]", sb.Status, since, msg)
}

// ready waits until the sandbox's toolbox answers. With cold, for a
// sandbox the caller has just booted cold, one whose toolbox does not is
// restarted (POST .../restart) and waited for twice as long, then, still
// deaf, stopped and started and waited for again. Without it, for one that
// ran or was paused before the call, a deaf toolbox is an error and the
// sandbox is left running: a restart would end its processes, and a resume
// is meant to keep them. About one started
// fork in eight was seen running with a toolbox that never answered, its
// boot log as any other's; a restart, or a stop and a start, brought it
// back, though once a restart did not within a minute (Dec 5, 2026).
func (m *guestMachine) ready(ctx context.Context, cold bool) error {
	err := m.waitReady(ctx)
	if !cold || !errors.Is(err, errDeaf) {
		return err
	}
	if rerr := m.api.restart(ctx, m.id); rerr != nil {
		return fmt.Errorf("%w (and its restart failed: %w)", err, rerr)
	}
	if _, werr := waitFor(ctx, m.api, m.id, m.poll, statusRunning); werr != nil {
		return fmt.Errorf("%w (and after its restart: %w)", err, werr)
	}
	if err = m.waitReadyFor(ctx, 2*readyLimit); !errors.Is(err, errDeaf) {
		return err
	}
	if serr := m.stopSandbox(ctx); serr != nil {
		return fmt.Errorf("%w (and its stop failed: %w)", err, serr)
	}
	if _, werr := waitFor(ctx, m.api, m.id, m.poll, statusStopped); werr != nil {
		return fmt.Errorf("%w (and after its stop: %w)", err, werr)
	}
	if serr := m.api.start(ctx, m.id); serr != nil {
		return fmt.Errorf("%w (and its start failed: %w)", err, serr)
	}
	if _, werr := waitFor(ctx, m.api, m.id, m.poll, statusRunning); werr != nil {
		return fmt.Errorf("%w (and after its start: %w)", err, werr)
	}
	return m.waitReadyFor(ctx, 2*readyLimit)
}

func (m *guestMachine) watched() <-chan struct{} {
	m.watching.Do(func() { go m.watch() })
	return m.done
}

// watch polls the sandbox's status until it is not running. An API that
// stops answering gives the machine up after a while rather than hold its
// caller forever.
func (m *guestMachine) watch() {
	failing := time.Time{}
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-time.After(m.poll * 2):
		}
		sb, err := m.api.sandbox(m.ctx, m.id)
		switch {
		case isNotFound(err):
			m.finish(fmt.Errorf("daytona: sandbox of %s was deleted", m.name))
			return
		case err != nil:
			if failing.IsZero() {
				failing = time.Now()
			} else if time.Since(failing) > 5*time.Minute {
				m.finish(fmt.Errorf("daytona: gave up on %s: %w", m.name, err))
				return
			}
			continue
		}
		failing = time.Time{}
		m.last.Store(sb.Status)
		switch sb.Status {
		case statusStopped:
			m.finish(nil)
			return
		case statusFailed, statusLost, statusDeleted, statusDeleting:
			m.finish(fmt.Errorf("daytona: %s is %s: %s", m.name, sb.Status, sb.Error))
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

// Kill kills systemd where the guest answers, without a flush, then stops
// the sandbox and waits for it to stop, all within killLimit: a sandbox
// Daytona leaves running or stopping is an error naming the status it last
// reported, not a wait without end, since a caller may kill with no
// deadline of its own. The driver reports killLimit, and a margin, as its
// Capabilities.KillLimit, so the engine does not give up first (vm#385).
func (m *guestMachine) Kill(ctx context.Context) error {
	m.watched()
	m.killed.Store(true)
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, m.killLimit)
	defer cancel()
	if sb, err := m.api.sandbox(ctx, m.id); err == nil && sb.runs() {
		m.haltQuietly(ctx)
	}
	if err := m.stopSandbox(ctx); err != nil {
		if parent.Err() == nil && ctx.Err() != nil {
			return fmt.Errorf("daytona: %s was not stopped within %s and may still be running: %w", m.name, m.killLimit, err)
		}
		return err
	}
	select {
	case <-m.done:
		return nil
	case <-ctx.Done():
		select {
		case <-m.done:
			return nil
		default:
		}
		if err := parent.Err(); err != nil {
			return err
		}
		last, _ := m.last.Load().(string)
		if last == "" {
			last = "unknown"
		}
		return fmt.Errorf("daytona: %s did not stop within %s and may still be running: Daytona last reported it %s", m.name, m.killLimit, last)
	}
}

// Pause pauses the sandbox through Daytona, which keeps its memory, and
// returns once Daytona says it is paused. One paused is left so, and one
// still pausing is waited out; one still starting is paused once it runs.
// One stopped is machine.ErrNotRunning.
func (m *guestMachine) Pause(ctx context.Context) error {
	sb, err := m.api.sandbox(ctx, m.id)
	if err != nil {
		return fmt.Errorf("daytona: %s: %w", m.name, err)
	}
	switch {
	case sb.Status == statusPaused:
		return nil
	case sb.Status == statusPausing:
		_, err := waitFor(ctx, m.api, m.id, m.poll, statusPaused)
		return err
	case starting[sb.Status]:
		if _, err := waitFor(ctx, m.api, m.id, m.poll, statusRunning); err != nil {
			return err
		}
	case sb.Status == statusRunning:
	default:
		return fmt.Errorf("daytona: %s is %s: %w", m.name, sb.Status, machine.ErrNotRunning)
	}
	if err := m.api.pause(ctx, m.id); err != nil {
		if !isConflict(err) {
			return fmt.Errorf("daytona: pause %s: %w", m.name, err)
		}
		// A conflict is a sandbox that changed under the call, or one
		// Daytona will not pause as it is: one still running is refused.
		sb, serr := m.api.sandbox(ctx, m.id)
		switch {
		case serr != nil:
			return fmt.Errorf("daytona: pause %s: %w", m.name, errors.Join(err, serr))
		case sb.Status == statusRunning:
			return fmt.Errorf("daytona: pause %s: %w", m.name, err)
		}
	}
	sb, err = waitFor(ctx, m.api, m.id, m.poll, statusPaused, statusStopped)
	if err != nil {
		return err
	}
	if sb.Status != statusPaused {
		return fmt.Errorf("daytona: %s is %s, not paused: %w", m.name, sb.Status, machine.ErrNotRunning)
	}
	return nil
}

func (m *guestMachine) Done() <-chan struct{} { return m.watched() }

func (m *guestMachine) Err() error {
	<-m.watched()
	return m.err
}

// Dial is unsupported: Daytona reaches a sandbox's port only at its preview
// URL (Service).
func (m *guestMachine) Dial(context.Context, uint32) (net.Conn, error) {
	return nil, fmt.Errorf("daytona: a guest port: %w", machine.ErrUnsupported)
}
