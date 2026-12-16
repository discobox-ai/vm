//go:build linux

package execcopy_test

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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/internal/execcopy"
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

// streamOf is what CopyInScript reads for entries: Filter's list, then its
// tar.
func streamOf(t *testing.T, entries []entry) []byte {
	t.Helper()
	var files, list bytes.Buffer
	if err := execcopy.Filter(t.Context(), bytes.NewReader(archive(t, entries)), &files, &list); err != nil {
		t.Fatal(err)
	}
	return append(list.Bytes(), files.Bytes()...)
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
	for name, command := range tools(t, execcopy.CopyInScript) {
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
	for name, command := range tools(t, execcopy.CopyInScript) {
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
// set, as its only search path: the copy's scripts run in it as they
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
	cmd := exec.Command(argv[0], argv[1:]...) //nolint:gosec,noctx // G204: the copy's own scripts; the process outlives ctx, as an Exec's does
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

// guests are the shGuests the copy is run in: the host's tools, and
// BusyBox's where it is installed.
func guests(t *testing.T) map[string]shGuest {
	t.Helper()
	gs := map[string]shGuest{"host": {}}
	if bin := busyboxBin(t); bin != "" {
		gs["busybox"] = shGuest{path: bin}
	}
	return gs
}

// TestTheExecCopyCopiesARoundTrip copies a tree in and out over a guest's
// Exec, as a driver with no file-copy API does: modes, a link,
// and a file of several chunks come back as they went in.
func TestTheExecCopyCopiesARoundTrip(t *testing.T) {
	for name, g := range guests(t) {
		t.Run(name, func(t *testing.T) {
			in, big := tree(t, 2*execcopy.CopyChunk+100)
			dir := filepath.Join(t.TempDir(), "made", "here")
			if err := execcopy.CopyTo(t.Context(), g, dir, bytes.NewReader(in)); err != nil {
				t.Fatal(err)
			}
			rc, err := execcopy.CopyFrom(t.Context(), g, filepath.Join(dir, "tree"))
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
			if rc, err := execcopy.CopyFrom(t.Context(), g, filepath.Join(dir, "missing")); err == nil || !strings.Contains(err.Error(), "no such file") {
				if err == nil {
					_ = rc.Close()
				}
				t.Errorf("a copy out of a missing path: %v, want the guest's error", err)
			}
		})
	}
}

// TestTheExecCopyNamesMissingTools runs a copy in a guest with sh and
// nothing else: both copies fail with ErrUnsupported, naming the tools,
// before they change anything.
func TestTheExecCopyNamesMissingTools(t *testing.T) {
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
	err = execcopy.CopyTo(t.Context(), g, dir, bytes.NewReader(in))
	if !errors.Is(err, machine.ErrUnsupported) || !strings.Contains(err.Error(), "tar mkdir chmod rm") {
		t.Errorf("a copy in without tar: %v, want ErrUnsupported naming the tools", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a copy in without its tools made %s: %v", dir, err)
	}
	_, err = execcopy.CopyFrom(t.Context(), g, bin)
	if !errors.Is(err, machine.ErrUnsupported) || !strings.Contains(err.Error(), "dd") {
		t.Errorf("a copy out without dd: %v, want ErrUnsupported naming the tools", err)
	}
}

// TestTheExecCopyCanceledMidwayKillsItsProcess cancels a copy out after its
// first chunk: the stream fails with the context's error, and the process
// is killed rather than left to send the rest.
func TestTheExecCopyCanceledMidwayKillsItsProcess(t *testing.T) {
	in, _ := tree(t, 16*execcopy.CopyChunk)
	dir := t.TempDir()
	g := shGuest{}
	if err := execcopy.CopyTo(t.Context(), g, dir, bytes.NewReader(in)); err != nil {
		t.Fatal(err)
	}
	g.started = make(chan *shProcess, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rc, err := execcopy.CopyFrom(ctx, g, filepath.Join(dir, "tree"))
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	p := <-g.started
	if _, err := io.ReadFull(rc, make([]byte, execcopy.CopyChunk)); err != nil {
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
		cmd := exec.CommandContext(t.Context(), "sh", "-c", execcopy.CopyOutScript, "sh", src) //nolint:gosec // G204: the script under test
		cmd.Env = append(os.Environ(), "PATH="+path)
		cmd.Stdin = strings.NewReader(strconv.Itoa(execcopy.CopyChunk) + "\n")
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

// flakyGuest is a shGuest that records the processes a copy starts
// and can fail a staged copy's part writes as Daytona's toolbox does on a
// 502: the write takes some of the part, then fails with ErrUnavailable and
// the process fails with it.
type flakyGuest struct {
	shGuest
	mu sync.Mutex
	// fail says whether the try'th write (from 0) of part i fails, and
	// with what error.
	fail func(i, try int) error
	// tries counts each part's writes; stages is every stage a script was
	// given; execs counts every process.
	tries  map[int]int
	stages map[string]bool
	execs  int
	// failStart says whether the try'th start (from 0) of the unpack, or of
	// the clean, fails before it runs, as a start Daytona's gateway
	// answered 502 does; unpacks and cleans count them.
	failStart       func(script string, try int) error
	unpacks, cleans int
	// unpack is the last unpack's request.
	unpack machine.ExecRequest
	// hold makes the unpack mark the stage it claimed (held) and wait
	// there until its process is killed.
	hold bool
}

func (g *flakyGuest) Exec(ctx context.Context, req machine.ExecRequest) (machine.Process, error) {
	g.mu.Lock()
	g.execs++
	var failWith error
	if len(req.Argv) >= 6 && strings.HasPrefix(req.Argv[5], "part.") {
		var i, try int
		if _, err := fmt.Sscanf(req.Argv[5], "part.%06d.%d", &i, &try); err != nil {
			g.mu.Unlock()
			return nil, err
		}
		if g.tries == nil {
			g.tries = map[int]int{}
		}
		if g.tries[i] != try {
			g.mu.Unlock()
			return nil, fmt.Errorf("part %d's try %d came after %d tries", i, try, g.tries[i])
		}
		g.tries[i]++
		if g.fail != nil {
			failWith = g.fail(i, try)
		}
	}
	if len(req.Argv) >= 5 && strings.HasPrefix(req.Argv[4], "/var/tmp/disco-vm-copy.") {
		if g.stages == nil {
			g.stages = map[string]bool{}
		}
		g.stages[strings.TrimSuffix(req.Argv[4], ".unpack")] = true
	}
	if len(req.Argv) >= 3 {
		var try int
		script := req.Argv[2]
		switch script {
		case execcopy.CopyUnpackScript:
			try = g.unpacks
			g.unpacks++
			g.unpack = req
			if g.hold {
				// It marks the claimed stage, then waits to be killed.
				req.Argv = slices.Clone(req.Argv)
				req.Argv[2] = strings.Replace(req.Argv[2], "s=$s.unpack\n", "s=$s.unpack\n: > \"$s/held\"\nsleep 5\n", 1)
			}
		case execcopy.CopyCleanScript:
			try = g.cleans
			g.cleans++
		}
		if g.failStart != nil && (script == execcopy.CopyUnpackScript || script == execcopy.CopyCleanScript) {
			if err := g.failStart(script, try); err != nil {
				g.mu.Unlock()
				return nil, err
			}
		}
	}
	g.mu.Unlock()
	p, err := g.shGuest.Exec(ctx, req)
	if err != nil || failWith == nil {
		return p, err
	}
	return &failingWrite{Process: p, err: failWith}, nil
}

// failingWrite passes on half of its first write, then fails every write
// with err, and its Wait kills the process and fails with err.
type failingWrite struct {
	machine.Process
	err    error
	failed bool
}

func (f *failingWrite) Write(b []byte) (int, error) {
	if !f.failed {
		f.failed = true
		_, _ = f.Process.Write(b[:len(b)/2])
	}
	return 0, f.err
}

func (f *failingWrite) Wait(stdout, stderr io.Writer) (int, error) {
	_ = f.Close()
	_, _ = f.Process.Wait(stdout, stderr)
	return -1, f.err
}

// errUnavailable is a write Daytona's gateway answered 502.
var errUnavailable = fmt.Errorf("toolbox: 502 Bad Gateway: %w", machine.ErrUnavailable)

// leftStages fails t for any stage g saw that is still in /var/tmp.
func leftStages(t *testing.T, g *flakyGuest) {
	t.Helper()
	if len(g.stages) == 0 {
		t.Error("the copy used no stage")
	}
	for s := range g.stages {
		for _, p := range []string{s, s + ".unpack", s + ".clean"} {
			if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the copy left %s (%v)", p, err)
			}
		}
	}
}

// copiedBig fails t unless dir holds the tree's big file as big.
func copiedBig(t *testing.T, dir string, big []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, "tree", "big"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, big) {
		t.Errorf("tree/big came in as %d bytes, want the %d sent", len(got), len(big))
	}
	if b, err := os.ReadFile(filepath.Join(dir, "tree", "secret")); err != nil || string(b) != "secret" {
		t.Errorf("tree/secret came in as %q (%v)", b, err)
	}
}

// TestTheExecCopyStagesALargeCopy copies in a tree larger than two parts:
// it is staged in four parts, three of the tar and one of the list, each
// written by a process of its own, comes
// in whole, and leaves no stage. A copy of at most a part is one process.
func TestTheExecCopyStagesALargeCopy(t *testing.T) {
	for name, sg := range guests(t) {
		t.Run(name, func(t *testing.T) {
			g := &flakyGuest{shGuest: sg}
			in, big := tree(t, 2*execcopy.CopyPart+100)
			dir := filepath.Join(t.TempDir(), "made")
			if err := execcopy.CopyTo(t.Context(), g, dir, bytes.NewReader(in)); err != nil {
				t.Fatal(err)
			}
			copiedBig(t, dir, big)
			if want := map[int]int{0: 1, 1: 1, 2: 1, 3: 1}; !maps.Equal(g.tries, want) {
				t.Errorf("parts written %v, want %v", g.tries, want)
			}
			leftStages(t, g)

			small := &flakyGuest{shGuest: sg}
			in, big = tree(t, execcopy.CopyPart/2)
			dir = filepath.Join(t.TempDir(), "small")
			if err := execcopy.CopyTo(t.Context(), small, dir, bytes.NewReader(in)); err != nil {
				t.Fatal(err)
			}
			copiedBig(t, dir, big)
			if small.execs != 1 || len(small.tries) != 0 {
				t.Errorf("a copy within a part ran %d processes and %d parts, want one process", small.execs, len(small.tries))
			}
		})
	}
}

// TestTheExecCopyWritesAPartAgainAfterAnUnavailableWrite fails part 1's
// first write with ErrUnavailable, as one 502 in a Daytona copy once failed
// it whole: the part is written again to a new file, the half the failed try
// left in the stage is never unpacked, and the copy comes in whole.
func TestTheExecCopyWritesAPartAgainAfterAnUnavailableWrite(t *testing.T) {
	for name, sg := range guests(t) {
		t.Run(name, func(t *testing.T) {
			g := &flakyGuest{shGuest: sg, fail: func(i, try int) error {
				if i == 1 && try == 0 {
					return errUnavailable
				}
				return nil
			}}
			in, big := tree(t, 2*execcopy.CopyPart+100)
			dir := filepath.Join(t.TempDir(), "made")
			if err := execcopy.CopyTo(t.Context(), g, dir, bytes.NewReader(in)); err != nil {
				t.Fatal(err)
			}
			copiedBig(t, dir, big)
			if want := map[int]int{0: 1, 1: 2, 2: 1, 3: 1}; !maps.Equal(g.tries, want) {
				t.Errorf("parts written %v, want %v", g.tries, want)
			}
			leftStages(t, g)
		})
	}
}

// TestTheExecCopyFailedMidStreamLeavesNothing fails the caller's stream, as
// a read error and as a cut-off tar, after parts of it are staged: the copy
// fails, nothing is unpacked, the destination is not made, and no stage is
// left.
func TestTheExecCopyFailedMidStreamLeavesNothing(t *testing.T) {
	broken := errors.New("the source broke")
	for name, sg := range guests(t) {
		t.Run(name, func(t *testing.T) {
			in, _ := tree(t, 3*execcopy.CopyPart)
			cut := in[:2*execcopy.CopyPart+execcopy.CopyPart/2]
			for how, c := range map[string]struct {
				r    io.Reader
				want error
			}{
				"read error": {io.MultiReader(bytes.NewReader(cut), iotest.ErrReader(broken)), broken},
				"cut off":    {bytes.NewReader(cut), io.ErrUnexpectedEOF},
			} {
				g := &flakyGuest{shGuest: sg}
				dir := filepath.Join(t.TempDir(), "made")
				if err := execcopy.CopyTo(t.Context(), g, dir, c.r); !errors.Is(err, c.want) {
					t.Errorf("%s: %v, want %v", how, err, c.want)
				}
				if len(g.tries) == 0 || g.unpacks != 0 {
					t.Errorf("%s: %d parts staged and %d unpacks, want parts and no unpack", how, len(g.tries), g.unpacks)
				}
				if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s: the destination was made (%v)", how, err)
				}
				leftStages(t, g)
			}
		})
	}
}

// TestTheExecCopyStopsTryingAPart fails a part's every write: with
// ErrUnavailable it is tried four times, with any other error once. Either
// way the copy fails with that error, makes no directory, and removes its
// stage.
func TestTheExecCopyStopsTryingAPart(t *testing.T) {
	other := errors.New("toolbox: 400 Bad Request")
	for name, failWith := range map[string]error{"unavailable": errUnavailable, "other": other} {
		t.Run(name, func(t *testing.T) {
			g := &flakyGuest{fail: func(i, _ int) error {
				if i == 1 {
					return failWith
				}
				return nil
			}}
			in, _ := tree(t, 2*execcopy.CopyPart+100)
			dir := filepath.Join(t.TempDir(), "never")
			err := execcopy.CopyTo(t.Context(), g, dir, bytes.NewReader(in))
			if !errors.Is(err, failWith) {
				t.Fatalf("the copy failed with %v, want %v", err, failWith)
			}
			want := 1
			if errors.Is(failWith, machine.ErrUnavailable) {
				want = 4
			}
			if g.tries[1] != want || g.tries[2] != 0 {
				t.Errorf("parts written %v, want part 1 %d times and no part 2", g.tries, want)
			}
			if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a failed copy made %s: %v", dir, err)
			}
			leftStages(t, g)
		})
	}
}

// TestTheExecCopyTriesTheUnpackAgain fails the unpack's first start with
// ErrUnavailable, as a 502 from Daytona's gateway on the last call of a
// copy: the unpack is started again and the copy comes in whole, where
// one 502 there used to throw away a copy already uploaded.
func TestTheExecCopyTriesTheUnpackAgain(t *testing.T) {
	for name, sg := range guests(t) {
		t.Run(name, func(t *testing.T) {
			g := &flakyGuest{shGuest: sg, failStart: func(script string, try int) error {
				if script == execcopy.CopyUnpackScript && try == 0 {
					return errUnavailable
				}
				return nil
			}}
			in, big := tree(t, 2*execcopy.CopyPart+100)
			dir := filepath.Join(t.TempDir(), "made")
			if err := execcopy.CopyTo(t.Context(), g, dir, bytes.NewReader(in)); err != nil {
				t.Fatal(err)
			}
			copiedBig(t, dir, big)
			if g.unpacks != 2 || g.cleans != 0 {
				t.Errorf("%d unpacks and %d cleans, want 2 and none", g.unpacks, g.cleans)
			}
			leftStages(t, g)
		})
	}
}

// TestTheExecCopyKeepsALostUnpacksOutcomeUnknown: an unpack that ran, and
// whose start was then reported unavailable, leaves a retry no stage to
// claim. The copy is unavailable, its outcome unknown, not failed.
func TestTheExecCopyKeepsALostUnpacksOutcomeUnknown(t *testing.T) {
	for name, sg := range guests(t) {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "made")
			in, big := tree(t, 2*execcopy.CopyPart+100)
			g := &flakyGuest{shGuest: sg}
			g.failStart = func(script string, try int) error {
				if script != execcopy.CopyUnpackScript || try != 0 {
					return nil
				}
				// The first unpack runs, though its caller never hears.
				p, err := sg.Exec(t.Context(), g.unpack)
				if err != nil {
					t.Fatal(err)
				}
				_ = p.CloseStdin()
				if code, err := p.Wait(io.Discard, io.Discard); code != 0 || err != nil {
					t.Fatalf("the lost unpack: %d, %v", code, err)
				}
				_ = p.Close()
				return errUnavailable
			}
			err := execcopy.CopyTo(t.Context(), g, dir, bytes.NewReader(in))
			if !errors.Is(err, machine.ErrUnavailable) {
				t.Fatalf("a copy whose unpack was lost: %v, want ErrUnavailable", err)
			}
			copiedBig(t, dir, big)
			if g.unpacks != 2 {
				t.Errorf("%d unpacks, want 2", g.unpacks)
			}
			leftStages(t, g)
		})
	}
}

