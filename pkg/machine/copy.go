package machine

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A copy reaches a guest through CopyTo and CopyFrom (ADR 26-12-10-283): a
// driver that reports Capabilities.Copy copies with its own Guest methods,
// and for any other the core copies over Exec, as the guest's administrator,
// with CopyInScript and CopyOutScript. The fallback needs a Linux guest with
// sh and the tools the scripts check for first.

// CopyChunk is how much the fallback writes to a copy in's stdin at once,
// and asks of a copy out's tar at once: each write may be a call to the
// provider (Daytona's toolbox, where 32 KiB writes ran a copy at about
// 60 KB/s), and a provider may keep or pass little more output than a
// reader asked for (Archil drops what outruns it; Daytona keeps 8 MiB).
const CopyChunk = 512 << 10

// CopyMissingTools is the exit status of a fallback script that found a
// tool it needs missing in the guest, before it changed anything; its
// stderr names them. A guest's sh and sudo exit 1 for failures of their own.
const CopyMissingTools = 97

// copyNoShell is the exit status of a process whose command was not found:
// with every tool checked first, a fallback that exits it had no sh.
const copyNoShell = 127

// CopyStageClaimed is the exit status of CopyUnpackScript when it cannot
// claim the stage: another try's unpack, or a clean, has it.
const CopyStageClaimed = 96

// copyCheck is the start of both scripts: it checks for the commands in $T,
// the directories in $P, and the writable directories in $W, and exits
// CopyMissingTools naming what is missing. A /var/tmp too full for the tar is
// not known until the tar fails, an ordinary error.
const copyCheck = `m=
for c in $T; do command -v "$c" >/dev/null 2>&1 || m="$m $c"; done
for p in $P; do [ -d "$p" ] || m="$m $p"; done
for p in $W; do [ -d "$p" ] && [ -w "$p" ] || m="$m $p (writable)"; done
if [ -n "$m" ]; then echo "the guest lacks what a copy needs:$m" >&2; exit 97; fi
`

// CopyInScript extracts what CopyInStream made into the directory $1, which
// it makes (ADR 26-12-03-849). It reads the list of directories a line at a
// time (sh's read takes no more of a pipe than its line), leaves one already
// there alone, and makes the missing ones with their modes; then tar
// extracts the rest of stdin, which has no directory entry. What tar unpacks
// is root's. It runs on GNU's tools and BusyBox's alike.
//
// The missing directories are made in batches, in the list's order: a run
// of up to 256 with one mode is one mkdir and one chmod, since a process for
// each would be slower than tar by far for a tree that is new. The list keeps
// the archive's order, which lists a directory before its contents as tar
// and Pack write one; a parent listed only after a child whose batch has
// already run is left as mkdir -p made it. A copy killed between a
// batch's mkdir and its chmod leaves that batch at the guest's default mode;
// no directory already there is ever changed.
const CopyInScript = `T='tar mkdir chmod rm' P= W=
` + copyCheck + `mkdir -p -- "$1" && cd -- "$1" || exit
set --
b=
while IFS= read -r l && [ -n "$l" ]; do
	m=${l%% *}
	p=${l#* }
	case $m in e*)
		m=${m#e}
		p=$(printf '%bx' "$p")
		p=${p%x}
	esac
	[ -d "$p" ] && continue
	if [ -e "$p" ] || [ -L "$p" ]; then rm -f -- "$p" || exit; fi
	if [ "$m" != "$b" ] || [ $# -ge 256 ]; then
		if [ $# -gt 0 ]; then mkdir -p -- "$@" && chmod "$b" -- "$@" || exit; fi
		set --
		b=$m
	fi
	set -- "$@" "$p"
done
if [ $# -gt 0 ]; then mkdir -p -- "$@" && chmod "$b" -- "$@" || exit; fi
exec tar -x -o -f -`

