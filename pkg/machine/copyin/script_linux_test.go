//go:build linux

package copyin

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// tools are the sets of tools Script is run with: the host's (GNU's on a
// Linux CI runner), and BusyBox's where busybox is installed
// (pkg/machine/archil/REVIEW.md).
func tools(t *testing.T) map[string]func(dst string) *exec.Cmd {
	t.Helper()
	sets := map[string]func(string) *exec.Cmd{
		"host": func(dst string) *exec.Cmd { return exec.CommandContext(t.Context(), "sh", "-c", Script, "sh", dst) },
	}
	bb, err := exec.LookPath("busybox")
	if err != nil {
		t.Log("no busybox: Script is not run with BusyBox's tools")
		return sets
	}
	bin := t.TempDir()
	for _, tool := range []string{"sh", "tar", "mkdir", "chmod", "rm", "printf", "["} {
		if err := os.Symlink(bb, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	sets["busybox"] = func(dst string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), filepath.Join(bin, "sh"), "-c", Script, "sh", dst) //nolint:gosec // G204: BusyBox's sh, linked by the test
		cmd.Env = []string{"PATH=" + bin}
		return cmd
	}
	return sets
}

// asRoot runs cmd as root in a user namespace of its own, as GNU tar's
// temporary 0700 is root's, and skips the test where none can be made,
// except under CI.
func asRoot(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
		GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
	}
	if err := cmd.Start(); err != nil {
		// CI's Linux runners can make one, so there the test must run.
		if os.Getenv("CI") != "" {
			t.Fatalf("no user namespace to be root in: %v", err)
		}
		t.Skipf("no user namespace to be root in: %v", err)
	}
}

