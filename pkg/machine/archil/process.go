package archil

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/vm/pkg/machine"
)

// Archil's process API is a WebSocket per process, at a short-lived URL the
// control plane signs (POST /api/sandboxes/{sid}/connections). Only Archil's
// MIT-licensed TypeScript SDK implements it (npm `disk`); this is a port of
// what it does:
//
//   - The client starts a process with a text frame, {"type": "start",
//     "command", "cwd", "env", "terminal", "timeout_seconds"}, and is answered
//     {"type": "started", "process_id"}. The command is one string, run by a
//     shell.
//   - Binary frames from the client are the process's stdin; a text frame
//     {"type": "close_stdin"} ends it.
//   - Binary frames from the server are output: a byte, 1 for stdout and 2
//     for stderr, then the offset of its bytes in the process's output, both
//     streams counted together, as a big-endian uint64, then the bytes.
//   - {"type": "exit", "status", "exit_code", "exit_reason", "cursor"} ends
//     the process.
//   - Kill and resize go over a connection of their own: {"type": "kill",
//     "process_id"} answered {"type": "killed"}, and {"type": "resize",
//     "process_id", "cols", "rows"} answered {"type": "resized"}. An error is
//     {"type": "error", "error", "message"}.

// stdinChunk is the largest stdin frame the SDK sends.
const stdinChunk = 1 << 20

// startRequest starts a process.
type startRequest struct {
	Type    string            `json:"type"`
	Command string            `json:"command"`
	Cwd     string            `json:"cwd,omitempty"`
	Env     map[string]string `json:"env"`
}

// event is a text frame from the server.
type event struct {
	Type       string `json:"type"`
	ProcessID  string `json:"process_id"`
	Status     string `json:"status"`
	ExitCode   *int   `json:"exit_code"`
	ExitReason string `json:"exit_reason"`
	Error      string `json:"error"`
	Message    string `json:"message"`
	// Cursor is the end of the process's output, on exit.
	Cursor uint64 `json:"cursor"`
}

// process is a running Archil process: its stdin, its stdout and stderr, and
// its exit.
type process struct {
	api     *api
	sandbox string
	conn    *websocket.Conn
	id      string

	writeMu    sync.Mutex
	leaseToken string
	streamCtx  context.Context
	stopStream context.CancelFunc

	stdout, stderr *pipeBuffer
	done           chan struct{}
	exit           event
	err            error
	// lost counts the output Archil dropped: it keeps a bounded buffer of
	// a process's output and skips past what a connection did not take in
	// time, which a frame past the cursor, or an exit cursor past it, shows.
	lost   uint64
	exact  bool
	exited atomic.Bool
	// killed is set by Kill, whose process's end says nothing of the guest.
	killed atomic.Bool
	// enters is a process whose command enters systemd's namespaces
	// (enterScript); entered is set once its enteredMarker is read. Until
	// then its output is held: it is enterScript's own, and is either
	// passed on, the marker cut out, or the error of a process that never
	// entered.
	enters, entered bool
	held            []heldOutput
	heldOut         []byte
}

// heldOutput is a frame's bytes of one stream, held until the process
// enters.
type heldOutput struct {
	stream byte
	b      []byte
}

// enterHoldLimit is the most output held before a process enters. Past it,
// what is held is passed on as it is and no marker is looked for: nothing
// but enterScript's own output comes before the marker, and that is short.
const enterHoldLimit = 64 << 10

// Archil refuses, now and then, the handshake of a URL it has just signed
// (vm#345), and loses a connection before its process's exit.
const (
	// dialTries is how many signed URLs one dial of the process API tries.
	dialTries = 4
	// lostTries is how many times an operation that changes nothing by
	// running again (rerunLost) runs while its connection is lost.
	lostTries = 3
	// retryBackoff is the wait after the first failed try, and each later
	// wait is that much longer.
	retryBackoff = 200 * time.Millisecond
)

// errConnectionLost is a process, or its start, whose connection ended before
// Archil answered how it ended: it may have run, in part or whole, or still be
// running. It is machine.ErrUnavailable, so no caller takes it for a command
// that failed.
var errConnectionLost = fmt.Errorf("the connection was lost, so what was asked may or may not have been done: %w", machine.ErrUnavailable)