// CopyOutScript tars the path $1 into a file of its own, then writes
// copyOutReady, so a missing path or a failed tar is an error before any
// stream. It sends the tar a chunk at a time: each line of stdin asks for
// up to that many bytes, answered by a line with the count sent and then
// the bytes, and a short chunk is the last. Nothing is sent that was not
// asked for. A chunk is read with dd from the file, not from tar's pipe: dd
// reads a regular file in full blocks, and a pipe read through stdio
// (BusyBox's head) takes more than it was asked for. The tar and the chunk
// are files in /var/tmp, since /tmp may be memory, unlinked as soon as they
// are open and used through /proc/self/fd (systemd's namespaces mount their
// own /proc): a kill that runs no trap (Archil's SIGKILL of the process
// group) midway, tarring or sending, leaves nothing. Opening a descriptor's
// /proc link opens its file anew, at offset 0, and dd truncates the chunk
// each time. A chunk is announced only once it is read whole: a read of the
// tar that fails ends the script with an error and no count, never a short
// chunk taken for the last.
const CopyOutScript = `T='tar mktemp dd wc cat dirname basename rm' P=/proc/self/fd W=/var/tmp
` + copyCheck + `if [ ! -e "$1" ] && [ ! -L "$1" ]; then echo "$1: no such file or directory" >&2; exit 1; fi
t=$(mktemp -p /var/tmp disco-vm-copy.XXXXXX) || exit 1
exec 3<> "$t" 4<> "$t.chunk"
rm -f -- "$t" "$t.chunk"
tar -c -f - -C "$(dirname -- "$1")" -- "$(basename -- "$1")" >&3 || exit
exec 3< /proc/self/fd/3
printf R
while IFS= read -r count; do
	dd bs="$count" count=1 of=/proc/self/fd/4 <&3 2>/dev/null || { echo "reading the tar failed" >&2; exit 1; }
	size=$(wc -c < /proc/self/fd/4) || exit 1
	printf '%s\n' "$size"
	cat /proc/self/fd/4 || exit 1
	[ "$size" -eq "$count" ] || break
done`

// copyOutReady is what CopyOutScript writes once its tar is made.
const copyOutReady = 'R'

// CopyScript is the request that runs a fallback script with sh, as the
// guest's administrator, its args as $1 on (a copy's path first), failing at
// the first output the provider loses (ExecRequest.ExactOutput).
func CopyScript(script string, args ...string) ExecRequest {
	return ExecRequest{Argv: append([]string{"sh", "-c", script, "sh"}, args...), ExactOutput: true}
}

// CopyTo extracts tarStream into the guest directory dir, creating it, as
// Guest.CopyTo does: with g's own CopyTo where caps reports Copy, and
// otherwise over g's Exec, with CopyInScript. The fallback reads tarStream
// to its end on the host before the guest sees any of it. A copy in of up to
// CopyPart is one process; a larger one is staged a part at a time
// (copyStaged). An Exec that fails with ErrUnreachable fails the copy with
// it, and a copy written again writes the same files, so a caller may repeat
// it (UntilReachable).
func CopyTo(ctx context.Context, caps Capabilities, g Guest, dir string, tarStream io.Reader) error {
	if caps.Copy {
		return g.CopyTo(ctx, dir, tarStream)
	}
	in, err := CopyInStream(ctx, tarStream)
	if err != nil {
		return fmt.Errorf("copy into %s: %w", dir, err)
	}
	defer in.Close()
	// One byte past CopyPart tells a copy that fits from one that does not.
	head, err := io.ReadAll(io.LimitReader(in, CopyPart+1))
	switch {
	case err != nil:
		err = fmt.Errorf("reading the copy: %w", err)
	case len(head) <= CopyPart:
		err = runScript(ctx, g, CopyScript(CopyInScript, dir), bytes.NewReader(head), io.Discard)
	default:
		err = copyStaged(ctx, g, dir, io.MultiReader(bytes.NewReader(head), in))
	}
	if err != nil {
		return fmt.Errorf("copy into %s: %w", dir, err)
	}
	return nil
}

// CopyPart is the most of a copy in that one process of the fallback takes.
// A stdin write that fails can't be sent again, since nothing says whether
// the guest got it, and it fails the process: a discobox pool bundle's copy
// into Daytona, 170 MB in about 450 calls, failed whole on one 502 from
// Daytona's gateway (Dec 10, 2026). So a larger copy is staged in /var/tmp a
// part at a time, each part written by a process of its own, and a part
// whose process fails with ErrUnavailable is written again by a new process
// to a new file, up to copyTries tries in all, waiting copyBackoff longer
// after each failure. A call answered 502 may still run later, so no try
// ever opens another's file, and no part's bytes are reused while an earlier
// try may still be sending them. A try is kept only once its SHA-256 is
// read back right, and only kept tries are unpacked.
const CopyPart = 8 << 20

const (
	copyTries   = 4
	copyBackoff = 500 * time.Millisecond
	// copyCleanLimit bounds the removal of a failed copy's stage, which runs
	// even when the copy's own context has ended.
	copyCleanLimit = 30 * time.Second
)

