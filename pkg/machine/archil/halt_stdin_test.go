package archil

import (
	"bufio"
	"context"
	"io"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestAProcessTheFakeHaltsWithItsStdinOpenEnds: a running process whose stdin
// is still open ends when the fake halts its sandbox.
func TestAProcessTheFakeHaltsWithItsStdinOpenEnds(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	p, ended := startPrinting(t, f)
	t.Cleanup(func() { _ = p.Close() })
	f.mu.Lock()
	f.halt(f.sandboxes[0])
	f.mu.Unlock()
	awaitEnd(t, ended, "the fake halting its sandbox")
}

// TestAProcessTheFakeIsAskedToKillWithItsStdinOpenEnds: a kill request ends a
// process whose client keeps its own connection, and so its stdin, open.
func TestAProcessTheFakeIsAskedToKillWithItsStdinOpenEnds(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	p, ended := startPrinting(t, f)
	t.Cleanup(func() { _ = p.Close() })
	// Not p.Kill, which also closes the process's connection.
	proc := p.(*execProcess).p
	req := map[string]any{"type": "kill", "process_id": proc.id}
	if err := proc.control(t.Context(), req, "killed"); err != nil {
		t.Fatal(err)
	}
	awaitEnd(t, ended, "the kill request")
}

// TestAProcessTheFakeCleansUpWithItsStdinOpenEnds: the fake's cleanup ends a
// process still running with its stdin open.
func TestAProcessTheFakeCleansUpWithItsStdinOpenEnds(t *testing.T) {
	var p machine.Process
	var ended <-chan struct{}
	t.Run("fake", func(t *testing.T) {
		p, ended = startPrinting(t, newFakeAPI(t, t.TempDir()))
	})
	if p == nil {
		return
	}
	defer func() { _ = p.Close() }()
	awaitEnd(t, ended, "the fake's cleanup")
}

// startPrinting starts a process in a new VM of f's and returns once it has
// printed, with a channel closed when it ends. Its stdin is left open.
func startPrinting(t *testing.T, f *fakeAPI) (machine.Process, <-chan struct{}) {
	t.Helper()
	ctx := context.Background()
	d := f.driver(t, "p", "debian:sid")
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	p, err := m.Exec(ctx, machine.ExecRequest{Argv: []string{"sh", "-c", "echo up; exec sleep 30"}})
	if err != nil {
		t.Fatal(err)
	}
	out, w := io.Pipe()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_, _ = p.Wait(w, nil)
		_ = w.Close()
	}()
	lines := bufio.NewReader(out)
	if line, err := lines.ReadString('\n'); err != nil || line != "up\n" {
		t.Fatalf("the command's first line: %q, %v", line, err)
	}
	go func() { _, _ = io.Copy(io.Discard, lines) }()
	return p, ended
}

func awaitEnd(t *testing.T, ended <-chan struct{}, after string) {
	t.Helper()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatalf("the process did not end within 10s of %s", after)
	}
}