// lost is err, a failed read or write of a process connection, as
// errConnectionLost. One that failed because ctx ended stays ctx's.
func lost(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}
	return fmt.Errorf("%w: %w", errConnectionLost, err)
}

// backoff waits after try tries have failed, or until ctx ends.
func backoff(ctx context.Context, try int) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(try) * retryBackoff):
		return nil
	}
}

// rerunLost runs op again, up to lostTries times in all, while its connection
// is lost. Only for an op that is safe to run again though an earlier try of
// it ran, or still runs.
func rerunLost(ctx context.Context, op func() error) error {
	for try := 1; ; try++ {
		err := op()
		if try == lostTries || !errors.Is(err, errConnectionLost) || backoff(ctx, try) != nil {
			return err
		}
	}
}

// withoutQuery is err, a failed dial of a signed URL, without the URL's
// query. The query holds the token, which opens the sandbox to anyone who
// has it, and callers log the errors they get. The *url.Error in err is
// built again, because the errors that wrap it already hold its text. Its
// cause stays wrapped. The URL is cut, not parsed, because the error may be
// that it does not parse.
func withoutQuery(err error) error {
	ue, ok := errors.AsType[*url.Error](err)
	if !ok {
		return err
	}
	bare, _, _ := strings.Cut(ue.URL, "?")
	return &url.Error{Op: ue.Op, URL: bare, Err: ue.Err}
}

// refuseRedirects fails a request that is answered with a redirect. The
// http.Client that follows one sends the signed URL, token included, to the
// new address as the Referer, and quotes a Location that does not parse in
// its error. It reads the Location before it calls CheckRedirect, so the
// redirect is refused here, where the client never sees it.
type refuseRedirects struct{ next http.RoundTripper }

func (t refuseRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("refused a redirect (%d): the driver follows none from a signed URL", resp.StatusCode)
	}
	return resp, nil
}

// dialProcess opens the sandbox's process API. A URL whose handshake is
// answered 401 or 404 is signed again and dialed, dialTries times at most:
// the key is not what was refused, since the same key just signed the URL
// (a refused key fails there, as machine.ErrUnauthorized). Nothing has been
// sent on a connection that was never made, so this is safe for any process.
func (a *api) dialProcess(ctx context.Context, sandbox string) (*websocket.Conn, error) {
	for try := 1; ; try++ {
		u, err := a.connection(ctx, sandbox)
		if err != nil {
			return nil, err
		}
		started := time.Now()
		conn, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPClient: &http.Client{Transport: refuseRedirects{a.http.Transport}}})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			conn.SetReadLimit(-1)
			return conn, nil
		}
		err = withoutQuery(err)
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		refused := status == http.StatusUnauthorized || status == http.StatusNotFound
		if !refused && !unavailable(status) {
			return nil, fmt.Errorf("archil: the process API of %s: %w", sandbox, err)
		}
		err = fmt.Errorf("archil: the process API of %s: %w: %w", sandbox, machine.ErrUnavailable, err)
		if !refused || try == dialTries {
			return nil, err
		}
		// A refusal a retry gets past is still one to tell Archil of.
		machine.DebugCall(started, err, "archil dial %s try %d", sandbox, try)
		if cerr := backoff(ctx, try); cerr != nil {
			return nil, fmt.Errorf("%w, after %w", cerr, err)
		}
	}
}