// The staged copy's scripts, exported so a fake guest can play them
// (pkg/machine/copyin). Any of their calls may run late, after the driver
// was answered 502, so the unpack and the clean each claim the stage by
// renaming it before they act, and only the one whose rename wins acts on
// it.
const (
	// CopyStageScript removes stages a day old that a killed copy left, makes
	// a stage directory in /var/tmp, and prints it.
	CopyStageScript = `T='mktemp find rm' P= W=/var/tmp
` + copyCheck + `find /var/tmp -maxdepth 1 -type d -name 'disco-vm-copy.*' -mmin +1440 -exec rm -rf -- {} + 2>/dev/null
mktemp -d -p /var/tmp disco-vm-copy.XXXXXX`
	// CopyPartScript writes its stdin to the new file $2 in the stage $1
	// (set -C: another try's file is never opened), and prints the SHA-256
	// of what the file holds.
	CopyPartScript = `T='cat sha256sum' P= W=
` + copyCheck + `set -C
cat > "$1/$2" || exit
sha256sum < "$1/$2"`
	// CopyUnpackScript claims the stage $1 (exit CopyStageClaimed where it
	// cannot), checks that every file it is
	// given ($3 on, the tries read back right) is in it, feeds them in that
	// order to CopyInScript for the directory $2, and fails unless cat read
	// them all (a marker cat's side writes once it has); it removes the
	// claimed stage whatever the outcome.
	CopyUnpackScript = `T='mv cat rm' P= W=
` + copyCheck + `s=$1 d=$2
shift 2
mv -- "$s" "$s.unpack" || exit 96
s=$s.unpack
unpack() {
	for f; do
		[ -f "$s/$f" ] && [ -r "$s/$f" ] || { echo "$f: not in the stage" >&2; return 1; }
	done
	(cd -- "$s" && cat -- "$@" && : > "$s/.read") | (
set -- "$d"
` + CopyInScript + `
) || return
	[ -e "$s/.read" ] || { echo "a part of the stage could not be read" >&2; return 1; }
}
unpack "$@"
r=$?
rm -rf -- "$s"
exit $r`
	// CopyCleanScript, run when a staged copy fails, claims and removes the
	// stage $1, unless the unpack has it. With $2 "unpack" it also removes
	// the stage an unpack claimed ($1.unpack): one whose process the driver
	// killed, and confirmed gone, which never reached its own rm.
	CopyCleanScript = `if mv -- "$1" "$1.clean" 2>/dev/null; then rm -rf -- "$1.clean"; fi
if [ "${2-}" = unpack ]; then rm -rf -- "$1.unpack"; fi
exit 0`
)

// copyStaged copies in what CopyInStream made, read from r, a part at a
// time (CopyPart).
func copyStaged(ctx context.Context, g Guest, dir string, r io.Reader) (err error) {
	// killed says an unpack's process was started and killed, its kill
	// confirmed, with no earlier try lost: the stage it claimed is the
	// clean's to remove.
	killed := false
	// A stage made by a late try is an empty directory, which a later copy's
	// sweep removes a day on, so making it again is safe.
	var out bytes.Buffer
	err = copyRetry(ctx, func() error {
		out.Reset()
		return runScript(ctx, g, CopyScript(CopyStageScript), nil, &out)
	})
	if err != nil {
		return fmt.Errorf("staging: %w", err)
	}
	stage := strings.TrimSpace(out.String())
	if !strings.HasPrefix(stage, "/var/tmp/disco-vm-copy.") || strings.ContainsAny(stage, "\n") {
		return fmt.Errorf("staging: mktemp printed %q", stage)
	}
	defer func() {
		if err != nil {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), copyCleanLimit)
			defer cancel()
			clean := []string{stage}
			if killed {
				clean = append(clean, "unpack")
			}
			// The clean is safe to repeat, and runs just after a call
			// failed, when its own is likely to as well.
			_ = copyRetry(cctx, func() error {
				return runScript(cctx, g, CopyScript(CopyCleanScript, clean...), nil, io.Discard)
			})
		}
	}()
	args := []string{stage, dir}
	for i := 0; ; i++ {
		// A buffer of its own for every part: a failed try's writer may
		// still be sending from the last one.
		part := make([]byte, CopyPart)
		n, err := io.ReadFull(r, part)
		if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("reading the copy: %w", err)
		}
		if n == 0 {
			break
		}
		name, err := copyPartTo(ctx, g, stage, i, part[:n])
		if err != nil {
			return err
		}
		args = append(args, name)
	}
	// The unpack is tried again on ErrUnavailable, as the parts are: a try
	// that never ran leaves the stage to the next, and of a late try and
	// the next only the one whose mv claims the stage acts; the other's mv
	// fails, which ends the tries. A try whose process was killed has
	// claimed the stage or never will, so it ends them too. After a try
	// that failed with ErrUnavailable, which may have run or still run,
	// only a try whose script claimed the stage and exited speaks for the
	// copy. Any other end of a later one (the stage found claimed, its own
	// call failed) keeps the copy ErrUnavailable.
	var lost error
	err = copyRetry(ctx, func() error {
		k, exited, err := copyUnpack(ctx, g, args)
		// After a lost try, the claimed stage may be that one's, still in
		// use: it is left to a later copy's sweep.
		killed = killed || k && lost == nil
		unheard := !exited || errors.Is(err, errStageClaimed)
		switch {
		case errors.Is(err, ErrUnavailable):
			lost = err
		case err != nil && lost != nil && unheard:
			return final{fmt.Errorf("an earlier unpack may have run, or still run: %w (a later try: %w)", lost, err)}
		}
		if k {
			return final{err}
		}
		return err
	})
	if f, ok := errors.AsType[final](err); ok {
		err = f.err
	}
	return err
}

