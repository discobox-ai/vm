package guest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// Dialer opens a new stream to the agent: a driver's private channel to the
// guest's AgentPort, or the engine's dial into a running instance's shim,
// which relays to its machine (Relay).
type Dialer func(ctx context.Context) (net.Conn, error)

// Client talks to one guest's agent. It is the machine.Guest of every driver
// that reaches its guest through the agent.
type Client struct {
	dial Dialer
	http *http.Client
}

// NewClient returns a client that opens its connections with dial. It keeps
// none between calls: a connection can be a hypervisor socket, a docker exec,
// or a shim's relay, and a client is handed out (machine.Guest) with nothing
// to release it, so every call dials and closes its own.
func NewClient(dial Dialer) *Client {
	transport := &http.Transport{
		DialContext:       func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
		DisableKeepAlives: true,
	}
	return &Client{dial: dial, http: &http.Client{Transport: transport}}
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body io.Reader) (*http.Response, error) {
	u := "http://guest" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, responseError(resp, fmt.Sprintf("guest: %s %s: %s: %s", method, path, resp.Status, strings.TrimSpace(string(msg))))
	}
	return resp, nil
}

// Health succeeds once the agent answers.
func (c *Client) Health(ctx context.Context) error {
	resp, err := c.do(ctx, http.MethodGet, "/v1/health", nil, nil)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// WaitReady polls Health until it succeeds or ctx ends. A booting guest
// refuses or drops connections until its agent starts, so every failure before
// then is expected and only the last one is reported.
func (c *Client) WaitReady(ctx context.Context, stopped <-chan struct{}) error {
	var last error
	for {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		last = c.Health(attempt)
		cancel()
		if last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("guest agent did not answer: %w (last: %w)", ctx.Err(), last)
		case <-stopped:
			return errors.New("guest stopped before its agent answered")
		case <-time.After(250 * time.Millisecond):
		}
	}
}

var _ machine.Guest = (*Client)(nil)

// CheckProtocol refuses a guest whose agent speaks another version of the
// protocol than this host (Protocol), naming both.
func CheckProtocol(ctx context.Context, g machine.Guest) error {
	info, err := g.Info(ctx)
	if err != nil {
		return err
	}
	if info.Protocol != Protocol {
		return fmt.Errorf("guest: the agent (disco-vm %s) speaks protocol %d, and this host speaks %d; boot it with an agent built from the same disco-vm", info.Version, info.Protocol, Protocol)
	}
	return nil
}

// Info describes the guest.
func (c *Client) Info(ctx context.Context) (machine.GuestInfo, error) {
	resp, err := c.do(ctx, http.MethodGet, "/v1/info", nil, nil)
	if err != nil {
		return machine.GuestInfo{}, err
	}
	defer resp.Body.Close()
	var info machine.GuestInfo
	return info, json.NewDecoder(resp.Body).Decode(&info)
}