// TestTheExecCopyKeepsALostUnpackUnknownThroughAFailedRetry: the retry's own
// call failing, for another reason, says nothing of the lost unpack. One
// whose script runs and fails does: the lost one never claimed the stage.
func TestTheExecCopyKeepsALostUnpackUnknownThroughAFailedRetry(t *testing.T) {
	refused := errors.New("connection refused")
	for name, sg := range guests(t) {
		t.Run(name, func(t *testing.T) {
			in, _ := tree(t, 2*execcopy.CopyPart+100)
			unpacks := func(retry error) func(string, int) error {
				return func(script string, try int) error {
					switch {
					case script != execcopy.CopyUnpackScript:
						return nil
					case try == 0:
						return errUnavailable
					}
					return retry
				}
			}
			g := &flakyGuest{shGuest: sg, failStart: unpacks(refused)}
			err := execcopy.CopyTo(t.Context(), g, filepath.Join(t.TempDir(), "made"), bytes.NewReader(in))
			if !errors.Is(err, machine.ErrUnavailable) || !errors.Is(err, refused) || g.unpacks != 2 {
				t.Errorf("a retry refused: %v after %d unpacks, want ErrUnavailable and the refusal after 2", err, g.unpacks)
			}
			// A directory that is a file, which the unpack fails on.
			file := filepath.Join(t.TempDir(), "file")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			g = &flakyGuest{shGuest: sg, failStart: unpacks(nil)}
			err = execcopy.CopyTo(t.Context(), g, file, bytes.NewReader(in))
			if err == nil || errors.Is(err, machine.ErrUnavailable) {
				t.Errorf("a retry whose unpack failed: %v, want that failure alone", err)
			}
		})
	}
}

