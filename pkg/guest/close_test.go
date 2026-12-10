package guest

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// sleeper is a process that runs until it is killed.
func sleeper() []string {
	if runtime.GOOS == "windows" {
		return []string{"ping", "-n", "3600", "127.0.0.1"}
	}
	return []string{"sleep", "3600"}
}

// fakeAgent serves one exec on a listener of its own and hands its
// connection, upgraded, to session. It says it answers FrameKill unless
// legacy, as an agent from before FrameKill.
func fakeAgent(t *testing.T, legacy bool, session func(conn net.Conn, in *bufio.Reader)) *Client {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		in := bufio.NewReader(conn)
		req, err := http.ReadRequest(in)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		upgraded := upgradedExec
		if legacy {
			upgraded = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + UpgradeExec + "\r\n\r\n"
		}
		_, _ = io.WriteString(conn, upgraded)
		session(conn, in)
	}()
	return NewClient(func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", l.Addr().String())
	})
}

// shortKillWait makes Close give up on an unanswered kill sooner.
func shortKillWait(t *testing.T) {
	t.Helper()
	was := killWait
	killWait = 300 * time.Millisecond
	t.Cleanup(func() { killWait = was })
}

// An agent that takes the exec and then never kills the process or answers
// stands for a kill that does not reach the guest: Close must not report it
// as done.
func TestExecCloseFailsWhenTheKillIsNotConfirmed(t *testing.T) {
	shortKillWait(t)
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	client := fakeAgent(t, false, func(net.Conn, *bufio.Reader) {
		<-hold // the process keeps running: no kill, no exit frame
	})
	p, err := client.Exec(context.Background(), machine.ExecRequest{Argv: []string{"sleep", "infinity"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err == nil {
		t.Fatal("Close = nil for a process the guest never confirmed killed, want an error (it may still be running)")
	}
}

// A guest that answers the kill with an error makes Close that error, and
// every Close after it too.
func TestExecCloseReturnsTheGuestsKillError(t *testing.T) {
	client := fakeAgent(t, false, func(conn net.Conn, in *bufio.Reader) {
		for {
			typ, _, err := ReadFrame(in)
			if err != nil {
				return
			}
			if typ == FrameKill {
				_ = WriteFrame(conn, FrameKilled, []byte("kill process 7: operation not permitted"))
			}
		}
	})
	p, err := client.Exec(context.Background(), machine.ExecRequest{Argv: []string{"anything"}})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := p.Close(); err == nil || !strings.Contains(err.Error(), "operation not permitted") {
			t.Fatalf("Close = %v, want the guest's kill error", err)
		}
	}
}

// A stream that broke before the process's end cannot carry a kill: Close
// says so at once, not after waiting for an answer that cannot come.
func TestExecCloseOfABrokenStreamFails(t *testing.T) {
	client := fakeAgent(t, false, func(net.Conn, *bufio.Reader) {})
	p, err := client.Exec(context.Background(), machine.ExecRequest{Argv: []string{"anything"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Wait(io.Discard, io.Discard); err == nil {
		t.Fatal("Wait of a cut stream succeeded")
	}
	start := time.Now()
	if err := p.Close(); err == nil || !strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("Close = %v, want one that says the process may still be running", err)
	}
	if took := time.Since(start); took > killWait/2 {
		t.Fatalf("Close took %s, as if it waited for an answer", took)
	}
}

// closeKills checks that Close of a running process returns nil and ends it,
// with a Wait running or none, and that a Close of one that exited returns
// nil, every time.
func closeKills(t *testing.T, client *Client) {
	t.Helper()
	ctx := context.Background()
	t.Run("waited", func(t *testing.T) {
		p, err := client.Exec(ctx, machine.ExecRequest{Argv: sleeper()})
		if err != nil {
			t.Fatal(err)
		}
		waited := make(chan error, 1)
		go func() { _, err := p.Wait(io.Discard, io.Discard); waited <- err }()
		if err := p.Close(); err != nil {
			t.Fatalf("Close of a running process: %v", err)
		}
		select {
		case <-waited:
		case <-time.After(30 * time.Second):
			t.Fatal("Wait did not return once the process was killed")
		}
		if err := p.Close(); err != nil {
			t.Fatalf("a second Close: %v", err)
		}
	})
	t.Run("not-waited", func(t *testing.T) {
		p, err := client.Exec(ctx, machine.ExecRequest{Argv: sleeper()})
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Close(); err != nil {
			t.Fatalf("Close of a running process nothing waits on: %v", err)
		}
	})
	t.Run("exited", func(t *testing.T) {
		p, err := client.Exec(ctx, machine.ExecRequest{Argv: shell("exit 0")})
		if err != nil {
			t.Fatal(err)
		}
		_ = p.CloseStdin()
		if code, err := p.Wait(io.Discard, io.Discard); err != nil || code != 0 {
			t.Fatalf("Wait = %d, %v", code, err)
		}
		for range 2 {
			if err := p.Close(); err != nil {
				t.Fatalf("Close of an exited process: %v", err)
			}
		}
	})
}

func TestExecCloseKillsTheProcess(t *testing.T) {
	agent, _ := startAgent(t)
	closeKills(t, agent)
}

// The same holds through a shim's relay, whose answer is its machine's
// Close.
func TestExecCloseKillsTheProcessThroughTheRelay(t *testing.T) {
	agent, _ := startAgent(t)
	server := httptest.NewServer(Relay(agent, machine.Capabilities{Copy: true}))
	t.Cleanup(server.Close)
	closeKills(t, NewClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}))
}

// killFails is a guest whose every process runs until it is closed, and
// whose Close says the kill failed.
type killFails struct {
	machine.Guest
	err error
}

func (g killFails) Exec(context.Context, machine.ExecRequest) (machine.Process, error) {
	return &killFailsProcess{err: g.err, closed: make(chan struct{})}, nil
}

type killFailsProcess struct {
	err    error
	closed chan struct{}
	once   sync.Once
}

func (p *killFailsProcess) Write(b []byte) (int, error) { return len(b), nil }
func (p *killFailsProcess) CloseStdin() error           { return nil }
func (p *killFailsProcess) Close() error {
	p.once.Do(func() { close(p.closed) })
	return p.err
}
func (p *killFailsProcess) Wait(io.Writer, io.Writer) (int, error) {
	<-p.closed
	return -1, errors.New("the stream was canceled")
}

// A machine whose Close fails makes a relayed Close fail with its error,
// though the machine's Wait ended too.
func TestExecCloseCarriesTheRelayedKillError(t *testing.T) {
	server := httptest.NewServer(Relay(killFails{err: errors.New("boxd: kill: the guest did not answer")}, machine.Capabilities{Copy: true}))
	t.Cleanup(server.Close)
	client := NewClient(func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	})
	for _, waited := range []bool{false, true} {
		p, err := client.Exec(context.Background(), machine.ExecRequest{Argv: []string{"anything"}})
		if err != nil {
			t.Fatal(err)
		}
		if waited {
			go func() { _, _ = p.Wait(io.Discard, io.Discard) }()
		}
		if err := p.Close(); err == nil || !strings.Contains(err.Error(), "the guest did not answer") {
			t.Fatalf("Close through the relay (waited: %v) = %v, want the machine's kill error", waited, err)
		}
	}
}

// An agent from before FrameKill sets no KillHeader: Close says at once that
// the kill is not confirmed, rather than wait for an answer it cannot give,
// and a process that already exited is still nil.
func TestExecCloseOfAnAgentFromBeforeKillsAnswersAtOnce(t *testing.T) {
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	client := fakeAgent(t, true, func(net.Conn, *bufio.Reader) { <-hold })
	p, err := client.Exec(context.Background(), machine.ExecRequest{Argv: []string{"anything"}})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := p.Close(); err == nil || !strings.Contains(err.Error(), "cannot confirm a kill") {
		t.Fatalf("Close through an agent from before kills = %v, want one that says it cannot confirm it", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("Close took %s, as if it waited for an answer", took)
	}

	client = fakeAgent(t, true, func(conn net.Conn, _ *bufio.Reader) {
		_ = WriteFrame(conn, FrameExit, exitPayload(0))
		<-hold
	})
	p, err = client.Exec(context.Background(), machine.ExecRequest{Argv: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Wait(io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close of an exited process through an agent from before kills: %v", err)
	}
}

// A guest that stopped reading the session (its process does not read its
// stdin, and the client is still sending it) holds up a Write for good. The
// kill waits behind it, and Close still returns within killWait, saying the
// process may still run.
func TestExecCloseReturnsWhileAWriteIsHeldUp(t *testing.T) {
	shortKillWait(t)
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	client := fakeAgent(t, false, func(net.Conn, *bufio.Reader) { <-hold }) // reads nothing
	p, err := client.Exec(context.Background(), machine.ExecRequest{Argv: []string{"sleep", "infinity"}})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		chunk := make([]byte, 64<<10)
		for {
			if _, err := p.Write(chunk); err != nil {
				return
			}
		}
	}()
	time.Sleep(200 * time.Millisecond) // the socket's buffers fill
	closed := make(chan error, 1)
	go func() { closed <- p.Close() }()
	select {
	case err := <-closed:
		if err == nil || !strings.Contains(err.Error(), "may still be running") {
			t.Fatalf("Close = %v, want one that says the process may still be running", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return while a Write was held up")
	}
}

// A guest that sent the process's exit and hung up before anything read it
// fails the kill's send (EPIPE on a Unix socket or vsock): Close reads what
// came and is nil, the process gone, rather than say it may still run. The
// hang-up is a connection whose writes fail once the exec is up, not a
// reset, after which Windows drops what was not read yet.
func TestExecCloseAfterTheGuestHungUpReadsItsExit(t *testing.T) {
	var hungUp atomic.Bool
	agent := fakeAgent(t, false, func(conn net.Conn, _ *bufio.Reader) {
		_ = WriteFrame(conn, FrameExit, exitPayload(0))
		hungUp.Store(true)
		time.Sleep(5 * time.Second)
	})
	client := NewClient(func(ctx context.Context) (net.Conn, error) {
		conn, err := agent.dial(ctx)
		if err != nil {
			return nil, err
		}
		return &hungUpConn{Conn: conn, hungUp: &hungUp}, nil
	})
	p, err := client.Exec(context.Background(), machine.ExecRequest{Argv: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	for !hungUp.Load() {
		time.Sleep(10 * time.Millisecond)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close of a process whose exit came before the guest hung up = %v, want nil", err)
	}
}

// hungUpConn is a connection whose peer has hung up once hungUp is set:
// what it sent can still be read, and every write fails.
type hungUpConn struct {
	net.Conn
	hungUp *atomic.Bool
}

func (c *hungUpConn) Write(b []byte) (int, error) {
	if c.hungUp.Load() {
		return 0, syscall.EPIPE
	}
	return c.Conn.Write(b)
}

// TestKillSessionAnswersFromItsReaping covers what Windows makes of a kill
// of a reaped process, an error that is not os.ErrProcessDone, on every OS.
func TestKillSessionAnswersFromItsReaping(t *testing.T) {
	refused := errors.New("kill process 7: invalid argument")
	reaped := func() chan struct{} { c := make(chan struct{}); close(c); return c }

	t.Run("reaped before the kill", func(t *testing.T) {
		if err := killSession(func() error { t.Error("a reaped process was killed"); return refused }, reaped()); err != nil {
			t.Errorf("killSession = %v, want nil", err)
		}
	})
	t.Run("reaped as the kill fails", func(t *testing.T) {
		exited := make(chan struct{})
		if err := killSession(func() error { close(exited); return refused }, exited); err != nil {
			t.Errorf("killSession = %v, want nil", err)
		}
	})
	t.Run("reaped a moment after the kill fails", func(t *testing.T) {
		exited := make(chan struct{})
		kill := func() error {
			time.AfterFunc(killReap/10, func() { close(exited) })
			return refused
		}
		if err := killSession(kill, exited); err != nil {
			t.Errorf("killSession = %v, want nil", err)
		}
	})
	t.Run("never reaped", func(t *testing.T) {
		if err := killSession(func() error { return refused }, make(chan struct{})); !errors.Is(err, refused) {
			t.Errorf("killSession = %v, want %v", err, refused)
		}
	})
}
