package machine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Guest is what a caller does inside a running guest: run processes, copy
// files in and out, ask about it, and shut it down in order. Every Machine
// is one. A driver implements it however its hypervisor allows: vz, hcs,
// docker, and fake through the disco-vm agent in the guest (guest.Client over
// the driver's private channel), boxd through its own API, with nothing of
// disco-vm's in the guest.
//
// A caller copies with the functions CopyTo and CopyFrom, not the methods:
// a driver that reports Capabilities.Copy meets the copy contract below with
// its methods, and for any other the core copies over Exec (ADR
// 26-12-10-283).
type Guest interface {
	// Exec starts a process. ctx bounds starting it; the process lives until
	// it exits or the Process is closed.
	Exec(ctx context.Context, req ExecRequest) (Process, error)
	// CopyTo extracts a tar stream into the guest directory dir, creating
	// it, keeping the stream's modes and links. What it unpacks is owned by
	// the guest's administrator (root, SYSTEM). A directory already there
	// keeps its mode, even if the copy is cut short. No size a workspace
	// would reach is refused. A driver reports Capabilities.Copy only if its
	// CopyTo and CopyFrom meet all of this, through its agent or its
	// provider's API; one that does not returns ErrUnsupported from both and
	// does nothing else, and a caller's copies run over Exec.
	CopyTo(ctx context.Context, dir string, tarStream io.Reader) error
	// CopyFrom returns any guest path as a tar stream rooted at its base
	// name, with no cap a workspace would reach. A path that does not exist
	// is an error here, not an empty stream.
	CopyFrom(ctx context.Context, path string) (io.ReadCloser, error)
	// Info describes the guest.
	Info(ctx context.Context) (GuestInfo, error)
	// Shutdown asks the guest to power off (or reboot) in order. It returns
	// once the guest has accepted; the caller watches the machine stop.
	Shutdown(ctx context.Context, reboot bool) error
}

// ExecRequest starts one process in the guest.
type ExecRequest struct {
	Argv []string `json:"argv"`
	// Env is added to the process's login environment, as KEY=VALUE.
	Env []string `json:"env,omitempty"`
	// Dir is the working directory; empty is the guest's default, / on Linux
	// and macOS.
	Dir string `json:"dir,omitempty"`
	// User runs the process as another account than the guest's
	// administrator (root, SYSTEM). macOS needs it: Homebrew refuses to run
	// as root.
	User string `json:"user,omitempty"`
	// ExactOutput asks that a process whose provider drops any of its
	// output fail Wait at the first loss, with that as its error, and be
	// killed: a caller that waits for output it asked for (CopyOutScript)
	// would otherwise wait forever. Without it, a driver whose provider may
	// drop output lets the process run to its end and reports the loss then
	// (archil). A driver whose exec never drops output meets it by doing
	// nothing.
	ExactOutput bool `json:"exactOutput,omitempty"`
}

// Process is a running Exec.
type Process interface {
	// Write sends bytes to the process's stdin.
	Write(p []byte) (int, error)
	// CloseStdin closes the process's stdin.
	CloseStdin() error
	// Wait copies the process's output until it exits and returns its exit
	// code.
	Wait(stdout, stderr io.Writer) (int, error)
	// Close ends the session, killing the process if it still runs. Its
	// error says whether the process is gone: nil means it was killed, or
	// had already exited, in the guest; an error means it may still be
	// running there. Every Close after the first returns the first's
	// answer. The answer is of the process Exec started; one it started
	// and left in the background is not part of it (ADR 26-12-09-731).
	Close() error
}

// GuestInfo describes a guest.
type GuestInfo struct {
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Hostname string `json:"hostname"`
	// Version is the disco-vm agent's, in a guest that has one.
	Version string `json:"version"`
	// Protocol is the agent's guest.Protocol, in a guest that has one; zero
	// from an agent from before it was reported.
	Protocol int `json:"protocol,omitempty"`
	// Fake is set when the guest is the fake driver's, a directory on the
	// host.
	Fake bool `json:"fake,omitempty"`
}

