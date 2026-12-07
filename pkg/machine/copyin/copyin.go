// Package copyin is how a driver with no agent in its guest copies a tar
// in (ADR 26-12-03-849): Stream reads the caller's tar on the host, and
// Script, run with sh as root in the guest, extracts what Stream made of
// it. tar is never given a directory entry, so no copy, cut short or not,
// changes the mode of a directory the guest already had.
package copyin

import (
	"archive/tar"
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/discobox-ai/vm/pkg/guest"
)

// Script extracts what Stream made into the directory $1, which it makes.
// It reads the list of directories a line at a time (sh's read takes no
// more of a pipe than its line), leaves one already there alone, and makes
// the missing ones with their modes; then tar extracts the rest of stdin,
// which has no directory entry. What tar unpacks is root's. It runs on GNU's
// tools and BusyBox's alike.
//
// The missing directories are made in batches, in the list's order: a run
// of up to 256 with one mode is one mkdir and one chmod, since a process for
// each would be slower than tar by far for a tree that is new. The list keeps
// the archive's order, which lists a directory before its contents as tar
// and Pack write one; a parent listed only after a child whose batch has
// already run is left as mkdir -p made it. A copy killed between a
// batch's mkdir and its chmod leaves that batch at the guest's default mode;
// no directory already there is ever changed.
const Script = `mkdir -p -- "$1" && cd -- "$1" || exit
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

// Stream reads tarStream to its end and returns what Script reads: a line
// "MODE PATH" for each directory entry, in the archive's order, then an
// empty line, then a tar of every other entry. MODE is five octal digits
// (the extra leading zero lets GNU chmod clear a setgid bit a new directory
// inherited); a path holding a newline is escaped for printf's %b and its
// mode marked with "e". The tar is spooled to a temporary file, which Close
// removes. A directory entry naming the destination itself is dropped. ctx
// ends the reading: a canceled copy stops spooling and leaves no file.
func Stream(ctx context.Context, tarStream io.Reader) (io.ReadCloser, error) {
	f, err := os.CreateTemp("", "disco-vm-copy-*.tar")
	if err != nil {
		return nil, fmt.Errorf("copy in: %w", err)
	}
	s := &stream{file: f}
	var dirs strings.Builder
	if err := spool(ctxReader{ctx, tarStream}, f, &dirs); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("copy in: %w", err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = s.Close()
		return nil, fmt.Errorf("copy in: %w", err)
	}
	dirs.WriteByte('\n')
	s.Reader = io.MultiReader(strings.NewReader(dirs.String()), f)
	return s, nil
}

// ctxReader is a reader that fails once ctx is done.
type ctxReader struct {
	ctx context.Context //nolint:containedctx // it bounds the reads of one Stream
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
				dirs.WriteString(line(h.Mode, name))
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

// line is a directory's line of the list.
func line(mode int64, name string) string {
	flag := ""
	if strings.Contains(name, "\n") {
		flag = "e"
		name = strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(name)
	}
	return fmt.Sprintf("%s%05o %s\n", flag, mode&0o7777, name)
}

type stream struct {
	io.Reader
	file *os.File
}

func (s *stream) Close() error {
	err := s.file.Close()
	if rmErr := os.Remove(s.file.Name()); err == nil {
		err = rmErr
	}
	return err
}

// Unpack does in Go what Script does with what Stream made, for a fake
// guest whose root is a host directory: the list's missing directories are
// made with their modes, and the tar after it is guest.Unpack's.
func Unpack(r io.Reader, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	br := bufio.NewReader(r)
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			return fmt.Errorf("copy in: the list of directories: %w", err)
		}
		l = strings.TrimSuffix(l, "\n")
		if l == "" {
			break
		}
		m, p, ok := strings.Cut(l, " ")
		if ok && strings.HasPrefix(m, "e") {
			m = strings.TrimPrefix(m, "e")
			p = unescape(p)
		}
		var mode uint32
		if _, err := fmt.Sscanf(m, "%o", &mode); !ok || err != nil {
			return fmt.Errorf("copy in: a bad line %q", l)
		}
		target := filepath.Join(dir, filepath.FromSlash(path.Clean("/"+p)))
		if fi, err := os.Stat(target); err == nil && fi.IsDir() {
			continue
		}
		if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.MkdirAll(target, 0o755); err != nil {
			return err
		}
		if err := os.Chmod(target, fileMode(mode)); err != nil {
			return err
		}
	}
	return guest.Unpack(br, dir)
}

// unescape undoes line's escaping: \\ and \n.
func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
			if s[i] == 'n' {
				b.WriteByte('\n')
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// fileMode is a Unix mode's permission and special bits as Go's.
func fileMode(m uint32) fs.FileMode {
	mode := fs.FileMode(m & 0o777)
	if m&0o4000 != 0 {
		mode |= fs.ModeSetuid
	}
	if m&0o2000 != 0 {
		mode |= fs.ModeSetgid
	}
	if m&0o1000 != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}
