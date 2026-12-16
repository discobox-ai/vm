package boxd

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
	"github.com/discobox-ai/vm/pkg/machine/internal/execcopy"
)

// A boxd guest's operations are boxd's Exec, with nothing of disco-vm's in
// the guest. Exec runs a shell command as boxd's own user, who has
// passwordless sudo, so every operation is one command line: sudo to the
// account the request names (root by default, as an agent would run it), sh
// with envScript, which reads the request's variables from the first line of
// stdin, env for its directory and variables, and the request's argv, each
// word quoted for the shell. A copy is tar over that Exec (execcopy, ADR
// 26-12-16-612). A shutdown is
// systemd's, which the shutdown hook and the API finish.

// execStream is the boxd Exec call.
type execStream = grpc.BidiStreamingClient[boxdapi.ExecChunk, boxdapi.ExecChunk]

// maxChunk keeps each stdin message well under gRPC's 4 MiB message cap.
const maxChunk = 256 << 10

// The scripts Info and a kill run, with sh, as root.
const (
	infoScript = `uname -m; hostname`
	// killScript kills, with SIGKILL, every process whose environment or
	// argv holds the word execVar=$1, an exec's token (command), until a
	// pass of /proc finds none: it exits 0 then, and killStillRuns if one is
	// still there after about ten seconds. The words it runs with never hold
	// that word itself, only the token, so it never matches itself or its
	// own sudo. A zombie has neither environment nor argv, so a process
	// killed and not yet reaped is gone. It exits killStillRuns, not 1,
	// for one still there, since sudo and sh exit 1 for failures of their
	// own.
	killScript = `t="` + execVar + `=$1"
nl='
'
n=0
while :; do
	left=
	for d in /proc/[0-9]*; do
		for f in environ cmdline; do
			case "$nl$(tr '\0' '\n' <"$d/$f" 2>/dev/null)$nl" in
			*"$nl$t$nl"*)
				kill -KILL "${d#/proc/}" 2>/dev/null
				left=1
				break;;
			esac
		done
	done
	[ -z "$left" ] && exit 0
	n=$((n+1))
	[ "$n" -lt 50 ] || exit 3
	sleep 0.2
done`
)

// killStillRuns is killScript's exit for a process it still finds.
const killStillRuns = 3

// execVar is the variable each exec's process is given its token in, so
// Close can find it, and what it started, in the guest (killScript).
const execVar = "DISCO_VM_EXEC"

// processKillLimit bounds Close's sweep of the guest for its process.
const processKillLimit = 30 * time.Second

// command is the line Exec runs for req, with token in execVar, after the
// request's own variables so none of them replaces it. The request's
// variables are not on it: sudo writes its command line to the guest's
// journal (COMMAND=...), and the variables it lets through too (ENV=...,
// boxd's sudo 1.9.15, 2026-12-16), so they come on the command's stdin
// (envLine), ahead of the request's own input, and envScript, run by sh
// under sudo, reads them there and gives them to env.
func command(req machine.ExecRequest, token string) string {
	user, dir := req.User, req.Dir
	if user == "" {
		user = "root"
	}
	if dir == "" {
		dir = "/"
	}
	words := append([]string{"sudo", "-n", "-H", "-u", user, "--", "sh", "-c", envScript, "sh", dir, execVar + "=" + token}, req.Argv...)
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = quote(w)
	}
	return strings.Join(quoted, " ")
}

// envScript runs, with sh, under sudo: $1 is the directory, and the rest the
// token's word and the argv. It reads one line of stdin, envLine's, which
// sh's read takes a byte at a time from a pipe, so the request's input is
// left whole after it. The line's words, each a quoted K=V, go before the
// rest, and env runs them: its options end at "--", before the variables,
// since once it has read one, everything after is the variables and the
// command, and a "--" there would be the command. Its own variables (d, nl,
// v) are not exported. A stdin that ends before the line's newline runs
// nothing, exit 127, rather than the command without its variables.
const envScript = `d=$1
shift
nl='
'
IFS= read -r v || { echo "disco-vm: no variables line on stdin" >&2; exit 127; }
eval "set -- $v"' "$@"'
exec env -C "$d" -- "$@"`

