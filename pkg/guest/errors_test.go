package guest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// Old servers omit the code, and future servers may send a code this client
// does not know. Neither case should lose the message or invent a sentinel.
func TestErrorCodeCompatibility(t *testing.T) {
	for _, code := range []string{"", "future-error", "stale"} {
		t.Run(code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(errorCodeHeader, code)
				http.Error(w, "instance kept: unavailable", http.StatusBadGateway)
			}))
			defer server.Close()
			c := NewClient(func(ctx context.Context) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
			})
			for _, call := range []func() error{
				func() error { _, err := c.Info(t.Context()); return err },
				func() error { _, err := c.Exec(t.Context(), machine.ExecRequest{Argv: []string{"true"}}); return err },
			} {
				err := call()
				if err == nil || !strings.Contains(err.Error(), "instance kept: unavailable") {
					t.Fatalf("message lost: %v", err)
				}
				if errors.Is(err, machine.ErrStale) != (code == "stale") {
					t.Fatalf("code %q: %v, unexpected sentinel identity", code, err)
				}
			}
		})
	}
}

// waitFails is a guest whose every process's Wait fails with err.
type waitFails struct {
	machine.Guest
	err error
}

func (g waitFails) Exec(context.Context, machine.ExecRequest) (machine.Process, error) {
	return waitFailsProcess{g.err}, nil
}

type waitFailsProcess struct{ err error }

func (waitFailsProcess) Write(b []byte) (int, error)              { return len(b), nil }
func (waitFailsProcess) CloseStdin() error                        { return nil }
func (waitFailsProcess) Resize(uint16, uint16) error              { return nil }
func (waitFailsProcess) Close() error                             { return nil }
func (p waitFailsProcess) Wait(io.Writer, io.Writer) (int, error) { return -1, p.err }

// A sentinel a process's Wait returns crosses the relay with its message,
// as one an exec's start returns does, so a caller of an archil VM through
// a shim or a served driver can tell its guest's init gone
// (machine.ErrGuestNotRunning) from a command's exit status.
func TestWaitSentinelCrossesTheRelay(t *testing.T) {
	server := httptest.NewServer(Relay(waitFails{err: fmt.Errorf("archil: process p: systemd is not running in the guest: %w", machine.ErrGuestNotRunning)}))
	defer server.Close()
	c := NewClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	})
	_, err := machine.Run(t.Context(), c, machine.ExecRequest{Argv: []string{"true"}}, nil, io.Discard, io.Discard)
	if !errors.Is(err, machine.ErrGuestNotRunning) || err.Error() != "guest: exec: archil: process p: systemd is not running in the guest: "+machine.ErrGuestNotRunning.Error() {
		t.Fatalf("Wait through the relay: %v, want machine.ErrGuestNotRunning with its message", err)
	}
}

// A FrameError from an older server or the agent has no code, and a future
// server's may name one this client does not know: neither loses the
// message or invents a sentinel.
func TestFrameErrorCompatibility(t *testing.T) {
	for _, tc := range []struct {
		payload string
		want    error
	}{
		{"no code", nil},
		{"no code\x00future-error", nil},
		{"no code\x00guest-not-running", machine.ErrGuestNotRunning},
	} {
		err := frameError([]byte(tc.payload))
		if err.Error() != "guest: exec: no code" {
			t.Errorf("%q read as %q", tc.payload, err)
		}
		if tc.want == nil && errors.Unwrap(err) != nil || tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%q: %v, want sentinel %v", tc.payload, errors.Unwrap(err), tc.want)
		}
	}
	if got := string(errorPayload(errors.New("plain"))); got != "plain" {
		t.Errorf("an error with no sentinel's payload is %q, want its message alone", got)
	}
	// A message with NULs of its own (a terminal's echo an archil process
	// held) keeps its code.
	err := frameError(errorPayload(fmt.Errorf("echo\x00disco: %w", machine.ErrGuestNotRunning)))
	if !errors.Is(err, machine.ErrGuestNotRunning) || err.Error() != "guest: exec: echodisco: "+machine.ErrGuestNotRunning.Error() {
		t.Errorf("a message with a NUL crossed as %q, %v", err, errors.Unwrap(err))
	}
}
