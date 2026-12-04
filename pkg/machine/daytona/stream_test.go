package daytona

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestDemuxSplitsAtEveryByte feeds a marked log to demux in every split of
// two messages, and in single bytes, and finds stdout and stderr apart each
// time, a lone 1 in the output kept.
func TestDemuxSplitsAtEveryByte(t *testing.T) {
	log := []byte("\x01\x01\x01out\x01put\x02\x02\x02err\x01\x01\x01!")
	wantOut, wantErr := "out\x01put!", "err"
	check := func(t *testing.T, parts ...[]byte) {
		t.Helper()
		var out, errOut bytes.Buffer
		d := demux{stdout: &out, stderr: &errOut}
		for _, p := range parts {
			if err := d.write(p); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.flush(); err != nil {
			t.Fatal(err)
		}
		if out.String() != wantOut || errOut.String() != wantErr {
			t.Fatalf("%q: stdout %q, stderr %q", parts, out.String(), errOut.String())
		}
	}
	for i := 0; i <= len(log); i++ {
		check(t, log[:i], log[i:])
	}
	var bytesOneByOne [][]byte
	for i := range log {
		bytesOneByOne = append(bytesOneByOne, log[i:i+1])
	}
	check(t, bytesOneByOne...)
}

// TestOutputStreamsBeforeTheCommandEnds runs a command against the fake
// with real guests, whose toolbox streams the log: its first line reaches
// stdout while it still runs, and its output ends whole, stdout and stderr
// apart.
func TestOutputStreamsBeforeTheCommandEnds(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Daytona's guests run on the host, and Daytona's guests are linux")
	}
	f := newFake(t)
	f.realGuests(t.TempDir())
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", "echo first; echo oops >&2; sleep 2; echo last; exit 4"}}, nil, pw, &stderr)
		_ = pw.CloseWithError(err)
		done <- result{code, err}
	}()
	first := make([]byte, len("first\n"))
	read := make(chan error, 1)
	go func() { _, err := io.ReadFull(pr, first); read <- err }()
	select {
	case err := <-read:
		if err != nil || string(first) != "first\n" {
			t.Fatalf("first output %q, %v", first, err)
		}
	case <-done:
		t.Fatal("the command ended before any output arrived")
	case <-time.After(10 * time.Second):
		t.Fatal("no output while the command ran")
	}
	rest, err := io.ReadAll(pr)
	if err != nil {
		t.Fatal(err)
	}
	r := <-done
	if r.err != nil || r.code != 4 || string(rest) != "last\n" || strings.TrimSpace(stderr.String()) != "oops" {
		t.Fatalf("exit %d %v, rest of stdout %q, stderr %q", r.code, r.err, rest, stderr.String())
	}
}

// TestAStalledStreamLosesNothing: a stream that stops part way and is
// never closed, as Daytona's toolbox may leave one, ends followGrace after
// the command, and the output is whole from the command's logs.
func TestAStalledStreamLosesNothing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Daytona's guests run on the host, and Daytona's guests are linux")
	}
	f := newFake(t)
	f.realGuests(t.TempDir())
	f.guests.stall = 7 // the first marker and "abcd"
	d := f.driver(t)
	d.followGrace = 200 * time.Millisecond
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	started := time.Now()
	code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", "printf abcdefgh; printf oops >&2"}}, nil, &stdout, &stderr)
	if err != nil || code != 0 || stdout.String() != "abcdefgh" || stderr.String() != "oops" {
		t.Fatalf("exit %d %v, stdout %q, stderr %q", code, err, stdout.String(), stderr.String())
	}
	if took := time.Since(started); took > 10*time.Second {
		t.Fatalf("a stalled stream held the exec %s", took)
	}
}

