// Package copyin plays the copy over exec in Go, for a fake guest
// whose root is a host directory (ADR 26-12-16-612): Unpack does what
// execcopy.CopyInScript does with what execcopy.Filter made, Out what
// execcopy.CopyOutScript does, and Play answers any of the copy's
// scripts, a staged copy's included, under the guest's root. The fakes of
// the drivers with no agent (archil, boxd, daytona) answer the scripts with
// Play.
package copyin

import (
	"archive/tar"
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/discobox-ai/vm/pkg/guest"
)

// Unpack does in Go what execcopy.CopyInScript does with what
// execcopy.Filter made: the list's missing directories are made with
// their modes, and the tar after it is guest.Unpack's.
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

// Out does in Go what execcopy.CopyOutScript does for path: R once the path
// is tarred, then a chunk for each count stdin asks for, after its size on a
// line, a short one last. It returns the script's exit code, with its
// error on stderr: 1 for a path that does not exist. A stdin that fails is 2
// here, so a test sees it, where the script takes it for the end and exits
// 0. The files are the host user's, and the tar says they are root's, as a
// guest's tar run as root does.
func Out(path string, stdin io.Reader, stdout, stderr io.Writer) int {
	if _, err := os.Lstat(path); err != nil {
		_, _ = io.WriteString(stderr, err.Error())
		return 1
	}
	var tarred bytes.Buffer
	if err := asRoot(&tarred, path); err != nil {
		_, _ = io.WriteString(stderr, err.Error())
		return 2
	}
	_, _ = io.WriteString(stdout, "R")
	asks := bufio.NewScanner(stdin)
	for asks.Scan() {
		count, err := strconv.Atoi(strings.TrimSpace(asks.Text()))
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "a bad count %q", asks.Text())
			return 2
		}
		chunk := tarred.Next(count)
		_, _ = fmt.Fprintf(stdout, "%d\n", len(chunk))
		_, _ = stdout.Write(chunk)
		if len(chunk) < count {
			return 0
		}
	}
	if err := asks.Err(); err != nil {
		_, _ = fmt.Fprintf(stderr, "reading a count: %v", err)
		return 2
	}
	return 0
}

// asRoot writes guest.Pack's tar of path to w, every entry root's.
func asRoot(w io.Writer, path string) error {
	var packed bytes.Buffer
	if err := guest.Pack(&packed, path, false); err != nil {
		return err
	}
	tr, tw := tar.NewReader(&packed), tar.NewWriter(w)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return tw.Close()
		}
		if err != nil {
			return err
		}
		h.Uid, h.Gid, h.Uname, h.Gname = 0, 0, "root", "root"
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil { //nolint:gosec // G110: the fake's own tar
			return err
		}
	}
}
