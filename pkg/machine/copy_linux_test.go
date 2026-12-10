//go:build linux

package machine_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// busyboxTools are the tools the scripts run, linked to BusyBox.
var busyboxTools = []string{"sh", "tar", "mkdir", "chmod", "rm", "printf", "[", "mktemp", "dd", "wc", "cat", "dirname", "basename"}

// tools are the sets of tools a script is run with: the host's (GNU's on a
// Linux CI runner), and BusyBox's where busybox is installed
// (pkg/machine/archil/REVIEW.md). Each runs script with arg as $1.
func tools(t *testing.T, script string) map[string]func(arg string) *exec.Cmd {
	t.Helper()
	sets := map[string]func(string) *exec.Cmd{
		"host": func(arg string) *exec.Cmd { return exec.CommandContext(t.Context(), "sh", "-c", script, "sh", arg) },
	}
	bin := busyboxBin(t)
	if bin == "" {
		return sets
	}
	sets["busybox"] = func(arg string) *exec.Cmd {
		cmd := exec.CommandContext(t.Context(), filepath.Join(bin, "sh"), "-c", script, "sh", arg) //nolint:gosec // G204: BusyBox's sh, linked by the test
		cmd.Env = []string{"PATH=" + bin}
		return cmd
	}
	return sets
}

