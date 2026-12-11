package daytona

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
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

	"github.com/discobox-ai/vm/pkg/machine"
)

// Daytona's toolbox, each sandbox's in-guest API, runs a process by REST
// (POST {toolbox}/{id}/processes): argv, environment, directory, and stdin
// left open. Its stdin is written in pieces and closed by the same call
// (POST .../stdin, base64, eof). Its output is read as server-sent events
// (GET .../logs?follow=true&encoding=base64): a "log" event per frame, its
// channel stdout or stderr and its exact bytes, a "state" event with the
// exit code once it ends, then "eof". Each event's id is a cursor the
// stream resumes after (Last-Event-ID). Daytona keeps up to 8 MiB of a
// process's output and evicts the oldest past that. A reader that falls
// that far behind loses output, and the process fails. Daytona answers such
// a read 200 all the same, from its start, mid-stream, or resumed, and says
// what it skipped in a "warning" event naming firstAvailableCursor.

// stdinChunk is the most stdin one call carries.
const stdinChunk = 512 << 10

// toolboxCall is one call to a sandbox's toolbox, with its token: one
// minted again where the toolbox refuses the one held (401).
func (a *api) toolboxCall(ctx context.Context, sb, base, method, path string, query url.Values, header http.Header, in any) (*http.Response, error) {
	if base == "" {
		return nil, fmt.Errorf("daytona: sandbox %s reports no toolbox URL", sb)
	}
	u := strings.TrimRight(base, "/") + "/" + url.PathEscape(sb) + path
	for fresh := false; ; fresh = true {
		token, err := a.accessToken(ctx, sb, fresh)
		if err != nil {
			return nil, err
		}
		resp, err := a.send(ctx, method, u, query, "Bearer "+token, header, in)
		if s, _ := statusOf(err); s == http.StatusUnauthorized && !fresh {
			continue
		}
		return resp, err
	}
}

