package machine_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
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

// TestCopyInStreamListsDirectoriesAndKeepsThemFromTar checks CopyInStream's list and
// that the tar after it holds every entry but the directories.
func TestCopyInStreamListsDirectoriesAndKeepsThemFromTar(t *testing.T) {
	s, err := machine.CopyInStream(t.Context(), bytes.NewReader(archive(t, []entry{
		{name: "./", mode: 0o755, typ: tar.TypeDir},
		{name: "/opt/", mode: 0o755, typ: tar.TypeDir},
		{name: "opt/f", mode: 0o644, body: "f"},
		{name: "./srv/x/", mode: 0o2770, typ: tar.TypeDir},
		{name: "a\nb\\c/", mode: 0o700, typ: tar.TypeDir},
		{name: "l", mode: 0o777, typ: tar.TypeSymlink, link: "opt/f"},
	})))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	const list = "00755 opt\n02770 srv/x\ne00700 a\\nb\\\\c\n\n"
	if !bytes.HasPrefix(b, []byte(list)) {
		t.Fatalf("the stream starts %q, want %q", b[:min(len(b), len(list))], list)
	}
	tr := tar.NewReader(bytes.NewReader(b[len(list):]))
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

// TestCopyInStreamRemovesItsSpool checks that Close removes the spooled tar, and
// that a tar that doesn't parse, or a canceled copy, fails before anything
// reaches a guest and leaves no file.
func TestCopyInStreamRemovesItsSpool(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TMP", os.Getenv("TMPDIR"))
	s, err := machine.CopyInStream(t.Context(), bytes.NewReader(archive(t, []entry{{name: "f", mode: 0o644, body: "f"}})))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := machine.CopyInStream(t.Context(), bytes.NewReader([]byte("not a tar, and not 512 bytes"))); err == nil {
		t.Error("a stream that isn't a tar was taken")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := machine.CopyInStream(ctx, bytes.NewReader(archive(t, []entry{{name: "f", mode: 0o644, body: "f"}}))); !errors.Is(err, context.Canceled) {
		t.Errorf("a canceled copy spooled: %v", err)
	}
	left, err := os.ReadDir(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// ownCopies copies with its own methods, and records what Exec was asked.
type ownCopies struct {
	machine.Guest
	copied *[]string
	execs  *[]machine.ExecRequest
}

func (g ownCopies) CopyTo(_ context.Context, dir string, _ io.Reader) error {
	*g.copied = append(*g.copied, "to "+dir)
	return nil
}

func (g ownCopies) CopyFrom(_ context.Context, path string) (io.ReadCloser, error) {
	*g.copied = append(*g.copied, "from "+path)
	return io.NopCloser(bytes.NewReader(nil)), nil
}

func (g ownCopies) Exec(_ context.Context, req machine.ExecRequest) (machine.Process, error) {
	*g.execs = append(*g.execs, req)
	return nil, machine.ErrUnreachable
}

// TestCopyGoesWhereTheCapabilitySays: a driver that reports Copy is copied
// with its own methods and never through Exec; one that does not, through
// Exec, as root, asking for exact output, and an exec that does not reach
// the guest fails the copy with ErrUnreachable, which a caller retries.
func TestCopyGoesWhereTheCapabilitySays(t *testing.T) {
	var copied []string
	var execs []machine.ExecRequest
	g := ownCopies{copied: &copied, execs: &execs}
	ctx := t.Context()
	if err := machine.CopyTo(ctx, machine.Capabilities{Copy: true}, g, "/d", bytes.NewReader(archive(t, nil))); err != nil {
		t.Fatal(err)
	}
	rc, err := machine.CopyFrom(ctx, machine.Capabilities{Copy: true}, g, "/p")
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
	if !equal(copied, []string{"to /d", "from /p"}) || len(execs) != 0 {
		t.Fatalf("with Copy: copied %q, exec'd %d", copied, len(execs))
	}

	err = machine.CopyTo(ctx, machine.Capabilities{}, g, "/d", bytes.NewReader(archive(t, nil)))
	if !errors.Is(err, machine.ErrUnreachable) {
		t.Errorf("a copy in whose exec did not reach the guest: %v, want ErrUnreachable", err)
	}
	if _, err := machine.CopyFrom(ctx, machine.Capabilities{}, g, "/p"); !errors.Is(err, machine.ErrUnreachable) {
		t.Errorf("a copy out whose exec did not reach the guest: %v, want ErrUnreachable", err)
	}
	if len(execs) != 2 || len(copied) != 2 {
		t.Fatalf("without Copy: copied %q, exec'd %d", copied, len(execs))
	}
	for i, script := range []string{machine.CopyInScript, machine.CopyOutScript} {
		req := execs[i]
		if !req.ExactOutput || req.User != "" || len(req.Argv) != 5 || req.Argv[0] != "sh" || req.Argv[2] != script {
			t.Errorf("exec %d: %+v, want the script, as root, with ExactOutput", i, req)
		}
	}
}