// busyboxBin is a directory of busyboxTools linked to BusyBox, or empty
// where busybox is not installed.
func busyboxBin(t *testing.T) string {
	t.Helper()
	bb, err := exec.LookPath("busybox")
	if err != nil {
		t.Log("no busybox: the scripts are not run with BusyBox's tools")
		return ""
	}
	bin := t.TempDir()
	for _, tool := range busyboxTools {
		if err := os.Symlink(bb, filepath.Join(bin, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return bin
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

// streamOf is what CopyInStream makes of entries.
func streamOf(t *testing.T, entries []entry) []byte {
	t.Helper()
	s, err := machine.CopyInStream(t.Context(), bytes.NewReader(archive(t, entries)))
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

// TestACutShortCopyInKeepsADirectorysMode kills CopyInScript midway, as Archil's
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
	for name, command := range tools(t, machine.CopyInScript) {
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
	for name, command := range tools(t, machine.CopyInScript) {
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

// shGuest is a guest whose Exec runs its argv on this host, with PATH, when
// set, as its only search path: the fallback's scripts run in it as they
// would in a Linux guest, as this host's user.
type shGuest struct {
	machine.Guest
	path string
	// started is each process Exec started.
	started chan *shProcess
}

func (g shGuest) Exec(_ context.Context, req machine.ExecRequest) (machine.Process, error) {
	argv := req.Argv
	if g.path != "" && argv[0] == "sh" {
		argv = append([]string{filepath.Join(g.path, "sh")}, argv[1:]...)
	}
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec,noctx // G204: the fallback's own scripts; the process outlives ctx, as an Exec's does
	if g.path != "" {
		cmd.Env = []string{"PATH=" + g.path}
	}
	p := &shProcess{cmd: cmd}
	var err error
	if p.stdin, err = cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if p.stdout, err = cmd.StdoutPipe(); err != nil {
		return nil, err
	}
	if p.stderr, err = cmd.StderrPipe(); err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if g.started != nil {
		g.started <- p
	}
	return p, nil
}

type shProcess struct {
	cmd               *exec.Cmd
	stdin             io.WriteCloser
	stdout, stderr    io.Reader
	exited, wasKilled atomic.Bool
	closeOnce         sync.Once
}

func (p *shProcess) Write(b []byte) (int, error) { return p.stdin.Write(b) }
func (p *shProcess) CloseStdin() error           { return p.stdin.Close() }

func (p *shProcess) Wait(stdout, stderr io.Writer) (int, error) {
	var wg sync.WaitGroup
	wg.Go(func() { _, _ = io.Copy(stdout, p.stdout) })
	wg.Go(func() { _, _ = io.Copy(stderr, p.stderr) })
	wg.Wait()
	err := p.cmd.Wait()
	p.exited.Store(true)
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode(), nil
	}
	return 0, err
}

func (p *shProcess) Close() error {
	p.closeOnce.Do(func() {
		if !p.exited.Load() {
			p.wasKilled.Store(true)
			_ = p.cmd.Process.Kill()
		}
	})
	return nil
}

// tree is a tar of a directory with a file, a link, and a file of size
// bytes, each of its own mode.
func tree(t *testing.T, size int) ([]byte, []byte) {
	t.Helper()
	big := bytes.Repeat([]byte("0123456789abcdef"), size/16+1)[:size]
	return archive(t, []entry{
		{name: "tree/", mode: 0o750, typ: tar.TypeDir},
		{name: "tree/secret", mode: 0o640, body: "secret"},
		{name: "tree/link", mode: 0o777, typ: tar.TypeSymlink, link: "secret"},
		{name: "tree/big", mode: 0o644, body: string(big)},
	}), big
}

// guests are the shGuests the fallback is run in: the host's tools, and
// BusyBox's where it is installed.
func guests(t *testing.T) map[string]shGuest {
	t.Helper()
	gs := map[string]shGuest{"host": {}}
	if bin := busyboxBin(t); bin != "" {
		gs["busybox"] = shGuest{path: bin}
	}
	return gs
}

// TestTheFallbackCopiesARoundTrip copies a tree in and out over a guest's
// Exec, as a driver without Capabilities.Copy is copied for: modes, a link,
// and a file of several chunks come back as they went in.
func TestTheFallbackCopiesARoundTrip(t *testing.T) {
	for name, g := range guests(t) {
		t.Run(name, func(t *testing.T) {
			in, big := tree(t, 2*machine.CopyChunk+100)
			dir := filepath.Join(t.TempDir(), "made", "here")
			if err := machine.CopyTo(t.Context(), machine.Capabilities{}, g, dir, bytes.NewReader(in)); err != nil {
				t.Fatal(err)
			}
			rc, err := machine.CopyFrom(t.Context(), machine.Capabilities{}, g, filepath.Join(dir, "tree"))
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			tr := tar.NewReader(rc)
			got := map[string]string{}
			for {
				h, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(tr)
				if err != nil {
					t.Fatal(err)
				}
				got[strings.TrimSuffix(h.Name, "/")] = fmt.Sprintf("%o %s %d", h.Mode&0o7777, h.Linkname, len(body))
				if h.Name == "tree/big" && !bytes.Equal(body, big) {
					t.Error("tree/big came back changed")
				}
			}
			want := map[string]string{
				"tree":        "750  0",
				"tree/secret": "640  6",
				"tree/link":   "777 secret 0",
				"tree/big":    fmt.Sprintf("644  %d", len(big)),
			}
			if !maps.Equal(got, want) {
				t.Errorf("copied out %v, want %v", got, want)
			}
			if rc, err := machine.CopyFrom(t.Context(), machine.Capabilities{}, g, filepath.Join(dir, "missing")); err == nil || !strings.Contains(err.Error(), "no such file") {
				if err == nil {
					_ = rc.Close()
				}
				t.Errorf("a copy out of a missing path: %v, want the guest's error", err)
			}
		})
	}
}

// TestTheFallbackNamesMissingTools runs the fallback in a guest with sh and
// nothing else: both copies fail with ErrUnsupported, naming the tools,
// before they change anything.
func TestTheFallbackNamesMissingTools(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip(err)
	}
	bin := t.TempDir()
	if err := os.Symlink(sh, filepath.Join(bin, "sh")); err != nil {
		t.Fatal(err)
	}
	g := shGuest{path: bin}
	in, _ := tree(t, 10)
	dir := filepath.Join(t.TempDir(), "never")
	err = machine.CopyTo(t.Context(), machine.Capabilities{}, g, dir, bytes.NewReader(in))
	if !errors.Is(err, machine.ErrUnsupported) || !strings.Contains(err.Error(), "tar mkdir chmod rm") {
		t.Errorf("a copy in without tar: %v, want ErrUnsupported naming the tools", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a copy in without its tools made %s: %v", dir, err)
	}
	_, err = machine.CopyFrom(t.Context(), machine.Capabilities{}, g, bin)
	if !errors.Is(err, machine.ErrUnsupported) || !strings.Contains(err.Error(), "dd") {
		t.Errorf("a copy out without dd: %v, want ErrUnsupported naming the tools", err)
	}
}

// TestTheFallbackCanceledMidwayKillsItsProcess cancels a copy out after its
// first chunk: the stream fails with the context's error, and the process
// is killed rather than left to send the rest.
func TestTheFallbackCanceledMidwayKillsItsProcess(t *testing.T) {
	in, _ := tree(t, 16*machine.CopyChunk)
	dir := t.TempDir()
	g := shGuest{}
	if err := machine.CopyTo(t.Context(), machine.Capabilities{}, g, dir, bytes.NewReader(in)); err != nil {
		t.Fatal(err)
	}
	g.started = make(chan *shProcess, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rc, err := machine.CopyFrom(ctx, machine.Capabilities{}, g, filepath.Join(dir, "tree"))
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	p := <-g.started
	if _, err := io.ReadFull(rc, make([]byte, machine.CopyChunk)); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := io.Copy(io.Discard, rc); !errors.Is(err, context.Canceled) {
		t.Errorf("a copy canceled midway ended with %v, want the context's error", err)
	}
	if !p.wasKilled.Load() {
		t.Error("a copy canceled midway did not kill its process")
	}
}

// TestCopyOutScriptFailsOnARead runs CopyOutScript with a dd that fails: it
// ends with an error and announces no chunk, where it once sent a short
// chunk the host took for the last, and so a whole tar.
func TestCopyOutScriptFailsOnARead(t *testing.T) {
	src := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(path string) (string, string, error) {
		cmd := exec.CommandContext(t.Context(), "sh", "-c", machine.CopyOutScript, "sh", src) //nolint:gosec // G204: the script under test
		cmd.Env = append(os.Environ(), "PATH="+path)
		cmd.Stdin = strings.NewReader(strconv.Itoa(machine.CopyChunk) + "\n")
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