// errStageClaimed is CopyUnpackScript exiting CopyStageClaimed.
var errStageClaimed = errors.New("the copy's stage is claimed, or gone")

// final is an error copyRetry does not try again after.
type final struct{ err error }

func (f final) Error() string { return f.err.Error() }

// copyUnpack runs the unpack. It reports exited when the script ran to an
// exit of its own, which err then is; and killed when the unpack's process
// started and did not end on its own (ctx ended, or its stream failed), and
// the driver then confirmed its kill (Process.Close returned nil): the stage
// it may have claimed is then the copy's to remove. An unpack whose start
// failed may still run late, and keeps its claim.
func copyUnpack(ctx context.Context, g Guest, args []string) (killed, exited bool, err error) {
	p, err := g.Exec(ctx, CopyScript(CopyUnpackScript, args...))
	if err != nil {
		return false, false, err
	}
	stop := context.AfterFunc(ctx, func() { _ = p.Close() })
	_ = p.CloseStdin()
	var stderr bytes.Buffer
	code, err := p.Wait(io.Discard, &stderr)
	if stop() && err == nil {
		_ = p.Close()
		return false, true, scriptExit(code, &stderr)
	}
	if ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	if cerr := p.Close(); cerr != nil {
		return false, false, fmt.Errorf("%w: %w", err, cerr)
	}
	return true, false, err
}

// copyPartTo writes b as part i of the copy in stage, a new file every try,
// and returns the name of the try whose SHA-256 was read back right.
func copyPartTo(ctx context.Context, g Guest, stage string, i int, b []byte) (string, error) {
	sum := sha256.Sum256(b)
	want := hex.EncodeToString(sum[:])
	try := 0
	var name string
	err := copyRetry(ctx, func() error {
		name = fmt.Sprintf("part.%06d.%d", i, try)
		try++
		var out bytes.Buffer
		if err := runScript(ctx, g, CopyScript(CopyPartScript, stage, name), bytes.NewReader(b), &out); err != nil {
			return err
		}
		if got, _, _ := strings.Cut(strings.TrimSpace(out.String()), " "); got != want {
			return fmt.Errorf("%s: the guest read back SHA-256 %s, want %s", name, got, want)
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("part %d: %w", i, err)
	}
	return name, nil
}

// copyRetry runs op up to copyTries times while it fails with
// ErrUnavailable, waiting copyBackoff longer after each failure, until ctx
// ends.
func copyRetry(ctx context.Context, op func() error) error {
	var err error
	for try := range copyTries {
		if try > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("%w, after %w", context.Cause(ctx), err)
			case <-time.After(time.Duration(try) * copyBackoff):
			}
		}
		if err = op(); err == nil || !errors.Is(err, ErrUnavailable) || ctx.Err() != nil {
			return err
		}
	}
	return err
}

// runScript runs a fallback script with stdin (nil for none), its stdout to
// stdout, as the error of its run or its exit code.
func runScript(ctx context.Context, g Guest, req ExecRequest, stdin io.Reader, stdout io.Writer) error {
	var stderr bytes.Buffer
	if stdin != nil {
		stdin = chunked{stdin}
	}
	code, err := Run(ctx, g, req, stdin, stdout, &stderr)
	if err != nil {
		return err
	}
	return scriptExit(code, &stderr)
}

