package copyin

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/iotest"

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

// TestUnpackPlaysScript checks the fakes' Unpack as execcopy.CopyInScript behaves: a
// directory already there keeps its mode, a new one gets the archive's.
func TestUnpackPlaysScript(t *testing.T) {
	entries := []entry{
		{name: "opt/", mode: 0o700, typ: tar.TypeDir},
		{name: "opt/f", mode: 0o644, body: "f"},
		{name: "new/", mode: 0o750, typ: tar.TypeDir},
	}
	want := map[string]os.FileMode{"opt": 0o755, "new": 0o750}
	if runtime.GOOS != "windows" { // a name Windows has no room for
		entries = append(entries, entry{name: "a\nb/", mode: 0o700, typ: tar.TypeDir})
		want["a\nb"] = 0o700
	}
	var files, list bytes.Buffer
	if err := execcopy.Filter(t.Context(), bytes.NewReader(archive(t, entries)), &files, &list); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := os.Mkdir(filepath.Join(dst, "opt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Unpack(io.MultiReader(&list, &files), dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "opt", "f")); err != nil || string(b) != "f" {
		t.Errorf("opt/f is %q (%v)", b, err)
	}
	if runtime.GOOS == "windows" {
		return // no Unix modes to check
	}
	for p, want := range want {
		fi, err := os.Stat(filepath.Join(dst, p))
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%q is %v, want %v", p, got, want)
		}
	}
}

// TestOutReportsFailedRead checks that a stdin that fails is not taken for
// one that ended: Out exits 2 with the error on stderr.
func TestOutReportsFailedRead(t *testing.T) {
	src := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(src, []byte("f"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	in := io.MultiReader(strings.NewReader("1\n"), iotest.ErrReader(io.ErrUnexpectedEOF))
	if code := Out(src, in, &stdout, &stderr); code != 2 {
		t.Errorf("a failed read exits %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), io.ErrUnexpectedEOF.Error()) {
		t.Errorf("stderr is %q, want the read's error", stderr.String())
	}
	if code := Out(src, strings.NewReader("1\n"), io.Discard, io.Discard); code != 0 {
		t.Errorf("a stdin that ends exits %d, want 0", code)
	}
}
