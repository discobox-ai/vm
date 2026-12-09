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
}

func (g stubGuest) Exec(context.Context, machine.ExecRequest) (machine.Process, error) {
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