// startProcess starts command in the sandbox, run by its shell, with pipes:
// the driver asks for no terminal. The process outlives ctx, which bounds
// only starting it.
//
// An exact process ends at the first output Archil dropped, with that as its
// error, for a reader that asks for its output a chunk at a time and would
// otherwise wait forever for the bytes; any other reports it once it exits.
//
// A process that enters runs a line of command's (enterScript): its output
// starts after enteredMarker, which is cut out, and one that ends without
// it fails with machine.ErrGuestNotRunning, whatever its exit status.
func (a *api) startProcess(ctx context.Context, sandbox, command, cwd string, env map[string]string, enters, exact bool) (p *process, err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "archil process %s", sandbox) }()
	conn, err := a.dialProcess(ctx, sandbox)
	if err != nil {
		return nil, err
	}
	if env == nil {
		env = map[string]string{}
	}
	var token string
	if enters {
		token = rand.Text()
		command = leaseCommand(command, token)
	}
	req, err := json.Marshal(startRequest{Type: "start", Command: command, Cwd: cwd, Env: env})
	if err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	if err := conn.Write(ctx, websocket.MessageText, req); err != nil {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("archil: start a process: %w", lost(ctx, err))
	}
	for {
		typ, data, err := conn.Read(ctx)
		if err != nil {
			_ = conn.CloseNow()
			return nil, fmt.Errorf("archil: start a process: %w", lost(ctx, err))
		}
		if typ != websocket.MessageText {
			continue
		}
		var ev event
		if err := json.Unmarshal(data, &ev); err != nil {
			_ = conn.CloseNow()
			return nil, fmt.Errorf("archil: start a process: %w", err)
		}
		switch ev.Type {
		case "started":
			p := &process{api: a, sandbox: sandbox, conn: conn, id: ev.ProcessID, stdout: newPipeBuffer(), stderr: newPipeBuffer(), done: make(chan struct{}), exact: exact, enters: enters}
			p.leaseToken = token
			p.streamCtx, p.stopStream = context.WithCancel(context.Background())
			go p.read() //nolint:gosec // G118: the process outlives the ctx that started it, by design
			return p, nil
		case "error":
			_ = conn.CloseNow()
			return nil, fmt.Errorf("archil: start a process: %s: %s", ev.Error, ev.Message)
		}
	}
}

// read copies output until the process exits or the connection ends.
func (p *process) read() {
	defer close(p.done)
	defer p.stopStream()
	defer p.stdout.close()
	defer p.stderr.close()
	// cursor is the end of the output read so far, both streams together,
	// as the SDK's SandboxProcess keeps it.
	var cursor uint64
	for {
		typ, data, err := p.conn.Read(context.Background())
		if err != nil {
			// A process this side killed lost nothing: the kill closed it.
			if !p.killed.Load() {
				err = fmt.Errorf("%w: %w", errConnectionLost, err)
			}
			p.err = fmt.Errorf("archil: process %s: the connection ended before it exited: %w", p.id, err)
			return
		}
		if typ == websocket.MessageBinary {
			if len(data) < 9 || (data[0] != 1 && data[0] != 2) {
				p.err = errors.New("archil: an output frame that is not one")
				_ = p.conn.CloseNow()
				return
			}
			offset := binary.BigEndian.Uint64(data[1:9])
			payload := data[9:]
			// A frame resent from before the cursor is skipped, and its part
			// already read cut off, as the SDK does; a frame past it moves it.
			end := offset + uint64(len(payload))
			if end <= cursor {
				continue
			}
			if offset < cursor {
				payload = payload[cursor-offset:]
			} else if offset > cursor {
				p.lost += offset - cursor
				if p.exact {
					p.err = p.lostError()
					_ = p.conn.CloseNow()
					return
				}
			}
			cursor = end
			p.output(data[0], payload)
			if p.err != nil {
				_ = p.conn.CloseNow()
				return
			}
			continue
		}
		var ev event
		if json.Unmarshal(data, &ev) != nil {
			continue
		}
		switch ev.Type {
		case "exit":
			p.exit = ev
			p.exited.Store(true)
			if ev.Cursor > cursor {
				p.lost += ev.Cursor - cursor
			}
			// One killed, or whose output Archil dropped (the marker with
			// it, maybe), says nothing of the guest.
			if p.enters && !p.entered && ev.ExitCode != nil && !p.killed.Load() && p.lost == 0 {
				p.err = p.notEntered()
			}
			_ = p.conn.Close(websocket.StatusNormalClosure, "")
			return
		case "error":
			p.err = fmt.Errorf("archil: process %s: %s: %s", p.id, ev.Error, ev.Message)
			_ = p.conn.CloseNow()
			return
		}
	}
}