// Run executes a process to completion: stdin is copied in and closed, output
// copied out, and the exit code returned. Canceling ctx kills the process,
// and Run's error is then ctx's, joined with Close's when the guest did not
// confirm the kill, so the caller learns the process may still be running.
// A read of stdin that fails kills the process rather than closing its
// stdin, so what it read never passes for the whole input, and Run's error
// is then the read's, joined with Close's in the same way.
func Run(ctx context.Context, g Guest, req ExecRequest, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	p, err := g.Exec(ctx, req)
	if err != nil {
		return -1, err
	}
	defer p.Close()
	stop := context.AfterFunc(ctx, func() { _ = p.Close() })
	defer stop()
	var readErr atomic.Pointer[error]
	if stdin != nil {
		go func() {
			// A buffer of CopyChunk lets a reader that fills it (a copy's
			// spool) send that much in one Write, which may be one call to
			// the provider; one that reads less sends what it read.
			if _, err := io.CopyBuffer(p, readsOf{stdin, &readErr}, make([]byte, CopyChunk)); err != nil {
				if rerr := readErr.Load(); rerr != nil {
					_ = p.Close()
					return
				}
			}
			_ = p.CloseStdin()
		}()
	} else {
		_ = p.CloseStdin()
	}
	code, err := p.Wait(stdout, stderr)
	var cause error
	switch {
	case ctx.Err() != nil:
		// Canceled, the process's end is the kill's, whether Wait saw an
		// exit or the session's end.
		cause = ctx.Err()
	case readErr.Load() != nil:
		cause = fmt.Errorf("read the process's stdin: %w", *readErr.Load())
	default:
		return code, err
	}
	// Close answers once: this is the kill the cause asked for.
	if cerr := p.Close(); cerr != nil {
		return -1, fmt.Errorf("%w: %w", cause, cerr)
	}
	return -1, cause
}

// readsOf is a reader that records the first error of its reads other than
// io.EOF, so a failed copy's read is told from its write.
type readsOf struct {
	r   io.Reader
	err *atomic.Pointer[error]
}

func (r readsOf) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err.CompareAndSwap(nil, &err)
	}
	return n, err
}

// UntilReachable runs op again while it fails with ErrUnreachable, backing
// off up to two seconds between tries, until it returns anything else or ctx
// ends. op must be safe to repeat.
func UntilReachable(ctx context.Context, op func() error) error {
	wait := 100 * time.Millisecond
	for {
		err := op()
		if !errors.Is(err, ErrUnreachable) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w (last: %w)", ctx.Err(), err)
		case <-time.After(wait):
		}
		wait = min(2*wait, 2*time.Second)
	}
}

// StepClock sets the guest's wall clock to now, as its administrator, in
// the guest OS's own command: a guest a driver resumed from a pause keeps
// the time it was paused at (Capabilities.Pause), and a driver steps it
// before its Start returns.
func StepClock(ctx context.Context, g Guest, guestOS OS, now time.Time) error {
	now = now.UTC()
	var argv []string
	switch guestOS {
	case Linux:
		argv = []string{"date", "-u", "-s", "@" + strconv.FormatInt(now.Unix(), 10)}
	case Darwin:
		argv = []string{"date", "-u", now.Format("010215042006.05")}
	case Windows:
		argv = []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			"Set-Date -Date ([DateTimeOffset]::FromUnixTimeSeconds(" + strconv.FormatInt(now.Unix(), 10) + ").LocalDateTime) | Out-Null"}
	default:
		return fmt.Errorf("step the clock of a %s guest: %w", guestOS, ErrUnsupported)
	}
	var out strings.Builder
	code, err := Run(ctx, g, ExecRequest{Argv: argv}, nil, &out, &out)
	if err != nil {
		return fmt.Errorf("step the guest's clock: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("step the guest's clock: %s exited %d: %s", argv[0], code, strings.TrimSpace(out.String()))
	}
	return nil
}