// envLine is the line envScript reads: each of env, a K=V, one quoted word,
// a newline in it written "$nl" so that the line is one line, and a newline
// at its end.
func envLine(env []string) []byte {
	words := make([]string, len(env))
	for i, kv := range env {
		words[i] = strings.ReplaceAll(quote(kv), "\n", `'"$nl"'`)
	}
	return []byte(strings.Join(words, " ") + "\n")
}

// quote makes s one shell word.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// script is the request that runs a script with sh, as root, with args after
// it as $1 and on.
func script(text string, args ...string) machine.ExecRequest {
	return machine.ExecRequest{Argv: append([]string{"sh", "-c", text, "sh"}, args...)}
}

func (m *vm) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	if len(req.Argv) == 0 {
		return nil, errors.New("boxd: exec: argv is required")
	}
	select {
	case <-m.done:
		return nil, errors.New("boxd: guest is stopped")
	default:
	}
	return startExec(ctx, m.api, m.ref.ID, req)
}

// startExec opens an Exec stream for req. The stream is not bound to ctx,
// which only bounds starting it: the process lives until it exits or is
// closed.
func startExec(ctx context.Context, api boxdapi.BoxdApiClient, vm string, req machine.ExecRequest) (*process, error) {
	streamCtx, cancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	stream, err := api.Exec(streamCtx)
	if err != nil {
		cancel()
		return nil, execError(err, false)
	}
	token := rand.Text()
	if err := stream.Send(&boxdapi.ExecChunk{VmId: vm, Command: command(req, token)}); err != nil {
		cancel()
		return nil, execError(err, false)
	}
	// envScript's line comes first on stdin, before the request's own
	// input, which Write sends only once this returns.
	if err := stream.Send(&boxdapi.ExecChunk{Data: envLine(req.Env), Stdin: true}); err != nil {
		cancel()
		return nil, execError(err, false)
	}
	if !stop() {
		cancel()
		return nil, ctx.Err()
	}
	return &process{stream: stream, cancel: cancel, api: api, vm: vm, token: token}, nil
}

// execError is an Exec stream's err. gRPC's Unavailable before the guest
// has answered anything (no output, no exit code) is the guest, or boxd's
// API, not reached: machine.ErrUnreachable, which a caller straight after a
// start tries again. gRPC gives it for a connection it cannot make; boxd has
// not been seen to give one itself: an Exec sent while a machine boots is
// held until the guest answers, and one to a stopped machine is
// FailedPrecondition. A stream cut after the command ran, before its exit
// code, reads the same, which is why only an operation that can be repeated
// is tried again.
func execError(err error, answered bool) error {
	if !answered && status.Code(err) == codes.Unavailable {
		return fmt.Errorf("boxd: exec: %w: %w", machine.ErrUnreachable, err)
	}
	return fmt.Errorf("boxd: exec: %w", err)
}

// process is one Exec stream.
type process struct {
	stream execStream
	cancel context.CancelFunc
	// answered is set once the guest has sent anything, Wait's alone.
	answered bool
	// exited is set once the stream ended with the command's exit code.
	exited atomic.Bool

	// api, vm, and token find the command again in the guest (Close).
	api   boxdapi.BoxdApiClient
	vm    string
	token string

	sendMu sync.Mutex

	closeOnce sync.Once
	closeErr  error
}

var _ machine.Process = (*process)(nil)

func (p *process) Write(b []byte) (int, error) {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	written := 0
	for len(b) > 0 {
		n := min(len(b), maxChunk)
		// Send copies before it returns, so b is not retained.
		if err := p.stream.Send(&boxdapi.ExecChunk{Data: b[:n], Stdin: true}); err != nil {
			return written, fmt.Errorf("boxd: exec stdin: %w", err)
		}
		written += n
		b = b[n:]
	}
	return written, nil
}

// CloseStdin half-closes the stream, which the command reads as EOF.
func (p *process) CloseStdin() error {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	return p.stream.CloseSend()
}

