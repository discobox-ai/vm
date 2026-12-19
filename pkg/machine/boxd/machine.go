package boxd

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
)

// pollEvery is how often a running machine's state is read. boxd has no event
// stream for it, and Done only has to notice a stop, not race it.
var pollEvery = 2 * time.Second

// killLimit bounds Kill on its own, since its callers pass a context with no
// deadline: past it, Kill gives the machine up rather than hang its caller on
// an API that does not answer. Tests shorten it; the driver reports
// defaultKillLimit.
var killLimit = defaultKillLimit

// defaultKillLimit is killLimit outside tests.
const defaultKillLimit = 5 * time.Minute

// killMargin is how much longer than Kill's own bound, defaultKillLimit, the
// engine waits for it (Capabilities.KillLimit).
const killMargin = time.Minute

// vm is a running boxd machine. Nothing ties it to this process, and any
// number of processes may hold one for the same machine (Attach). Its guest
// operations are boxd's Exec (guest.go). It watches the machine only once
// something waits for it to stop, so one held only to run a command polls
// nothing.
type vm struct {
	api      boxdapi.BoxdApiClient
	ref      vmRef
	done     chan struct{}
	err      error
	once     sync.Once
	watching sync.Once
	ctx      context.Context
	stop     context.CancelFunc

	// poll and killLimit are read once, when the machine is booted.
	poll, killLimit time.Duration

	// killed is set by Kill: a stop it asked for is not an error.
	killed atomic.Bool
}

func newVM(api boxdapi.BoxdApiClient, ref vmRef) *vm {
	ctx, stop := context.WithCancel(context.Background())
	return &vm{api: api, ref: ref, done: make(chan struct{}), ctx: ctx, stop: stop, poll: pollEvery, killLimit: killLimit}
}

// watched starts the watcher, once, and returns the channel it closes.
func (m *vm) watched() <-chan struct{} {
	m.watching.Do(func() { go m.watch(m.ctx) })
	return m.done
}

func (m *vm) watch(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(m.poll):
		}
		call, cancel := context.WithTimeout(ctx, 30*time.Second)
		info, err := m.api.GetVm(call, &boxdapi.GetVmRequest{VmId: m.ref.ID})
		cancel()
		switch {
		case isNotFound(err):
			m.finish(fmt.Errorf("boxd: machine %s was destroyed", m.ref.Name))
			return
		case err != nil:
			// The API being unreachable says nothing about the guest.
			continue
		}
		switch info.GetStatus() {
		case "stopped":
			m.finish(nil)
			return
		case "failed", "destroying":
			m.finish(fmt.Errorf("boxd: machine %s is %s", m.ref.Name, info.GetStatus()))
			return
		}
	}
}

func (m *vm) finish(err error) {
	m.once.Do(func() {
		if !m.killed.Load() {
			m.err = err
		}
		m.stop()
		close(m.done)
	})
}

// abandon finishes the machine without knowing that it stopped, with an error
// that says so, whether or not it was killed.
func (m *vm) abandon(err error) {
	m.once.Do(func() {
		m.err = err
		m.stop()
		close(m.done)
	})
}

// Kill stops the machine through the API, retrying until boxd takes the
// request, and waits for the watcher to see it stopped. A caller's context
// ending returns its error and leaves the machine be. killLimit ending means
// boxd cannot be reached or will not stop it: Kill gives the machine up, so
// Done closes and Err says it may still be running. The instance still names
// the machine, so removing the instance destroys it later.
func (m *vm) Kill(ctx context.Context) error {
	limit, cancel := context.WithTimeout(context.Background(), m.killLimit)
	defer cancel()
	m.watched()
	m.killed.Store(true)

	var last error
	for stopped := false; !stopped; {
		select {
		case <-m.done:
			return nil
		default:
		}
		call, cancelCall := context.WithTimeout(ctx, 30*time.Second)
		_, err := m.api.StopVm(call, &boxdapi.StopVmRequest{VmId: m.ref.ID})
		cancelCall()
		if stopped = err == nil || isNotFound(err); !stopped {
			last = err
			select {
			case <-m.done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			case <-limit.Done():
				return m.giveUp(fmt.Errorf("boxd could not be asked to stop it: %w", last))
			case <-time.After(2 * time.Second):
			}
		}
	}
	select {
	case <-m.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-limit.Done():
		return m.giveUp(fmt.Errorf("it was not seen stopped within %s", m.killLimit))
	}
}

func (m *vm) giveUp(why error) error {
	err := fmt.Errorf("boxd: kill %s: %w; it may still be running, and removing the instance destroys it", m.ref.Name, why)
	m.abandon(err)
	return err
}

// pauseEvery is how often Pause reads the machine's state while boxd
// suspends it.
var pauseEvery = time.Second

// pauseLimit bounds Pause's wait for boxd to report the machine suspended,
// since its callers may pass a context with no deadline (disco-vm pause), as
// killLimit bounds Kill.
var pauseLimit = 5 * time.Minute

// Pause suspends the machine (SuspendVm), its memory kept, and returns once
// boxd says it is suspended. One boxd already holds paused is left so; one
// not running is machine.ErrNotRunning. A suspend boxd refuses leaves the
// machine as boxd has it, running; one boxd takes and does not finish within
// pauseLimit is an error, the machine as boxd has it.
func (m *vm) Pause(ctx context.Context) error {
	status, err := m.status(ctx)
	if err != nil {
		return err
	}
	switch {
	case heldPaused(status):
		return nil
	case status != "running" && status != "starting":
		return fmt.Errorf("boxd: machine %s is %s: %w", m.ref.Name, status, machine.ErrNotRunning)
	}
	ctx, cancel := context.WithTimeout(ctx, pauseLimit)
	defer cancel()
	if _, err := m.api.SuspendVm(ctx, &boxdapi.SuspendVmRequest{VmId: m.ref.ID}); err != nil {
		return fmt.Errorf("boxd: suspend %s: %w", m.ref.Name, err)
	}
	for {
		status, err := m.status(ctx)
		switch {
		case err != nil:
			return err
		case heldPaused(status):
			return nil
		case status == "stopped" || status == "failed" || status == "destroying":
			return fmt.Errorf("boxd: machine %s is %s, not suspended: %w", m.ref.Name, status, machine.ErrNotRunning)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("boxd: machine %s is %q, waiting for it to suspend: %w", m.ref.Name, status, ctx.Err())
		case <-time.After(pauseEvery):
		}
	}
}

// status is the machine's status, as boxd has it now.
func (m *vm) status(ctx context.Context) (string, error) {
	call, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	info, err := m.api.GetVm(call, &boxdapi.GetVmRequest{VmId: m.ref.ID})
	switch {
	case isNotFound(err):
		return "", fmt.Errorf("boxd: machine %s is gone: %w", m.ref.Name, machine.ErrNotRunning)
	case err != nil:
		return "", fmt.Errorf("boxd: machine %s: %w", m.ref.Name, err)
	}
	return info.GetStatus(), nil
}

func (m *vm) Done() <-chan struct{} { return m.watched() }

// Dial is unsupported: boxd has no socket from the host into a guest, only
// its Exec stream and its service's URL (ADR 0001).
func (m *vm) Dial(context.Context, uint32) (net.Conn, error) {
	return nil, fmt.Errorf("boxd: a guest port: %w", machine.ErrUnsupported)
}

func (m *vm) Err() error {
	<-m.watched()
	return m.err
}