// toolboxJSON is toolboxCall with a JSON answer decoded into out, bounded
// by callTimeout.
func (a *api) toolboxJSON(ctx context.Context, sb, base, method, path string, query url.Values, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	resp, err := a.toolboxCall(ctx, sb, base, method, path, query, nil, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decodeBody(resp, out)
}

// startRequest is the body of POST /processes (CreateProcessRequest).
type startRequest struct {
	Kind  string            `json:"kind"`
	Argv  []string          `json:"argv"`
	Cwd   string            `json:"cwd,omitempty"`
	Env   map[string]string `json:"env,omitempty"`
	Stdin string            `json:"stdin"`
	// Name makes the process the one live process of the name: a second
	// start of it is refused (409 NAME_CONFLICT) while it runs.
	Name string `json:"name,omitempty"`
	// Tag is the process's for good: GET /processes?tag= lists it, exited
	// too, once Name is free for another live process (its record keeps
	// the name, and ?name= lists it too, seen 2026-12-11).
	Tag string `json:"tag,omitempty"`
	// KeepLogs is how long its record and output are kept: until_cleanup
	// until the record is deleted, on_exit_ttl 10 minutes after it exits,
	// none its record alone (Daytona's documents, read 2026-12-11).
	KeepLogs string `json:"keepLogs,omitempty"`
}

// processInfo is a process as the toolbox reports it (ProcessDto), and
// its end (ExitResult, a state event).
type processInfo struct {
	ID       string `json:"id"`
	State    string `json:"state"`
	ExitCode *int   `json:"exitCode"`
	Reason   string `json:"reason"`
	Signal   string `json:"signal"`
	// FirstAvailableCursor is the cursor of its first output frame not
	// evicted, where TruncatedHead says some was; a warning event's is
	// where a read that asked for evicted output goes on from.
	FirstAvailableCursor string `json:"firstAvailableCursor"`
	TruncatedHead        bool   `json:"truncatedHead"`
}

// process is a running toolbox process: its stdin, its stdout and stderr,
// and its exit.
type process struct {
	api     *api
	sandbox string
	base    string
	id      string

	writeMu sync.Mutex
	// lost is why stdin did not all reach the process (cut).
	lost atomic.Pointer[error]

	stdout, stderr *pipeBuffer
	done           chan struct{}
	exit           processInfo
	err            error
	// stop ends the output stream, once the process is killed.
	stop   context.CancelFunc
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
	stdout bool
	b      []byte
}

// enterHoldLimit is the most output held before a process enters. Past it,
// what is held is passed on as it is and no marker is looked for: nothing
// but enterScript's own output comes before the marker, and that is short.
const enterHoldLimit = 64 << 10

// startProcess starts argv in the sandbox, in cwd, with pipes and stdin
// open, named name where it is not empty. The process outlives ctx, which
// bounds only starting it. A process that enters runs enterScript: its
// output starts after enteredMarker, which is cut out, and one that ends
// without it fails with machine.ErrGuestNotRunning, whatever its exit
// status.
func (a *api) startProcess(ctx context.Context, sb, base string, argv []string, cwd string, env map[string]string, enters bool) (p *process, err error) {
	started := time.Now()
	defer func() { machine.DebugCall(started, err, "daytona process %s", sb) }()
	var info processInfo
	req := startRequest{Kind: "exec", Argv: argv, Cwd: cwd, Env: env, Stdin: "open"}
	if err := a.toolboxJSON(ctx, sb, base, http.MethodPost, "/processes", nil, req, &info); err != nil {
		return nil, fmt.Errorf("daytona: start a process in %s: %w", sb, err)
	}
	if info.ID == "" {
		return nil, fmt.Errorf("daytona: start a process in %s: the toolbox named no process", sb)
	}
	streamCtx, stop := context.WithCancel(context.Background())
	p = &process{api: a, sandbox: sb, base: base, id: info.ID, stdout: newPipeBuffer(), stderr: newPipeBuffer(), done: make(chan struct{}), stop: stop, enters: enters}
	go p.read(streamCtx) //nolint:gosec // G118: the process outlives the ctx that started it, by design
	return p, nil
}

// launch starts argv as the sandbox's one live process named name, tagged
// tag, stdin closed, and leaves it running: started false, with no error,
// where one of the name runs already. Its record and output are kept until
// the record is deleted (forget), so a report reads them once it has
// exited.
func (a *api) launch(ctx context.Context, sb, base, name, tag string, argv []string) (started bool, err error) {
	req := startRequest{Kind: "exec", Argv: argv, Cwd: "/", Stdin: "closed", Name: name, Tag: tag, KeepLogs: "until_cleanup"}
	err = a.toolboxJSON(ctx, sb, base, http.MethodPost, "/processes", nil, req, nil)
	if _, code := statusOf(err); code == "NAME_CONFLICT" {
		return false, nil
	}
	return err == nil, err
}

// forget deletes the records, and the output, of the sandbox's processes
// of tag that have exited, which launch's keep until deleted, but the
// newest: what ended the last one is still there to read once another
// runs.
func (a *api) forget(ctx context.Context, sb, base, tag string) error {
	var list struct {
		Items []processInfo `json:"items"`
	}
	if err := a.toolboxJSON(ctx, sb, base, http.MethodGet, "/processes", url.Values{"tag": {tag}, "state": {"terminal"}}, nil, &list); err != nil {
		return err
	}
	var errs []error
	for _, p := range list.Items[:max(len(list.Items)-1, 0)] {
		err := a.toolboxJSON(ctx, sb, base, http.MethodDelete, "/processes/"+url.PathEscape(p.ID), nil, nil, nil)
		if err != nil && !isNotFound(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// streamRetries is how many times in a row a broken output stream is
// opened again from its cursor, with nothing read, before the process
// fails.
const streamRetries = 5

// streamIdle is how long an output stream may stay silent before it is
// opened again.
var streamIdle = 20 * time.Second

// read copies output until the process exits, resuming the stream from
// its last cursor where it breaks.
func (p *process) read(ctx context.Context) {
	defer close(p.done)
	defer p.stdout.close()
	defer p.stderr.close()
	cursor := ""
	failures := 0
	for {
		ended, progressed, err := p.follow(ctx, &cursor)
		switch {
		case ended:
			return
		case ctx.Err() != nil:
			p.err = fmt.Errorf("daytona: process %s was killed", p.id)
			return
		case err != nil && !retryable(err):
			p.err = err
			return
		}
		if progressed {
			failures = 0
		}
		if failures++; failures > streamRetries {
			p.err = fmt.Errorf("daytona: process %s: its output stream broke %d times: %w", p.id, failures-1, err)
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(failures) * 500 * time.Millisecond):
		}
	}
}

// retryable is a stream that broke on its way, or that the toolbox could
// not serve for now: not an answer about the process.
func retryable(err error) bool {
	s, _ := statusOf(err)
	return s == 0 || unavailable(s) || errors.Is(err, machine.ErrUnavailable)
}

// event is the data of one server-sent event.
type event struct {
	Channel string `json:"channel"`
	Data    string `json:"data"`
	processInfo
	Message string `json:"message"`
	Code    string `json:"code"`
}

// follow reads the output stream once, from after cursor, which it moves
// past each frame. It returns ended once the stream's eof is read, or the
// process failed for good (p.err).
func (p *process) follow(ctx context.Context, cursor *string) (ended, progressed bool, err error) {
	query := url.Values{"follow": {"true"}, "encoding": {"base64"}}
	header := http.Header{"Accept": {"text/event-stream"}}
	if *cursor != "" {
		header.Set("Last-Event-ID", *cursor)
	}
	// A stream that stays silent for streamIdle is opened again from its
	// cursor: one was seen to hang, neither sending nor ending (Dec 5,
	// 2026), and a silent process costs a reconnect now and then.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var silent atomic.Bool
	idle := time.AfterFunc(streamIdle, func() { silent.Store(true); cancel() })
	defer idle.Stop()
	// A stream cut for its silence is a healthy one: it does not count
	// against streamRetries.
	defer func() {
		if silent.Load() && !ended {
			progressed = true
		}
	}()
	resp, err := p.api.toolboxCall(ctx, p.sandbox, p.base, http.MethodGet, "/processes/"+url.PathEscape(p.id)+"/logs", query, header, nil)
	if _, code := statusOf(err); code == "CURSOR_EXPIRED" || code == "INVALID_CURSOR" {
		p.err = p.evicted(err)
		return true, false, nil
	}
	if err != nil {
		return false, false, err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	var name, id string
	var data bytes.Buffer
	for sc.Scan() {
		idle.Reset(streamIdle)
		line := sc.Text()
		if line != "" {
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				name = value
			case "id":
				id = value
			case "data":
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.WriteString(value)
			}
			continue
		}
		// A blank line ends an event.
		ev := event{}
		if data.Len() > 0 {
			if err := json.Unmarshal(data.Bytes(), &ev); err != nil {
				p.err = fmt.Errorf("daytona: process %s: an event the toolbox sent: %w", p.id, err)
				return true, progressed, nil
			}
		}
		switch name {
		case "log":
			b, err := base64.StdEncoding.DecodeString(ev.Data)
			if err != nil {
				p.err = fmt.Errorf("daytona: process %s: a frame the toolbox sent: %w", p.id, err)
				return true, progressed, nil
			}
			switch ev.Channel {
			case "stdout":
				p.output(true, b)
			case "stderr":
				p.output(false, b)
			}
			progressed = true
		case "warning":
			// Output is gone: the process is killed and fails now, since
			// one that never ends (tail -f) would otherwise say nothing.
			// What came before the gap is still delivered.
			if ev.FirstAvailableCursor != "" {
				p.err = p.evicted(nil)
				p.killed.Store(true)
				_ = p.signal()
				return true, progressed, nil
			}
		case "state":
			if ev.State == "terminal" {
				p.exit = ev.processInfo
			}
		case "eof":
			p.ended()
			return true, progressed, nil
		case "error":
			p.err = fmt.Errorf("daytona: process %s: %s (%s)", p.id, ev.Message, ev.Code)
			return true, progressed, nil
		}
		if id != "" {
			*cursor = id
		}
		name, id = "", ""
		data.Reset()
	}
	if err := sc.Err(); err != nil {
		return false, progressed, fmt.Errorf("daytona: process %s: its output stream: %w", p.id, err)
	}
	return false, progressed, fmt.Errorf("daytona: process %s: its output stream ended before the process did", p.id)
}

// evicted is the failure of a process whose output Daytona dropped before
// it was read.
func (p *process) evicted(cause error) error {
	err := fmt.Errorf("daytona: process %s: output it wrote was evicted before it was read (Daytona keeps 8 MiB of a process's output)", p.id)
	if cause != nil {
		err = fmt.Errorf("%w: %w", err, cause)
	}
	return err
}

// ended records the process's end, once its stream's eof is read: an exit
// the state event did not give is asked for.
func (p *process) ended() {
	if p.exit.ExitCode == nil && p.exit.Reason == "" {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()
		var info processInfo
		if err := p.api.toolboxJSON(ctx, p.sandbox, p.base, http.MethodGet, "/processes/"+url.PathEscape(p.id)+"/wait", url.Values{"timeoutMs": {"30000"}}, nil, &info); err == nil {
			p.exit = info
		}
	}
	p.exited.Store(true)
	// One killed says nothing of the guest.
	if p.enters && !p.entered && p.exit.ExitCode != nil && !p.killed.Load() {
		p.err = p.notEntered()
	}
}

// output passes a frame's bytes of a stream on, or holds them until the
// process enters (enters).
func (p *process) output(stdout bool, b []byte) {
	if !p.enters || p.entered {
		p.pass(stdout, b)
		return
	}
	p.held = append(p.held, heldOutput{stdout, b})
	if stdout {
		p.heldOut = append(p.heldOut, b...)
	}
	at := bytes.Index(p.heldOut, []byte(enteredMarker))
	if at < 0 && len(p.heldOut) <= enterHoldLimit {
		return
	}
	// The marker's bytes are cut from stdout wherever its frames split it.
	cut, cutEnd := at, at+len(enteredMarker)
	if at < 0 {
		cut, cutEnd = 0, 0
	}
	p.entered = true
	pos := 0
	for _, h := range p.held {
		if !h.stdout {
			p.pass(false, h.b)
			continue
		}
		start := pos
		pos += len(h.b)
		lo := min(max(cut-start, 0), len(h.b))
		hi := min(max(cutEnd-start, 0), len(h.b))
		p.pass(true, h.b[:lo])
		p.pass(true, h.b[hi:])
	}
	p.held, p.heldOut = nil, nil
}

func (p *process) pass(stdout bool, b []byte) {
	switch {
	case len(b) == 0:
	case stdout:
		p.stdout.write(b)
	default:
		p.stderr.write(b)
	}
}

// notEntered is the error of a process that exited before it entered
// systemd's namespaces, with what it said, its NULs (a part of the marker,
// say) dropped.
func (p *process) notEntered() error {
	var said []byte
	for _, h := range p.held {
		said = append(said, h.b...)
	}
	msg := string(bytes.TrimSpace(bytes.ReplaceAll(said, []byte{0}, nil)))
	if msg == "" {
		msg = "it did not enter systemd's namespaces"
	}
	return fmt.Errorf("daytona: process %s: %s: %w", p.id, msg, machine.ErrGuestNotRunning)
}

// stdinRequest is the body of POST .../stdin (StdinRequest).
type stdinRequest struct {
	Data     string `json:"data,omitempty"`
	Encoding string `json:"encoding,omitempty"`
	EOF      bool   `json:"eof,omitempty"`
}

// Write sends bytes to the process's stdin, a chunk a call.
func (p *process) Write(b []byte) (int, error) {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	n := 0
	for len(b) > 0 {
		chunk := b[:min(len(b), stdinChunk)]
		if err := p.stdin(stdinRequest{Data: base64.StdEncoding.EncodeToString(chunk), Encoding: "base64"}); err != nil {
			p.cut(err)
			return n, err
		}
		n += len(chunk)
		b = b[len(chunk):]
	}
	return n, nil
}

// CloseStdin ends the process's stdin. A process that already exited, or
// closed it, has nothing to close.
func (p *process) CloseStdin() error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if lost := p.lost.Load(); lost != nil {
		return *lost
	}
	err := p.stdin(stdinRequest{EOF: true})
	if stdinOver(err) {
		return nil
	}
	if err != nil {
		p.cut(err)
	}
	return err
}

// stdinOver is a stdin call refused because the process takes no more.
func stdinOver(err error) bool {
	_, code := statusOf(err)
	return code == "PROCESS_TERMINAL" || code == "STDIN_CLOSED"
}

// cut ends a process whose stdin could not be delivered whole: it is killed
// before it can read an end of input and succeed on part of its input, and
// Wait fails with err. One that already exited, or was killed, or takes no
// more, is left as it is.
func (p *process) cut(err error) {
	if stdinOver(err) || p.exited.Load() || p.killed.Load() {
		return
	}
	p.lost.Store(&err)
	_ = p.Kill()
}

func (p *process) stdin(req stdinRequest) error {
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	return p.api.toolboxJSON(ctx, p.sandbox, p.base, http.MethodPost, "/processes/"+url.PathEscape(p.id)+"/stdin", nil, req, nil)
}

// Kill ends the process with SIGKILL, which reaches everything it started
// (Daytona's process containment), and its output stream. One that exited
// is spared.
func (p *process) Kill() error {
	if p.exited.Load() {
		return nil
	}
	p.killed.Store(true)
	err := p.signal()
	p.stop()
	p.stdout.abort()
	p.stderr.abort()
	return err
}

// signal sends the process SIGKILL. One already gone is no error.
func (p *process) signal() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err := p.api.toolboxJSON(ctx, p.sandbox, p.base, http.MethodPost, "/processes/"+url.PathEscape(p.id)+"/signals", nil, map[string]string{"signal": "SIGKILL"}, nil)
	if _, code := statusOf(err); code == "PROCESS_TERMINAL" || isNotFound(err) {
		return nil
	}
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
	// The two copies run at once, and a caller may give one writer for
	// both (the conformance suite does), so every write goes through one
	// lock, as a Write alone: io.Copy into a bytes.Buffer is its ReadFrom,
	// which holds a slice of the buffer while it waits to read, and the
	// other copy's writes were lost under it.
	var mu sync.Mutex
	out, errOut := &lockedWriter{mu: &mu, w: stdout}, &lockedWriter{mu: &mu, w: stderr}
	var wg sync.WaitGroup
	wg.Add(2)
	// A writer that fails is read past, so the process's output never
	// waits on it, and its error is returned once the process ends.
	go func() { defer wg.Done(); _, _ = io.Copy(out, p.stdout); _, _ = io.Copy(io.Discard, p.stdout) }()
	go func() { defer wg.Done(); _, _ = io.Copy(errOut, p.stderr); _, _ = io.Copy(io.Discard, p.stderr) }()
	wg.Wait()
	code, err := p.result()
	if err != nil {
		return code, err
	}
	if out.err != nil {
		return code, fmt.Errorf("daytona: process %s: write its stdout: %w", p.id, out.err)
	}
	if errOut.err != nil {
		return code, fmt.Errorf("daytona: process %s: write its stderr: %w", p.id, errOut.err)
	}
	return code, nil
}

// lockedWriter writes to w under mu, which writers of one process share,
// and keeps the first error a write of its own returned, a short write
// among them.
type lockedWriter struct {
	mu  *sync.Mutex
	w   io.Writer
	err error
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.w.Write(b)
	if err == nil && n < len(b) {
		err = io.ErrShortWrite
	}
	if err != nil && l.err == nil {
		l.err = err
	}
	return n, err
}

// result waits for the process to end and returns its exit code. Its output
// must be read, or the process's reader waits on it.
func (p *process) result() (int, error) {
	<-p.done
	if lost := p.lost.Load(); lost != nil {
		return -1, fmt.Errorf("daytona: process %s: its stdin did not all reach it: %w", p.id, *lost)
	}
	if p.err != nil {
		return -1, p.err
	}
	if p.exit.ExitCode == nil {
		reason := p.exit.Reason
		if p.exit.Signal != "" {
			reason += " by " + p.exit.Signal
		}
		return -1, fmt.Errorf("daytona: process %s ended %s, with no exit code", p.id, strings.TrimSpace(reason))
	}
	return *p.exit.ExitCode, nil
}

// run runs argv to its end, in cwd, with stdin when it is not nil, and
// returns its exit code, stdout, and stderr. It does not enter systemd's
// namespaces.
func (a *api) run(ctx context.Context, sb, base string, argv []string, stdin io.Reader) (int, []byte, []byte, error) {
	p, err := a.startProcess(ctx, sb, base, argv, "/", nil, false)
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
// holds at most pipeLimit bytes: write blocks the stream's reader until
// Read makes room, and abort ends that wait. This bounds the host's memory
// only: Daytona does not slow the process, so a reader held up long enough
// loses output and the process fails (the "warning" event).
type pipeBuffer struct {
	mu      sync.Mutex
	cond    *sync.Cond
	buf     bytes.Buffer
	closed  bool
	aborted bool
}

// pipeLimit is the most output a pipeBuffer holds unread.
const pipeLimit = 2 << 20

func newPipeBuffer() *pipeBuffer {
	b := &pipeBuffer{}
	b.cond = sync.NewCond(&b.mu)
	return b
}

func (b *pipeBuffer) write(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.buf.Len() > 0 && b.buf.Len()+len(p) > pipeLimit && !b.aborted {
		b.cond.Wait()
	}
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