// output passes a frame's bytes of stream (1 stdout, 2 stderr) on, or holds
// them until the process enters (enters).
func (p *process) output(stream byte, b []byte) {
	if !p.enters || p.entered {
		p.pass(stream, b)
		return
	}
	p.held = append(p.held, heldOutput{stream, b})
	if stream == 1 {
		p.heldOut = append(p.heldOut, b...)
	}
	at := bytes.Index(p.heldOut, []byte(enteredMarker))
	if at < 0 && len(p.heldOut) <= enterHoldLimit {
		return
	}
	// The marker's bytes are cut from stdout wherever its frames split it.
	cut, cutEnd := at, at+len(enteredMarker)
	if p.leaseToken != "" {
		pid, ok := processLeasePID(p.heldOut, at)
		if !ok {
			p.err = fmt.Errorf("archil: process %s: missing or invalid lease marker", p.id)
			return
		}
		go p.renewLease(p.streamCtx, pid, p.leaseToken)
		cut = 0
	}
	if at < 0 {
		cut, cutEnd = 0, 0
	}
	p.entered = true
	p.cutHeld(cut, cutEnd, p.pass)
	p.held, p.heldOut = nil, nil
}

// cutHeld calls f with what is held, in the order it came, the bytes
// [cut, cutEnd) of stdout cut out wherever its frames split them.
func (p *process) cutHeld(cut, cutEnd int, f func(stream byte, b []byte)) {
	pos := 0
	for _, h := range p.held {
		if h.stream != 1 {
			f(h.stream, h.b)
			continue
		}
		start := pos
		pos += len(h.b)
		lo := min(max(cut-start, 0), len(h.b))
		hi := min(max(cutEnd-start, 0), len(h.b))
		f(1, h.b[:lo])
		f(1, h.b[hi:])
	}
}

func (p *process) pass(stream byte, b []byte) {
	switch {
	case len(b) == 0:
	case stream == 1:
		p.stdout.write(b)
	default:
		p.stderr.write(b)
	}
}

// notEntered is the error of a process that exited before it entered
// systemd's namespaces, with what it said: the lease wrapper's marker cut
// out, and NULs (a part of enteredMarker, say) dropped.
func (p *process) notEntered() error {
	lease := 0
	if p.leaseToken != "" {
		lease = leaseMarkerEnd(p.heldOut)
	}
	var said []byte
	p.cutHeld(0, lease, func(_ byte, b []byte) { said = append(said, b...) })
	msg := string(bytes.TrimSpace(bytes.ReplaceAll(said, []byte{0}, nil)))
	if msg == "" {
		msg = "it did not enter systemd's namespaces"
	}
	return fmt.Errorf("archil: process %s: %s: %w", p.id, msg, machine.ErrGuestNotRunning)
}

const stdinWriteLimit = 30 * time.Second

// Write sends bytes to the process's stdin.
func (p *process) Write(b []byte) (int, error) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	n := 0
	for len(b) > 0 {
		chunk := b[:min(len(b), stdinChunk)]
		ctx, cancel := context.WithTimeout(p.streamCtx, stdinWriteLimit)
		err := p.conn.Write(ctx, websocket.MessageBinary, chunk)
		cancel()
		if err != nil {
			return n, err
		}
		n += len(chunk)
		b = b[len(chunk):]
	}
	return n, nil
}

// CloseStdin ends the process's stdin.
func (p *process) CloseStdin() error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(p.streamCtx, stdinWriteLimit)
	defer cancel()
	return p.conn.Write(ctx, websocket.MessageText, []byte(`{"type":"close_stdin"}`))
}

// control sends a kill on a connection of its own and waits for the
// answer.
func (p *process) control(ctx context.Context, req map[string]any, want string) error {
	conn, err := p.api.dialProcess(ctx, p.sandbox)
	if err != nil {
		return err
	}
	defer func() { _ = conn.CloseNow() }()
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		return lost(ctx, err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		return lost(ctx, err)
	}
	var ev event
	if err := json.Unmarshal(data, &ev); err != nil {
		return err
	}
	switch ev.Type {
	case want:
		return nil
	case "error":
		return fmt.Errorf("archil: %s: %s: %s", req["type"], ev.Error, ev.Message)
	}
	return fmt.Errorf("archil: %s answered %q", req["type"], ev.Type)
}

