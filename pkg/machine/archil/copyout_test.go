package archil

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// TestCopyOutScriptFailsOnARead runs copyOutScript itself with a dd that
// fails: it ends with an error and announces no chunk, where it once sent
// a short chunk the host took for the last, and so a whole tar.
func TestCopyOutScriptFailsOnARead(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the script reads /proc/self/fd")
	}
	src := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(path string) (string, string, error) {
		cmd := exec.CommandContext(t.Context(), "sh", "-c", copyOutScript, "sh", src)
		cmd.Env = append(os.Environ(), "PATH="+path)
		cmd.Stdin = strings.NewReader(strconv.Itoa(copyChunk) + "\n")
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err := cmd.Run()
		return out.String(), errOut.String(), err
	}
	out, _, err := run(os.Getenv("PATH"))
	if err != nil || !strings.HasPrefix(out, "R") || !strings.Contains(out, "\n") {
		t.Fatalf("the script with a working dd: %q, %v", out, err)
	}
	shim := t.TempDir()
	if err := os.WriteFile(filepath.Join(shim, "dd"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil { //nolint:gosec // G306: the shim must run
		t.Fatal(err)
	}
	out, errOut, err := run(shim + string(os.PathListSeparator) + os.Getenv("PATH"))
	if err == nil {
		t.Fatalf("the script with a dd that fails succeeded: %q", out)
	}
	if out != "R" {
		t.Fatalf("the script with a dd that fails sent %q, want R and no chunk", out)
	}
	if !strings.Contains(errOut, "reading the tar failed") {
		t.Fatalf("stderr %q, want the read's failure", errOut)
	}
}