// Shutdown asks the guest to power off (or reboot) in order. It returns once
// the guest has accepted; the caller watches the machine stop.
func (c *Client) Shutdown(ctx context.Context, reboot bool) error {
	query := url.Values{}
	if reboot {
		query.Set("reboot", "1")
	}
	resp, err := c.do(ctx, http.MethodPost, "/v1/shutdown", query, nil)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// CopyTo extracts a tar stream into the guest directory dir.
func (c *Client) CopyTo(ctx context.Context, dir string, tarStream io.Reader) error {
	resp, err := c.do(ctx, http.MethodPut, "/v1/files", url.Values{"path": {dir}}, tarStream)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// CopyFrom returns the guest path as a tar stream rooted at its base name.
func (c *Client) CopyFrom(ctx context.Context, path string) (io.ReadCloser, error) {
	resp, err := c.do(ctx, http.MethodGet, "/v1/files", url.Values{"path": {path}}, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// process is a running exec. One reader at a time reads its frames: Wait,
// or the drain a Close starts while nothing waits; what they read settles
// the process (settle) for Close.
type process struct {
	conn net.Conn
	in   *bufio.Reader
	mu   sync.Mutex // sending
	// kills is the guest answering FrameKill (KillHeader).
	kills bool

	readMu sync.Mutex

	stateMu sync.Mutex
	// ended is the session's last frame read: exit set by FrameExit, or
	// waitErr by FrameError. broken is the stream failing before it.
	ended   bool
	exit    int
	waitErr error
	broken  error
	// answered is a FrameKilled read, and killErr its error.
	answered bool
	killErr  error
	// settled is closed once Close has its answer: a FrameKilled, the
	// session's last frame, or the stream broken.
	settled    chan struct{}
	settleOnce sync.Once

	closeOnce sync.Once
	closeErr  error
}

// killWait bounds how long Close waits for the guest to answer its kill. It
// is longer than a driver's own kill call (archil's and daytona's are 30
// seconds), so a shim's relayed answer comes inside it.
var killWait = 45 * time.Second

// Exec starts a process. The connection is the process: closing it kills the
// process in the guest.
func (c *Client) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://guest/v1/exec", bytes.NewReader(body))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	httpReq.Header.Set("Connection", "Upgrade")
	httpReq.Header.Set("Upgrade", UpgradeExec)
	httpReq.Header.Set("Content-Type", "application/json")
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if err := httpReq.Write(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	in := bufio.NewReader(conn)
	resp, err := http.ReadResponse(in, httpReq) //nolint:bodyclose // on 101 the body is the upgraded conn, which Process owns; otherwise conn is closed
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = conn.Close()
		return nil, responseError(resp, fmt.Sprintf("guest: exec: %s: %s", resp.Status, strings.TrimSpace(string(msg))))
	}
	_ = conn.SetDeadline(time.Time{})
	return &process{conn: conn, in: in, kills: resp.Header.Get(KillHeader) == "1", settled: make(chan struct{})}, nil
}

func (p *process) send(typ byte, payload []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return WriteFrame(p.conn, typ, payload)
}

// Write sends bytes to the process's stdin.
func (p *process) Write(b []byte) (int, error) {
	written := 0
	for written < len(b) {
		n := min(len(b)-written, maxFrame)
		if err := p.send(FrameStdin, b[written:written+n]); err != nil {
			return written, err
		}
		written += n
	}
	return written, nil
}

// CloseStdin closes the process's stdin.
func (p *process) CloseStdin() error { return p.send(FrameStdinEOF, nil) }

// Wait copies the process's output until it exits and returns its exit code.
func (p *process) Wait(stdout, stderr io.Writer) (int, error) {
	p.readMu.Lock()
	defer p.readMu.Unlock()
	return p.read(stdout, stderr, false)
}

// read reads frames until the session's last, or, with untilAnswer, until
// Close has its answer, and returns how the process ended. It is called with
// readMu held.
func (p *process) read(stdout, stderr io.Writer, untilAnswer bool) (int, error) {
	for {
		p.stateMu.Lock()
		ended, exit, waitErr, broken, answered := p.ended, p.exit, p.waitErr, p.broken, p.answered
		p.stateMu.Unlock()
		switch {
		case ended:
			return exit, waitErr
		case broken != nil:
			return -1, broken
		case untilAnswer && answered:
			return -1, nil
		}
		typ, payload, err := ReadFrame(p.in)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				err = fmt.Errorf("guest: exec stream: %w", err)
			} else {
				// The agent always ends with an exit code or an error; a
				// stream cut before either is the guest, or the way to it,
				// going away: a restart or a shutdown under the process,
				// most often.
				err = fmt.Errorf("guest: the guest went away before the process exited (did it restart or shut down?): %w", err)
			}
			p.settle(func() { p.broken = err })
			continue
		}
		switch typ {
		case FrameStdout:
			if stdout != nil {
				_, _ = stdout.Write(payload)
			}
		case FrameStderr:
			if stderr != nil {
				_, _ = stderr.Write(payload)
			}
		case FrameKilled:
			p.settle(func() {
				if !p.answered {
					p.answered = true
					if len(payload) > 0 {
						p.killErr = frameError(payload)
					}
				}
			})
		case FrameExit:
			if len(payload) != 4 {
				p.settle(func() { p.broken = errors.New("guest: malformed exit frame") })
				continue
			}
			code := int(int32(uint32(payload[0])<<24 | uint32(payload[1])<<16 | uint32(payload[2])<<8 | uint32(payload[3])))
			p.settle(func() { p.ended, p.exit = true, code })
		case FrameError:
			p.settle(func() { p.ended, p.exit, p.waitErr = true, -1, frameError(payload) })
		default:
			p.settle(func() { p.broken = fmt.Errorf("guest: unexpected frame type %d", typ) })
		}
	}
}

// settle changes the process's state with change, and tells a Close that
// waits.
func (p *process) settle(change func()) {
	p.stateMu.Lock()
	change()
	p.stateMu.Unlock()
	p.settleOnce.Do(func() { close(p.settled) })
}

// Close ends the session, killing the process if it still runs, and says
// whether it is gone (machine.Process.Close): it asks the guest to kill it
// (FrameKill) and waits, killWait at most, for the answer.
func (p *process) Close() error {
	p.closeOnce.Do(func() {
		p.closeErr = p.kill()
		_ = p.conn.Close()
	})
	return p.closeErr
}

func (p *process) kill() error {
	select {
	case <-p.settled:
		return p.verdict()
	default:
	}
	if !p.kills {
		return errors.New("guest: the agent cannot confirm a kill (it is from before disco-vm asked for one): it ends the process when the session closes, but the process may still be running")
	}
	limit := time.NewTimer(killWait)
	defer limit.Stop()
	// The kill waits its turn behind a Write, which a guest that stopped
	// reading stdin holds up for good: killWait bounds that too, and the
	// connection closing then ends the Write.
	sent := make(chan error, 1)
	go func() { sent <- p.send(FrameKill, nil) }()
	var sendErr error
	select {
	case sendErr = <-sent:
		// A send that fails is most often a guest that hung up after its
		// last frame, which may be read yet: the frames decide.
	case <-p.settled:
		return p.verdict()
	case <-limit.C:
		return fmt.Errorf("guest: the guest took no kill within %s (is it reading the process's stdin?); the process may still be running", killWait)
	}
	// Nothing may be reading the frames the answer comes in: if Wait is,
	// this waits for it to end and reads only what is left.
	go func() {
		p.readMu.Lock()
		defer p.readMu.Unlock()
		_, _ = p.read(nil, nil, true)
	}()
	select {
	case <-p.settled:
		err := p.verdict()
		if err != nil && sendErr != nil {
			return fmt.Errorf("guest: kill: %w; the process may still be running", sendErr)
		}
		return err
	case <-limit.C:
		return fmt.Errorf("guest: the guest did not answer the kill within %s; the process may still be running", killWait)
	}
}

// verdict is Close's answer once the process is settled: a FrameKilled's,
// nil for a session that ended, or an error for a stream that broke first.
func (p *process) verdict() error {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	switch {
	case p.answered:
		return p.killErr
	case p.ended:
		return nil
	}
	return fmt.Errorf("guest: kill: %w; the process may still be running", p.broken)
}