// Output that isn't UTF-8 comes through the stream as it is (without the
// toolbox's marker runs, which no framing could tell from data). The
// toolbox's logs are JSON strings, which carry each invalid byte as U+FFFD,
// so they can only make text whole: a stream that stops early in output
// that isn't text fails the exec rather than ending it with what the logs
// say.
func TestBinaryOutputIsWholeOrAnError(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Daytona's guests run on the host, and Daytona's guests are linux")
	}
	const binary = `printf '\377\376ab\200cd\303'`
	for name, tc := range map[string]struct {
		stall   int
		command string
		want    string
		fails   bool
	}{
		"whole":                  {command: binary, want: "\xff\xfeab\x80cd\xc3"},
		"stopped early":          {stall: 6, command: binary, fails: true},
		"text, stopped mid-rune": {stall: 5, command: "printf 'h\\303\\251llo'", want: "héllo"},
		"text, stopped early":    {stall: 4, command: "printf 'abcdefgh'", want: "abcdefgh"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			f.realGuests(t.TempDir())
			f.guests.stall = tc.stall
			d := f.driver(t)
			d.followGrace = 200 * time.Millisecond
			ctx := context.Background()
			inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
			m, err := d.Attach(ctx, inst)
			if err != nil {
				t.Fatal(err)
			}
			var stdout bytes.Buffer
			code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", tc.command}}, nil, &stdout, io.Discard)
			if tc.fails {
				if err == nil {
					t.Fatalf("exit %d with stdout %q, want an error", code, stdout.String())
				}
				return
			}
			if err != nil || code != 0 || stdout.String() != tc.want {
				t.Fatalf("exit %d %v, stdout %q, want %q", code, err, stdout.String(), tc.want)
			}
		})
	}
}

// TestAFailedCopyLeavesNoTar: a copy in whose script never runs to its end
// (a toolbox that fails, a cancel that deletes its session) still removes
// the tar it uploaded to the guest's /var/tmp. A copy out refused the same
// way leaves nothing either.
func TestAFailedCopyLeavesNoTar(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the fake Daytona's guests run on the host, and Daytona's guests are linux")
	}
	f := newFake(t)
	f.realGuests(t.TempDir())
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Destroy(context.Background(), inst) })
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	f.guests.refuse = func(line string) bool {
		return strings.Contains(line, "tar -x") || strings.Contains(line, "tar -c")
	}
	var tree bytes.Buffer
	tw := tar.NewWriter(&tree)
	_ = tw.WriteHeader(&tar.Header{Name: "f", Mode: 0o644, Size: 1})
	_, _ = tw.Write([]byte("x"))
	_ = tw.Close()
	if err := m.CopyTo(ctx, "/w", &tree); err == nil {
		t.Fatal("a copy in whose extract was refused succeeded")
	}
	if _, err := m.CopyFrom(ctx, "/etc/hostname"); err == nil {
		t.Fatal("a copy out whose tar was refused succeeded")
	}
	left, _ := filepath.Glob(filepath.Join(f.guests.root(inst.ID), "var", "tmp", "dvm-copy-*"))
	if len(left) != 0 {
		t.Fatalf("failed copies left %v in the guest", left)
	}
}

// TestWritesRacingCloseStdinStartOneUpload: a Write that races CloseStdin
// either joins the one upload or fails; it never starts a second upload
// that nothing closes.
func TestWritesRacingCloseStdinStartOneUpload(t *testing.T) {
	f := newFake(t)
	f.exec = func(string) (string, string, int) { return "", "", 0 }
	d := f.driver(t)
	ctx := context.Background()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	for range 20 {
		p, err := m.Exec(ctx, machine.ExecRequest{Argv: []string{"cat"}})
		if err != nil {
			t.Fatal(err)
		}
		before := uploads(f)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() { _, _ = p.Write([]byte("x")) })
		}
		wg.Go(func() { _ = p.CloseStdin() })
		wg.Wait()
		_, _ = p.Wait(io.Discard, io.Discard)
		_ = p.Close()
		if n := uploads(f) - before; n > 1 {
			t.Fatalf("one exec's stdin started %d uploads", n)
		}
	}
}

// uploads counts the fake's upload requests so far.
func uploads(f *fakeAPI) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, call := range f.calls {
		if strings.Contains(call, "/files/upload") {
			n++
		}
	}
	return n
}