// TestTheExecCopyLeavesALostUnpacksStage cancels a copy while its second
// unpack runs, the first lost: the first may still be reading the claimed
// stage, so the clean leaves it.
func TestTheExecCopyLeavesALostUnpacksStage(t *testing.T) {
	for name, sg := range guests(t) {
		t.Run(name, func(t *testing.T) {
			g := &flakyGuest{shGuest: sg, hold: true, failStart: func(script string, try int) error {
				if script == execcopy.CopyUnpackScript && try == 0 {
					return errUnavailable
				}
				return nil
			}}
			in, _ := tree(t, 2*execcopy.CopyPart+100)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				for ctx.Err() == nil {
					g.mu.Lock()
					stages := slices.Collect(maps.Keys(g.stages))
					g.mu.Unlock()
					for _, s := range stages {
						if _, err := os.Stat(s + ".unpack/held"); err == nil {
							cancel()
							return
						}
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
			err := execcopy.CopyTo(ctx, g, filepath.Join(t.TempDir(), "made"), bytes.NewReader(in))
			if !errors.Is(err, context.Canceled) || !errors.Is(err, machine.ErrUnavailable) {
				t.Fatalf("a copy canceled after a lost unpack: %v, want canceled and ErrUnavailable", err)
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			for s := range g.stages {
				if _, err := os.Stat(s + ".unpack"); err != nil {
					t.Errorf("the claimed stage: %v, want it left", err)
				}
				_ = os.RemoveAll(s + ".unpack")
			}
		})
	}
}

// TestTheExecCopyRemovesAKilledUnpacksStage cancels a copy while its unpack
// runs, once the unpack has claimed the stage: the driver kills it before
// its own rm, and the clean removes the stage it claimed, where it used to
// stay a day, until a later copy's sweep. The unpack is not tried again.
func TestTheExecCopyRemovesAKilledUnpacksStage(t *testing.T) {
	for name, sg := range guests(t) {
		t.Run(name, func(t *testing.T) {
			g := &flakyGuest{shGuest: sg, hold: true}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				for ctx.Err() == nil {
					g.mu.Lock()
					stages := slices.Collect(maps.Keys(g.stages))
					g.mu.Unlock()
					for _, s := range stages {
						if _, err := os.Stat(s + ".unpack/held"); err == nil {
							cancel()
							return
						}
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
			in, _ := tree(t, 2*execcopy.CopyPart+100)
			err := execcopy.CopyTo(ctx, g, filepath.Join(t.TempDir(), "made"), bytes.NewReader(in))
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("the copy failed with %v, want it canceled", err)
			}
			if g.unpacks != 1 || g.cleans != 1 {
				t.Errorf("%d unpacks and %d cleans, want one each", g.unpacks, g.cleans)
			}
			leftStages(t, g)
		})
	}
}

// TestTheExecCopyTriesTheCleanAgain fails a part for good, and the clean's
// first start with ErrUnavailable: the clean, safe to repeat, is started
// again and removes the stage.
func TestTheExecCopyTriesTheCleanAgain(t *testing.T) {
	other := errors.New("toolbox: 400 Bad Request")
	g := &flakyGuest{
		fail: func(i, _ int) error {
			if i == 1 {
				return other
			}
			return nil
		},
		failStart: func(script string, try int) error {
			if script == execcopy.CopyCleanScript && try == 0 {
				return errUnavailable
			}
			return nil
		},
	}
	in, _ := tree(t, 2*execcopy.CopyPart+100)
	if err := execcopy.CopyTo(t.Context(), g, filepath.Join(t.TempDir(), "never"), bytes.NewReader(in)); !errors.Is(err, other) {
		t.Fatalf("the copy failed with %v, want %v", err, other)
	}
	if g.cleans != 2 {
		t.Errorf("%d cleans, want 2", g.cleans)
	}
	leftStages(t, g)
}