// scriptExit is the error of a fallback script's exit code, nil for 0.
func scriptExit(code int, stderr *bytes.Buffer) error {
	msg := string(bytes.TrimSpace(stderr.Bytes()))
	switch code {
	case 0:
		return nil
	case CopyMissingTools:
		return fmt.Errorf("%s: %w", msg, ErrUnsupported)
	case CopyStageClaimed:
		return fmt.Errorf("exit %d: %s: %w", code, msg, errStageClaimed)
	case copyNoShell:
		return fmt.Errorf("the guest has no sh, which a copy needs (exit %d: %s): %w", code, msg, ErrUnsupported)
	}
	if msg == "" {
		return fmt.Errorf("exit %d", code)
	}
	return fmt.Errorf("exit %d: %s", code, msg)
}

// chunked reads its reader in full pieces, so Run's CopyChunk buffer is one
// Write to the process, where a file read through io.MultiReader may come
// back shorter.
type chunked struct{ r io.Reader }

func (c chunked) Read(p []byte) (int, error) {
	n, err := io.ReadFull(c.r, p)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return n, nil
	}
	return n, err
}

// CopyFrom returns the guest path as a tar stream rooted at its base name,
// as Guest.CopyFrom does: with g's own CopyFrom where caps reports Copy, and
// otherwise over g's Exec, with CopyOutScript, asking for CopyChunk at a
// time and stopping at a short chunk. The fallback's process is bound to
// ctx until its tar has been read to the end: a canceled copy kills it
// (Process.Close) and fails the stream with ctx's error. Closing the stream
// closes the process.
func CopyFrom(ctx context.Context, caps Capabilities, g Guest, guestPath string) (io.ReadCloser, error) {
	if caps.Copy {
		return g.CopyFrom(ctx, guestPath)
	}
	p, err := g.Exec(ctx, CopyScript(CopyOutScript, guestPath))
	if err != nil {
		return nil, fmt.Errorf("copy from %s: %w", guestPath, err)
	}
	stop := context.AfterFunc(ctx, func() { _ = p.Close() })
	// unbind ends the binding to ctx, once: a copy ctx ended before its tar
	// was read to the end fails with ctx's error, even where the guest sent
	// the rest before the kill reached it, so a canceled copy never reads as
	// a whole one.
	unbind := func(err error) error {
		if !stop() {
			return fmt.Errorf("copy from %s: %w", guestPath, context.Cause(ctx))
		}
		return err
	}
	stdout, w := io.Pipe()
	out := bufio.NewReader(stdout)
	var stderr bytes.Buffer
	type exit struct {
		code int
		err  error
	}
	waited := make(chan exit, 1)
	go func() {
		code, err := p.Wait(w, &stderr)
		_ = w.Close()
		waited <- exit{code, err}
	}()
	// finish reads what is left and returns how the process ended, with its
	// stderr when it failed. A process ended by an error of the copy's is
	// closed first, killing it.
	var once sync.Once
	var result error
	finish := func(err error) error {
		once.Do(func() {
			if err != nil {
				_ = p.Close()
			}
			_, _ = io.Copy(io.Discard, out)
			e := <-waited
			if e.err != nil {
				// The process's own error (output the provider dropped,
				// say) says more than the chunk read it cut short.
				err = e.err
			}
			switch {
			case err != nil:
				if msg := bytes.TrimSpace(stderr.Bytes()); len(msg) > 0 {
					err = fmt.Errorf("%w: %s", err, msg)
				}
			default:
				err = scriptExit(e.code, &stderr)
			}
			if err != nil {
				result = fmt.Errorf("copy from %s: %w", guestPath, err)
			}
		})
		return result
	}
	ready, err := out.ReadByte()
	switch {
	case err != nil:
		err := finish(nil)
		if err == nil {
			err = fmt.Errorf("copy from %s: the guest sent nothing", guestPath)
		}
		_ = p.Close()
		return nil, unbind(err)
	case ready != copyOutReady:
		return nil, unbind(finish(fmt.Errorf("the guest answered %q before the tar", ready)))
	}
	reader, writer := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		err := unbind(finish(copyChunks(p, out, writer)))
		// The process has ended: this Close ends its session, and kills
		// nothing.
		_ = p.Close()
		writer.CloseWithError(err)
	}()
	return &copyStream{PipeReader: reader, done: done}, nil
}