// Wait copies output until the stream ends, with the exit code in its last
// chunk.
func (p *process) Wait(stdout, stderr io.Writer) (int, error) {
	var code int32
	for {
		msg, err := p.stream.Recv()
		if errors.Is(err, io.EOF) {
			p.exited.Store(true)
			return int(code), nil
		}
		if err != nil {
			return -1, execError(err, p.answered)
		}
		p.answered = true
		if msg.GetExitCode() != 0 {
			code = msg.GetExitCode()
		}
		if len(msg.GetData()) == 0 {
			continue
		}
		w := stdout
		if msg.GetIsStderr() {
			w = stderr
		}
		if w != nil {
			_, _ = w.Write(msg.GetData())
		}
	}
}

// Close cancels the call, which boxd answers by ending the command in the
// guest. boxd has no kill that says whether it did, so a command that had
// not exited is then looked for by its token and killed (killScript), and
// Close is nil only once none of it is left (ADR 26-12-09-731).
func (p *process) Close() error {
	p.closeOnce.Do(func() {
		p.cancel()
		if !p.exited.Load() {
			p.closeErr = p.kill()
		}
	})
	return p.closeErr
}

// abandon cancels the call and nothing more: the driver's own commands,
// whose end it need not confirm (its boot and shutdown commands, and a copy
// out, whose reader stops at the tar's end before its stream ends), and
// killScript's, which has none to find.
func (p *process) abandon() { p.cancel() }

// kill runs killScript for the process's token, as root, and says whether
// the process is gone.
func (p *process) kill() error {
	ctx, cancel := context.WithTimeout(context.Background(), processKillLimit)
	defer cancel()
	s, err := startExec(ctx, p.api, p.vm, script(killScript, p.token))
	if err != nil {
		return fmt.Errorf("boxd: kill: %w; the process may still be running", err)
	}
	defer s.abandon()
	stop := context.AfterFunc(ctx, s.abandon)
	defer stop()
	_ = s.CloseStdin()
	var out bytes.Buffer
	code, err := s.Wait(&out, &out)
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("boxd: kill: the guest did not answer within %s; the process may still be running", processKillLimit)
	case err != nil:
		return fmt.Errorf("boxd: kill: %w; the process may still be running", err)
	case code == killStillRuns:
		return errors.New("boxd: kill: the process still runs in the guest after SIGKILL")
	case code != 0:
		return fmt.Errorf("boxd: kill: exit %d: %s; the process may still be running", code, bytes.TrimSpace(out.Bytes()))
	}
	return nil
}

// CopyTo copies over Exec: boxd has no file copy that meets Guest's contract.
func (m *vm) CopyTo(ctx context.Context, dir string, tarStream io.Reader) error {
	return execcopy.CopyTo(ctx, m, dir, tarStream)
}

// CopyFrom copies over Exec, as CopyTo does.
func (m *vm) CopyFrom(ctx context.Context, path string) (io.ReadCloser, error) {
	return execcopy.CopyFrom(ctx, m, path)
}

func (m *vm) Info(ctx context.Context) (machine.GuestInfo, error) {
	var out, stderr bytes.Buffer
	code, err := machine.Run(ctx, m, script(infoScript), nil, &out, &stderr)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(stderr.Bytes()))
	}
	if err != nil {
		return machine.GuestInfo{}, fmt.Errorf("boxd: info: %w", err)
	}
	lines := strings.Fields(out.String())
	if len(lines) != 2 {
		return machine.GuestInfo{}, fmt.Errorf("boxd: info: the guest answered %q", out.String())
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[lines[0]]
	if arch == "" {
		arch = lines[0]
	}
	return machine.GuestInfo{OS: string(machine.Linux), Arch: arch, Hostname: lines[1]}, nil
}

