//go:build linux

package e2e

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/discobox-ai/vm/pkg/machine/libkrun"
)

// TestPinnedRuntime boots a VM through the command line from libkrun's
// published runtime, as a user with no runtime directory configured does: in
// an empty root, so the first run pulls libkrun.DefaultRuntime by its digest,
// and the VM's launcher runs from that pull. It runs where
// $DISCO_VM_KRUN_RUNTIME is unset (go tool task test:libkrun:pinned), since
// a runtime directory takes the place of the pinned one, and a krun/v*
// release boots its new build before that build is pinned.
func TestPinnedRuntime(t *testing.T) {
	if tg.driver != "libkrun" {
		t.Skip("the pinned runtime is libkrun's")
	}
	if os.Getenv("DISCO_VM_KRUN_RUNTIME") != "" {
		t.Skip("$DISCO_VM_KRUN_RUNTIME names a runtime directory in place of the pinned one")
	}
	pinned, err := name.NewDigest(libkrun.DefaultRuntime, name.StrictValidation)
	if err != nil {
		t.Fatalf("DefaultRuntime %q is not a digest reference: %v", libkrun.DefaultRuntime, err)
	}
	hex := strings.TrimPrefix(pinned.DigestStr(), "sha256:")

	// An empty root and the command line's own agent; whatever the caller's
	// environment names in place of the defaults is cleared, the base too
	// when the target's is the default ($DISCO_VM_LIBKRUN_BASE=default).
	e := env{t: t, root: t.TempDir(), extra: []string{"DISCO_VM_KRUN_RUNTIME=", "DISCO_VM_AGENT=", "DISCO_VM_POOL_HOST="}}
	if tg.base == "" {
		e.extra = append(e.extra, "DISCO_VM_BASE=")
	}
	t.Cleanup(e.release)
	e.ok("run", "pinned")

	var pulled []string
	_ = filepath.WalkDir(e.root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() && filepath.Base(filepath.Dir(path)) == "runtime" && filepath.Base(filepath.Dir(filepath.Dir(path))) == "libkrun" {
			pulled = append(pulled, path)
			return fs.SkipDir
		}
		return nil
	})
	if len(pulled) != 1 || filepath.Base(pulled[0]) != hex {
		t.Fatalf("pulled %v into the empty root, want the one runtime %s", pulled, pinned.DigestStr())
	}
	t.Logf("pulled %s into %s", libkrun.DefaultRuntime, pulled[0])

	launcher := filepath.Join(pulled[0], "bin", "krun-launch")
	procs, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	running := false
	for _, proc := range procs {
		cmdline, err := os.ReadFile(proc) //nolint:gosec // G304: a process's command line under /proc
		if err == nil && bytes.Contains(cmdline, []byte(launcher+"\x00")) {
			running = true
			t.Logf("launcher %s: %s", filepath.Dir(proc), strings.ReplaceAll(strings.TrimRight(string(cmdline), "\x00"), "\x00", " "))
		}
	}
	if !running {
		t.Fatalf("no launcher runs from the pulled runtime (%s)", launcher)
	}

	out := e.ok("exec", "pinned", "--", "sh", "-c", `uname -sr; . /etc/os-release; echo "$PRETTY_NAME"`)
	mustContain(t, out, "Linux")
	t.Logf("in the guest:\n%s", out)
	e.ok("rm", "-f", "pinned")
}
