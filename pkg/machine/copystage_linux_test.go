//go:build linux

package machine

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestStagedCopyScriptsInSh runs the staged copy's scripts with the host's
// sh, as a guest runs them, for the fallback's staged copy in (CopyPart): a stage in /var/tmp; each part's try a file of
// its own, its SHA-256 printed; a try never opening a file that is there; a
// late try's file left in the stage and not unpacked; the kept tries
// unpacked in the order given into the destination, which then holds the
// tar's file whole; and the stage gone.
func TestStagedCopyScriptsInSh(t *testing.T) {
	run := func(stdin io.Reader, text string, args ...string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "sh", append([]string{"-c", text, "sh"}, args...)...) //nolint:gosec // G204: the fallback's own scripts
		cmd.Stdin = stdin
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			err = fmt.Errorf("%w: %s", err, stderr.String())
		}
		return strings.TrimSpace(string(out)), err
	}
	must := func(stdin io.Reader, text string, args ...string) string {
		t.Helper()
		out, err := run(stdin, text, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	buf, content := bigTar(t, 3*1000*1000+17)
	in, err := CopyInStream(t.Context(), buf)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	stream, err := io.ReadAll(in)
	if err != nil {
		t.Fatal(err)
	}
	stage := must(nil, copyStageScript)
	t.Cleanup(func() { _ = os.RemoveAll(stage) })
	if !strings.HasPrefix(stage, "/var/tmp/disco-vm-copy.") {
		t.Fatalf("stage %q", stage)
	}
	const part = 1 << 20
	args := []string{stage, filepath.Join(t.TempDir(), "copy")}
	for i := 0; i*part < len(stream); i++ {
		b := stream[i*part : min(len(stream), (i+1)*part)]
		name := fmt.Sprintf("part.%06d.0", i)
		if i == 1 {
			// A try cut short is left in the stage; the next try writes a
			// file of its own. A try can't open one that is there.
			must(bytes.NewReader(b[:len(b)/2]), copyPartScript, stage, name)
			if _, err := run(bytes.NewReader(b), copyPartScript, stage, name); err == nil {
				t.Fatal("a try opened a file that was there")
			}
			name = fmt.Sprintf("part.%06d.1", i)
		}
		sum := sha256.Sum256(b)
		if got, _, _ := strings.Cut(must(bytes.NewReader(b), copyPartScript, stage, name), " "); got != hex.EncodeToString(sum[:]) {
			t.Fatalf("part %d: SHA-256 %s, want %x", i, got, sum)
		}
		args = append(args, name)
	}
	// Each case below claims the stage, so each gets a copy of it.
	again := func() []string {
		t.Helper()
		dup := must(nil, copyStageScript)
		t.Cleanup(func() { _ = os.RemoveAll(dup) })
		if err := os.CopyFS(dup, os.DirFS(stage)); err != nil {
			t.Fatal(err)
		}
		return append([]string{dup, filepath.Join(t.TempDir(), "copy")}, args[2:]...)
	}
	// A part not in the stage fails the unpack, and the claimed stage goes.
	a := again()
	if _, err := run(nil, copyUnpackScript, append(a, "part.999999.0")...); err == nil || !strings.Contains(err.Error(), "not in the stage") {
		t.Fatalf("an unpack of a part not in the stage: %v", err)
	}
	if left, _ := filepath.Glob(a[0] + "*"); len(left) > 0 {
		t.Fatalf("left after a failed unpack: %v", left)
	}
	// A cat that writes every part but fails is caught by the marker alone.
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "cat"), []byte("#!/bin/sh\n/bin/cat \"$@\"\nexit 1\n"), 0o755); err != nil { //nolint:gosec // G306: the test's own cat, an executable
		t.Fatal(err)
	}
	env := append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	which := exec.CommandContext(t.Context(), "sh", "-c", "command -v cat")
	which.Env = env
	if out, _ := which.Output(); strings.TrimSpace(string(out)) != filepath.Join(bin, "cat") {
		// BusyBox's sh runs its own cat, whatever PATH says.
		t.Logf("sh does not run a cat from PATH (%q): the failed cat is not checked", strings.TrimSpace(string(out)))
	} else {
		a = again()
		cmd := exec.CommandContext(t.Context(), "sh", append([]string{"-c", copyUnpackScript, "sh"}, a...)...) //nolint:gosec // G204: the fallback's own script
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "could not be read") {
			t.Fatalf("an unpack whose cat failed: %v: %s", err, out)
		}
	}
	// A clean claims the stage first: an unpack after it extracts nothing.
	a = again()
	must(nil, copyCleanScript, a[0])
	if _, err := run(nil, copyUnpackScript, a...); err == nil {
		t.Fatal("an unpack after the clean succeeded")
	}
	if _, err := os.Stat(a[1]); !os.IsNotExist(err) {
		t.Fatalf("an unpack after the clean made the destination: %v", err)
	}
	// The unpack claims it first: a clean after it is done.
	must(nil, copyUnpackScript, args...)
	must(nil, copyCleanScript, stage)
	got, err := os.ReadFile(filepath.Join(args[1], "big"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("unpacked %d bytes unlike the %d sent", len(got), len(content))
	}
	if left, _ := filepath.Glob(stage + "*"); len(left) > 0 {
		t.Fatalf("left after the unpack: %v", left)
	}
	// A failed copy's stage is removed by copyCleanScript, and one a day
	// old by the next copy's copyStageScript.
	stage = must(nil, copyStageScript)
	must(nil, copyCleanScript, stage)
	if left, _ := filepath.Glob(stage + "*"); len(left) > 0 {
		t.Fatalf("left after the clean: %v", left)
	}
	old := must(nil, copyStageScript)
	t.Cleanup(func() { _ = os.RemoveAll(old) })
	day := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(old, day, day); err != nil {
		t.Fatal(err)
	}
	stage = must(nil, copyStageScript)
	t.Cleanup(func() { _ = os.RemoveAll(stage) })
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("a day-old stage is still there: %v", err)
	}
}

// bigTar is a tar of one file, big, of size bytes, and those bytes.
func bigTar(t *testing.T, size int) (*bytes.Buffer, []byte) {
	t.Helper()
	content := bytes.Repeat([]byte("0123456789abcdef"), size/16+1)[:size]
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "big", Mode: 0o644, Size: int64(size), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, content
}