// Shutdown is boxd's: a reboot is RebootVm, and a power-off flushes the
// guest's writes and then asks StopVm, returning once boxd has accepted the
// stop; Done closes when it says the machine stopped. Nothing in the guest is
// asked to power off, since boxd leaves a guest that halts itself running. A
// flush that fails is an error, and no StopVm is asked: the caller's fallback
// is Kill, and no snapshot is cut from the disk.
func (m *vm) Shutdown(ctx context.Context, reboot bool) error {
	if reboot {
		if _, err := m.api.RebootVm(ctx, &boxdapi.RebootVmRequest{VmId: m.ref.ID}); err != nil {
			return fmt.Errorf("boxd: reboot %s: %w", m.ref.Name, err)
		}
		return nil
	}
	if err := syncDisks(ctx, m.api, m.ref.ID); err != nil {
		return err
	}
	if _, err := m.api.StopVm(ctx, &boxdapi.StopVmRequest{VmId: m.ref.ID}); err != nil && !isNotFound(err) {
		return fmt.Errorf("boxd: stop %s: %w", m.ref.Name, err)
	}
	return nil
}

// runAsRoot runs req to completion and fails on any exit but 0, with what the
// command printed.
func runAsRoot(ctx context.Context, api boxdapi.BoxdApiClient, vm string, req machine.ExecRequest) error {
	p, err := startExec(ctx, api, vm, req)
	if err != nil {
		return err
	}
	defer p.abandon()
	stop := context.AfterFunc(ctx, p.abandon)
	defer stop()
	_ = p.CloseStdin()
	var out bytes.Buffer
	code, err := p.Wait(&out, &out)
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, bytes.TrimSpace(out.Bytes()))
	}
	return err
}

// readyCommand asks systemd how far the guest has booted, without waiting:
// waitGuest asks it again until systemd says it has finished starting the
// guest, whether every unit came up or not (settled). Commit waits for that,
// so a snapshot is of a settled guest, and so does Create's power-off of a
// new machine, so its disk is one its first boot finished. Nothing in the
// guest waits: `systemctl is-system-running --wait` sent early in a boot has
// hung until its attempt's timeout though the guest booted seconds in, and
// has returned at once with "offline" or a bus error while systemd was still
// initializing; `systemctl start default.target` sent then failed at once on
// the bus, or returned while systemd was still starting (sandbox image, nyc,
// 2026-11-16). A start waits for nothing in the guest (Boot).
var readyCommand = machine.ExecRequest{Argv: []string{"systemctl", "is-system-running"}}

// settled is what readyCommand prints once systemd has finished starting the
// guest: everything up, some unit failed, or the rescue or emergency target.
// Anything else, or nothing (systemd's bus not up yet), is a guest still
// booting, or stopping.
var settled = []string{"running", "degraded", "maintenance"}

const (
	// readyAttempt bounds each readyCommand, which answers at once, so that
	// an Exec the guest does not answer is asked again.
	readyAttempt = 5 * time.Second
	// readyPoll is the pause between readyCommands.
	readyPoll = 200 * time.Millisecond
)

// waitGuest waits until boxd's Exec reaches the guest and systemd has
// finished starting it.
func waitGuest(ctx context.Context, api boxdapi.BoxdApiClient, vm string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	for {
		last := guestSettled(ctx, api, vm)
		if last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("boxd: %s did not settle: %w (last: %w)", vm, ctx.Err(), last)
		case <-time.After(readyPoll):
		}
	}
}

// guestSettled asks readyCommand once, within readyAttempt, and fails unless
// it prints a settled state, with what it printed, its exit code, and its
// stderr: a guest that is still booting, or a failure that will not clear
// (sudo refused, no systemctl), says which.
func guestSettled(ctx context.Context, api boxdapi.BoxdApiClient, vm string) error {
	ctx, cancel := context.WithTimeout(ctx, readyAttempt)
	defer cancel()
	p, err := startExec(ctx, api, vm, readyCommand)
	if err != nil {
		return err
	}
	defer p.abandon()
	stop := context.AfterFunc(ctx, p.abandon)
	defer stop()
	_ = p.CloseStdin()
	var out, stderr bytes.Buffer
	code, err := p.Wait(&out, &stderr)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	// Its exit code is 0 for running alone, so only what it prints decides.
	state := strings.TrimSpace(out.String())
	if slices.Contains(settled, state) {
		return nil
	}
	return fmt.Errorf("systemd is %q (exit %d: %s)", state, code, bytes.TrimSpace(stderr.Bytes()))
}