// Kill ends the process, and its connection. A process whose connection
// ended without its exit (a gap in an exact process's output, an error) may
// still run in the guest, so only an exit spares it the kill.
func (p *process) Kill() error {
	if p.exited.Load() {
		return nil
	}
	p.killed.Store(true)
	p.stopStream()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := p.control(ctx, map[string]any{"type": "kill", "process_id": p.id}, "killed")
	_ = p.conn.CloseNow()
	p.stdout.abort()
	p.stderr.abort()
	return err
}

// Wait copies the process's output to stdout and stderr until it exits, and
// returns its exit code.
func (p *process) Wait(stdout, stderr io.Writer) (int, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	var wg sync.WaitGroup
	wg.Add(2)
	// A writer that fails is read past, so the process's output never
	// waits on it.
	go func() { defer wg.Done(); _, _ = io.Copy(stdout, p.stdout); _, _ = io.Copy(io.Discard, p.stdout) }()
	go func() { defer wg.Done(); _, _ = io.Copy(stderr, p.stderr); _, _ = io.Copy(io.Discard, p.stderr) }()
	wg.Wait()
	return p.result()
}

// result waits for the process to end and returns its exit code. Its output
// must be read, or the process's reader waits on it.
func (p *process) result() (int, error) {
	<-p.done
	if p.err != nil {
		return -1, p.err
	}
	if p.lost > 0 {
		return -1, p.lostError()
	}
	if p.exit.ExitCode == nil {
		return -1, fmt.Errorf("archil: process %s ended %s: %s", p.id, p.exit.Status, p.exit.ExitReason)
	}
	return *p.exit.ExitCode, nil
}

func (p *process) lostError() error {
	return fmt.Errorf("archil: process %s: Archil dropped %d bytes of its output, which came faster than it was sent", p.id, p.lost)
}

// run runs command to its end, in cwd (the guest's default when empty), with
// stdin when it is not nil, and returns its exit code, stdout, and stderr.
func (a *api) run(ctx context.Context, sandbox, command, cwd string, stdin io.Reader) (int, []byte, []byte, error) {
	p, err := a.startProcess(ctx, sandbox, command, cwd, nil, false, false)
	if err != nil {
		return -1, nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = p.Kill() })
	defer stop()
	go func() {
		if stdin != nil {
			_, _ = io.Copy(p, stdin)
		}
		_ = p.CloseStdin()
	}()
	var out, errOut bytes.Buffer
	code, err := p.Wait(&out, &errOut)
	if err != nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	return code, out.Bytes(), errOut.Bytes(), err
}

// pipeBuffer is output that arrives as frames and is read as a stream. It
// holds at most pipeLimit bytes: write blocks the connection's reader until
// Read makes room, so a slow reader slows the process's output rather than
// filling the host's memory, and abort ends that wait.
type pipeBuffer struct {
	mu            sync.Mutex
	cond          *sync.Cond
	buf           bytes.Buffer
	closed        bool
	aborted       bool
	backpressured atomic.Bool
}

// pipeLimit is the most output a pipeBuffer holds unread.
const pipeLimit = 4 << 20

func newPipeBuffer() *pipeBuffer {
	b := &pipeBuffer{}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *pipeBuffer) write(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.buf.Len() > 0 && b.buf.Len()+len(p) > pipeLimit && !b.aborted {
		b.backpressured.Store(true)
		b.cond.Wait()
	}
	b.backpressured.Store(false)
	if !b.aborted {
		b.buf.Write(p)
	}
	b.cond.Broadcast()
}

func (b *pipeBuffer) close() {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.cond.Broadcast()
}

// abort drops what is unread and every later write, and ends a write's wait
// for room: the process is being killed, and nobody will read the rest.
func (b *pipeBuffer) abort() {
	b.mu.Lock()
	b.aborted, b.closed = true, true
	b.buf.Reset()
	b.mu.Unlock()
	b.cond.Broadcast()
}

func (b *pipeBuffer) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.buf.Len() == 0 && !b.closed {
		b.cond.Wait()
	}
	if b.buf.Len() == 0 {
		return 0, io.EOF
	}
	n, err := b.buf.Read(p)
	b.cond.Broadcast()
	return n, err
}