// copyChunks asks CopyOutScript for its tar a chunk at a time and writes it
// to w, until a chunk comes back short. A chunk is read whole before it is
// written: a reader that stops after the last one (a short chunk) leaves a
// script that ends by itself, which is not an error to kill it for.
func copyChunks(p Process, out *bufio.Reader, w io.Writer) error {
	ask := []byte(strconv.Itoa(CopyChunk) + "\n")
	chunk := make([]byte, CopyChunk)
	for {
		if _, err := p.Write(ask); err != nil {
			return err
		}
		line, err := out.ReadString('\n')
		if err != nil {
			return fmt.Errorf("the guest's chunk: %w", err)
		}
		n, err := strconv.Atoi(strings.TrimSpace(line))
		if err != nil || n < 0 || n > CopyChunk {
			return fmt.Errorf("the guest answered %q for a chunk", line)
		}
		if _, err := io.ReadFull(out, chunk[:n]); err != nil {
			return fmt.Errorf("the guest's chunk: %w", err)
		}
		if _, err := w.Write(chunk[:n]); err != nil {
			if n < CopyChunk {
				return nil
			}
			return err
		}
		if n < CopyChunk {
			// The script ends after a short chunk; its stdin needs no
			// closing, and a close could race its exit.
			return nil
		}
	}
}

// copyStream is CopyFrom's tar. Its Close fails the copy's next write to
// it, which kills the process if its tar is not all sent, and returns once
// the process has ended: one that sent it all is not killed, as an exited
// process is not.
type copyStream struct {
	*io.PipeReader
	done chan struct{}
}

func (s *copyStream) Close() error {
	err := s.PipeReader.Close()
	<-s.done
	return err
}

// CopyInStream reads tarStream to its end and returns what CopyInScript
// reads: a line "MODE PATH" for each directory entry, in the archive's
// order, then an empty line, then a tar of every other entry. MODE is five
// octal digits (the extra leading zero lets GNU chmod clear a setgid bit a
// new directory inherited); a path holding a newline is escaped for printf's
// %b and its mode marked with "e". The tar is spooled to a temporary file,
// which Close removes. A directory entry naming the destination itself is
// dropped. ctx ends the reading: a canceled copy stops spooling and leaves
// no file.
func CopyInStream(ctx context.Context, tarStream io.Reader) (io.ReadCloser, error) {
	f, err := os.CreateTemp("", "disco-vm-copy-*.tar")
	if err != nil {
		return nil, err
	}
	s := &spoolStream{file: f}
	var dirs strings.Builder
	if err := spool(ctxReader{ctx, tarStream}, f, &dirs); err != nil {
		_ = s.Close()
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = s.Close()
		return nil, err
	}
	dirs.WriteByte('\n')
	s.Reader = io.MultiReader(strings.NewReader(dirs.String()), f)
	return s, nil
}

// ctxReader is a reader that fails once ctx is done.
type ctxReader struct {
	ctx context.Context //nolint:containedctx // it bounds the reads of one CopyInStream
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// spool writes every entry of r but its directories to w as a tar, and a
// line for each directory to dirs.
func spool(r io.Reader, w io.Writer, dirs *strings.Builder) error {
	buf := bufio.NewWriter(w)
	tr, tw := tar.NewReader(r), tar.NewWriter(buf)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if h.Typeflag == tar.TypeDir {
			if name := strings.TrimPrefix(path.Clean("/"+h.Name), "/"); name != "" {
				dirs.WriteString(dirLine(h.Mode, name))
			}
			continue
		}
		// The tar is written again, in whatever format holds the header; a
		// sparse file was read whole and is written whole.
		h.Format = tar.FormatUnknown
		if h.Typeflag == tar.TypeGNUSparse {
			h.Typeflag = tar.TypeReg
		}
		for k := range h.PAXRecords {
			if strings.HasPrefix(k, "GNU.sparse.") {
				delete(h.PAXRecords, k)
			}
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil { //nolint:gosec // G110: the caller's own copy into its guest, not untrusted input
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return buf.Flush()
}

// dirLine is a directory's line of the list.
func dirLine(mode int64, name string) string {
	flag := ""
	if strings.Contains(name, "\n") {
		flag = "e"
		name = strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(name)
	}
	return fmt.Sprintf("%s%05o %s\n", flag, mode&0o7777, name)
}

type spoolStream struct {
	io.Reader
	file *os.File
}

func (s *spoolStream) Close() error {
	err := s.file.Close()
	if rmErr := os.Remove(s.file.Name()); err == nil {
		err = rmErr
	}
	return err
}
