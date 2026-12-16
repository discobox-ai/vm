package execcopy_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/internal/execcopy"
)

type entry struct {
	name, body, link string
	mode             int64
	typ              byte
}

func archive(t *testing.T, entries []entry) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Typeflag: typ, Name: e.name, Mode: e.mode, Linkname: e.link, Size: int64(len(e.body))}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// TestFilterListsDirectoriesAndKeepsThemFromTar checks Filter's list and
// that its tar holds every entry but the directories.
func TestFilterListsDirectoriesAndKeepsThemFromTar(t *testing.T) {
	var files, listed bytes.Buffer
	if err := execcopy.Filter(t.Context(), bytes.NewReader(archive(t, []entry{
		{name: "./", mode: 0o755, typ: tar.TypeDir},
		{name: "/opt/", mode: 0o755, typ: tar.TypeDir},
		{name: "opt/f", mode: 0o644, body: "f"},
		{name: "./srv/x/", mode: 0o2770, typ: tar.TypeDir},
		{name: "a\nb\\c/", mode: 0o700, typ: tar.TypeDir},
		{name: "l", mode: 0o777, typ: tar.TypeSymlink, link: "opt/f"},
	})), &files, &listed); err != nil {
		t.Fatal(err)
	}
	const list = "00755 opt\n02770 srv/x\ne00700 a\\nb\\\\c\n\n"
	if listed.String() != list {
		t.Fatalf("the list is %q, want %q", listed.String(), list)
	}
	tr := tar.NewReader(&files)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	if want := []string{"opt/f", "l"}; !equal(names, want) {
		t.Errorf("the tar holds %q, want %q", names, want)
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestFilterFails: a tar that doesn't parse, or a canceled copy, fails.
func TestFilterFails(t *testing.T) {
	if err := execcopy.Filter(t.Context(), bytes.NewReader([]byte("not a tar, and not 512 bytes")), io.Discard, io.Discard); err == nil {
		t.Error("a stream that isn't a tar was taken")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := execcopy.Filter(ctx, bytes.NewReader(archive(t, []entry{{name: "f", mode: 0o644, body: "f"}})), io.Discard, io.Discard); !errors.Is(err, context.Canceled) {
		t.Errorf("a canceled copy was read: %v", err)
	}
}

// sinkGuest takes what a copy in's processes are sent, and runs nothing.
type sinkGuest struct {
	machine.Guest
	execs *[]machine.ExecRequest
	sent  *int
}

func (g sinkGuest) Exec(_ context.Context, req machine.ExecRequest) (machine.Process, error) {
	*g.execs = append(*g.execs, req)
	return &sink{req: req, sent: g.sent, sum: sha256.New()}, nil
}

// sink answers a staged copy's scripts: the stage's path, a part's SHA-256.
type sink struct {
	req  machine.ExecRequest
	sent *int
	sum  hash.Hash
	once sync.Once
	eof  chan struct{}
}

func (s *sink) closed() chan struct{} {
	s.once.Do(func() { s.eof = make(chan struct{}) })
	return s.eof
}

func (s *sink) Write(p []byte) (int, error) {
	*s.sent += len(p)
	return s.sum.Write(p)
}

func (s *sink) CloseStdin() error { close(s.closed()); return nil }
func (s *sink) Close() error      { return nil }

func (s *sink) Wait(stdout, _ io.Writer) (int, error) {
	<-s.closed()
	switch s.req.Argv[2] {
	case execcopy.CopyStageScript:
		_, _ = io.WriteString(stdout, "/var/tmp/disco-vm-copy.sink\n")
	case execcopy.CopyPartScript:
		_, _ = fmt.Fprintf(stdout, "%x  -\n", s.sum.Sum(nil))
	}
	return 0, nil
}

// TestCopyInWritesNothingOnTheHost copies in trees of one process and of
// several parts with no temporary directory to write to (ADR 26-12-16-612).
func TestCopyInWritesNothingOnTheHost(t *testing.T) {
	absent := filepath.Join(t.TempDir(), "absent")
	t.Setenv("TMPDIR", absent)
	t.Setenv("TMP", absent)
	for _, size := range []int{1, 3 * execcopy.CopyPart} {
		var execs []machine.ExecRequest
		var sent int
		in := archive(t, []entry{{name: "d/", mode: 0o755, typ: tar.TypeDir}, {name: "d/f", mode: 0o644, body: string(make([]byte, size))}})
		if err := execcopy.CopyTo(t.Context(), sinkGuest{execs: &execs, sent: &sent}, "/d", bytes.NewReader(in)); err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}
		if sent < size {
			t.Errorf("%d bytes: the guest was sent %d", size, sent)
		}
	}
	if _, err := os.Stat(absent); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the copy made its host's temporary directory: %v", err)
	}
}

// TestAStagedCopyUnpacksTheListBeforeTheTar: a copy larger than a part is
// staged, and its unpack is given the list's part first, then the tar's in
// the order written, though the tar's first parts were written before the
// list was whole.
func TestAStagedCopyUnpacksTheListBeforeTheTar(t *testing.T) {
	var execs []machine.ExecRequest
	var sent int
	in := archive(t, []entry{
		{name: "a/", mode: 0o755, typ: tar.TypeDir},
		{name: "a/f", mode: 0o644, body: string(make([]byte, 2*execcopy.CopyPart))},
		{name: "b/", mode: 0o755, typ: tar.TypeDir},
	})
	if err := execcopy.CopyTo(t.Context(), sinkGuest{execs: &execs, sent: &sent}, "/d", bytes.NewReader(in)); err != nil {
		t.Fatal(err)
	}
	last := execs[len(execs)-1]
	// The tar fills parts 0 and 1 as it is read; the list is written next,
	// whole, and then the tar's last part.
	want := []string{"sh", "-c", execcopy.CopyUnpackScript, "sh", "/var/tmp/disco-vm-copy.sink", "/d", "part.000002.0", "part.000000.0", "part.000001.0", "part.000003.0"}
	if !equal(last.Argv, want) {
		t.Errorf("the unpack was given %q", last.Argv[4:])
	}
}

// TestCopiesRunOverExec: a copy's processes are its scripts, as root, asking
// for exact output, and an exec that does not reach the guest fails the copy
// with ErrUnreachable, which a caller retries.
func TestCopiesRunOverExec(t *testing.T) {
	var execs []machine.ExecRequest
	g := unreachable{execs: &execs}
	ctx := t.Context()
	if err := execcopy.CopyTo(ctx, g, "/d", bytes.NewReader(archive(t, nil))); !errors.Is(err, machine.ErrUnreachable) {
		t.Errorf("a copy in whose exec did not reach the guest: %v, want ErrUnreachable", err)
	}
	if _, err := execcopy.CopyFrom(ctx, g, "/p"); !errors.Is(err, machine.ErrUnreachable) {
		t.Errorf("a copy out whose exec did not reach the guest: %v, want ErrUnreachable", err)
	}
	if len(execs) != 2 {
		t.Fatalf("exec'd %d", len(execs))
	}
	for i, script := range []string{execcopy.CopyInScript, execcopy.CopyOutScript} {
		req := execs[i]
		if !req.ExactOutput || req.User != "" || len(req.Argv) != 5 || req.Argv[0] != "sh" || req.Argv[2] != script {
			t.Errorf("exec %d: %+v, want the script, as root, with ExactOutput", i, req)
		}
	}
}

// unreachable records what Exec was asked, and reaches no guest.
type unreachable struct {
	machine.Guest
	execs *[]machine.ExecRequest
}

func (g unreachable) Exec(_ context.Context, req machine.ExecRequest) (machine.Process, error) {
	*g.execs = append(*g.execs, req)
	return nil, machine.ErrUnreachable
}