// streamOf is what Stream makes of entries.
func streamOf(t *testing.T, entries []entry) []byte {
	t.Helper()
	s, err := Stream(t.Context(), bytes.NewReader(archive(t, entries)))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b, err := io.ReadAll(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func perm(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
}

// TestACutShortCopyInKeepsADirectorysMode kills Script midway, as Archil's
// kill of a canceled CopyTo does, and checks that a directory the archive
// names and the guest already had keeps its mode (vm#259).
func TestACutShortCopyInKeepsADirectorysMode(t *testing.T) {
	big := string(make([]byte, 1<<20))
	full := streamOf(t, []entry{
		{name: "opt/", mode: 0o700, typ: tar.TypeDir},
		{name: "opt/big", mode: 0o644, body: big},
	})
	// What reaches the guest before the kill: the list, opt/big's header,
	// and the start of its body.
	sent := full[:len(full)-len(big)/2]
	for name, command := range tools(t) {
		t.Run(name, func(t *testing.T) {
			dst := t.TempDir()
			opt := filepath.Join(dst, "opt")
			if err := os.Mkdir(opt, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(opt, 0o755); err != nil {
				t.Fatal(err)
			}
			pr, pw, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer pw.Close()
			cmd := command(dst)
			cmd.Stdin = pr
			asRoot(t, cmd)
			_ = pr.Close()
			go func() { _, _ = pw.Write(sent) }()

			deadline := time.Now().Add(10 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(opt, "big")); err == nil {
					break
				} else if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					t.Fatalf("the copy never reached opt/big: %v", err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			if got := perm(t, opt); got != 0o755 {
				t.Errorf("after a copy cut short, opt is %v, want %v", got, os.FileMode(0o755))
			}
		})
	}
}

// TestScriptExtractsAsAnAgentDoes copies a tree into a guest directory that
// already holds some of it: directories already there keep their modes, new
// ones get the archive's, files and their special bits are the archive's,
// and a file where the archive has a directory is replaced.
func TestScriptExtractsAsAnAgentDoes(t *testing.T) {
	// A tree past one batch of a mode, runs of other modes between, and a
	// parent whose mode its children do not share. Keep read-only directories
	// as leaves because user-namespace root may lack DAC override on the
	// filesystem holding TempDir.
	many := []entry{{name: "tree/", mode: 0o755, typ: tar.TypeDir}}
	modes := map[string]os.FileMode{"tree": 0o755}
	for i := range 600 {
		name, mode := fmt.Sprintf("tree/d%03d", i), os.FileMode(0o755)
		switch {
		case i < 300:
			// Keep the first 300 entries at one mode to cross a batch boundary.
		case i%100 < 3:
			mode = 0o700
		case i%100 == 50:
			mode = 0o500
		}
		many = append(many, entry{name: name + "/", mode: int64(mode), typ: tar.TypeDir})
		modes[name] = mode
		if i >= 300 && i%100 == 2 {
			many = append(many, entry{name: name + "/sub/", mode: 0o750, typ: tar.TypeDir})
			modes[name+"/sub"] = 0o750
		}
	}
	in := streamOf(t, append([]entry{
		{name: "./", mode: 0o700, typ: tar.TypeDir},
		{name: "opt/", mode: 0o700, typ: tar.TypeDir},
		{name: "opt/tool", mode: 0o4755, body: "tool"},
		{name: "opt/old", mode: 0o600, body: "new"},
		{name: "srv/", mode: 0o2750, typ: tar.TypeDir},
		{name: "srv/private/", mode: 0o700, typ: tar.TypeDir},
		{name: "srv/private/key", mode: 0o600, body: "key"},
		{name: "empty/", mode: 0o555, typ: tar.TypeDir},
		{name: "a\nb/", mode: 0o750, typ: tar.TypeDir},
		{name: "a\nb/c", mode: 0o644, body: "c"},
		{name: `back\slash/`, mode: 0o700, typ: tar.TypeDir},
		{name: "-x/", mode: 0o711, typ: tar.TypeDir},
		{name: "was-a-file/", mode: 0o755, typ: tar.TypeDir},
		{name: "link", mode: 0o777, typ: tar.TypeSymlink, link: "opt/tool"},
	}, many...))
	for name, command := range tools(t) {
		t.Run(name, func(t *testing.T) {
			dst := t.TempDir()
			t.Cleanup(func() { // TempDir's removal can't enter a 0500 directory
				_ = filepath.WalkDir(dst, func(p string, d fs.DirEntry, err error) error {
					if err == nil && d.IsDir() {
						_ = os.Chmod(p, 0o700) //nolint:gosec // G122: the test's own temporary tree
					}
					return nil
				})
			})
			if err := os.Chmod(dst, 0o751); err != nil {
				t.Fatal(err)
			}
			opt := filepath.Join(dst, "opt")
			if err := os.Mkdir(opt, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(opt, 0o775|os.ModeSticky); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(opt, "old"), []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dst, "was-a-file"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := command(dst)
			cmd.Stdin = bytes.NewReader(in)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			asRoot(t, cmd)
			if err := cmd.Wait(); err != nil {
				t.Fatalf("%v: %s", err, stderr.Bytes())
			}
			want := map[string]os.FileMode{
				"":                0o751,
				"opt":             0o775 | os.ModeSticky,
				"opt/tool":        0o755 | os.ModeSetuid,
				"opt/old":         0o600,
				"srv":             0o750 | os.ModeSetgid,
				"srv/private":     0o700,
				"srv/private/key": 0o600,
				"empty":           0o555,
				"a\nb":            0o750,
				"a\nb/c":          0o644,
				`back\slash`:      0o700,
				"-x":              0o711,
				"was-a-file":      0o755,
			}
			maps.Copy(want, modes)
			for p, want := range want {
				if got := perm(t, filepath.Join(dst, p)); got != want {
					t.Errorf("%q is %v, want %v", p, got, want)
				}
			}
			if b, err := os.ReadFile(filepath.Join(opt, "old")); err != nil || string(b) != "new" {
				t.Errorf("opt/old is %q (%v), want the archive's", b, err)
			}
			if fi, err := os.Stat(filepath.Join(dst, "was-a-file")); err != nil || !fi.IsDir() {
				t.Errorf("was-a-file is not a directory: %v", err)
			}
			if l, err := os.Readlink(filepath.Join(dst, "link")); err != nil || l != "opt/tool" {
				t.Errorf("link is %q (%v)", l, err)
			}
		})
	}
}
