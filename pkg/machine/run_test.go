package machine_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// stubGuest execs one stubProcess; nothing else of a Guest is used.
type stubGuest struct {
	machine.Guest
	p *stubProcess
	// exec, when set, is the process Exec starts in place of p.
	exec machine.Process
}

func (g stubGuest) Exec(context.Context, machine.ExecRequest) (machine.Process, error) {
	if g.exec != nil {
		return g.exec, nil
	}
	return g.p, nil
}

// stubProcess runs until its Close, which answers killErr, once.
type stubProcess struct {
	killErr error
	exited  bool
	killed  chan struct{}
	once    sync.Once
}

func (p *stubProcess) Write(b []byte) (int, error) { return len(b), nil }
func (p *stubProcess) CloseStdin() error           { return nil }

// Wait ends with the session, or, exited, with the kill's exit code.
func (p *stubProcess) Wait(io.Writer, io.Writer) (int, error) {
	<-p.killed
	if p.exited {
		return -1, nil
	}
	return -1, errors.New("session ended")
}

func (p *stubProcess) Close() error {
	p.once.Do(func() { close(p.killed) })
	return p.killErr
}

func TestRunCanceledSaysWhenTheKillIsNotConfirmed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		exited  bool
		killErr error
	}{
		{"confirmed", false, nil},
		{"confirmed, its exit read", true, nil},
		{"not confirmed", false, errors.New("the process may still be running")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &stubProcess{exited: tc.exited, killErr: tc.killErr, killed: make(chan struct{})}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			_, err := machine.Run(ctx, stubGuest{p: p}, machine.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Run = %v, want context.Canceled", err)
			}
			if tc.killErr == nil {
				if err != context.Canceled { //nolint:errorlint // exactly ctx's error, nothing joined
					t.Errorf("Run = %v, want ctx's error alone", err)
				}
				return
			}
			if !errors.Is(err, tc.killErr) || !strings.Contains(err.Error(), "may still be running") {
				t.Errorf("Run = %v, want it to carry Close's %v", err, tc.killErr)
			}
		})
	}
}

// stdinProcess records what its stdin was given and runs until its Close.
type stdinProcess struct {
	stubProcess
	mu       sync.Mutex
	got      []byte
	stdinEOF bool
}

func (p *stdinProcess) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.got = append(p.got, b...)
	return len(b), nil
}

func (p *stdinProcess) CloseStdin() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stdinEOF = true
	return nil
}

// failingReader gives its data, then fails.
type failingReader struct {
	data []byte
	err  error
}

func (r *failingReader) Read(b []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(b, r.data)
	r.data = r.data[n:]
	return n, nil
}

// A read of stdin that fails kills the process instead of closing its
// stdin (ADR 26-12-10-283 §6): what was read never passes for a whole input,
// and Run's error is the read's, with the kill's when it is not confirmed.
func TestRunAFailedStdinReadKillsTheProcess(t *testing.T) {
	readErr := errors.New("the spool's disk failed")
	for _, tc := range []struct {
		name    string
		killErr error
	}{
		{"kill confirmed", nil},
		{"kill not confirmed", errors.New("the process may still be running")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &stdinProcess{}
			p.exited, p.killErr, p.killed = true, tc.killErr, make(chan struct{})
			_, err := machine.Run(t.Context(), stubGuest{p: &p.stubProcess, exec: p}, machine.ExecRequest{Argv: []string{"tar"}},
				&failingReader{data: []byte("half a tar"), err: readErr}, io.Discard, io.Discard)
			if !errors.Is(err, readErr) {
				t.Fatalf("Run = %v, want the read's error", err)
			}
			if tc.killErr != nil && !errors.Is(err, tc.killErr) {
				t.Fatalf("Run = %v, want the kill's error too", err)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.stdinEOF {
				t.Fatal("stdin was closed after a failed read, as though the input were whole")
			}
			if string(p.got) != "half a tar" {
				t.Fatalf("the process was given %q", p.got)
			}
		})
	}
}
