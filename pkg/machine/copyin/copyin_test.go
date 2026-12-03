package copyin

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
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

// TestStreamListsDirectoriesAndKeepsThemFromTar checks Stream's list and
// that the tar after it holds every entry but the directories.
func TestStreamListsDirectoriesAndKeepsThemFromTar(t *testing.T) {
	s, err := Stream(t.Context(), bytes.NewReader(archive(t, []entry{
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

// TestStreamRemovesItsSpool checks that Close removes the spooled tar, and
// that a tar that doesn't parse, or a canceled copy, fails before anything
// reaches a guest and leaves no file.
func TestStreamRemovesItsSpool(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv("TMP", os.Getenv("TMPDIR"))
	s, err := Stream(t.Context(), bytes.NewReader(archive(t, []entry{{name: "f", mode: 0o644, body: "f"}})))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Stream(t.Context(), bytes.NewReader([]byte("not a tar, and not 512 bytes"))); err == nil {
		t.Error("a stream that isn't a tar was taken")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Stream(ctx, bytes.NewReader(archive(t, []entry{{name: "f", mode: 0o644, body: "f"}}))); !errors.Is(err, context.Canceled) {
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

// TestUnpackPlaysScript checks the fakes' Unpack as the script behaves: a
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
	s, err := Stream(t.Context(), bytes.NewReader(archive(t, entries)))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dst := t.TempDir()
	if err := os.Mkdir(filepath.Join(dst, "opt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Unpack(s, dst); err != nil {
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
