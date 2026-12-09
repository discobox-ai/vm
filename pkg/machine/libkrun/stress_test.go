//go:build linux

package libkrun

// Temporary diagnostics for discobox-ai/vm#305: repeats the exec pattern that
// read a reset until one does, and prints what libkrun and the guest saw.

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

type ring struct {
	mu  sync.Mutex
	buf []byte
}

func (r *ring) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if len(r.buf) > 8<<20 {
		r.buf = append([]byte(nil), r.buf[len(r.buf)-4<<20:]...)
	}
	return len(p), nil
}

func (r *ring) tail(n int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf[max(0, len(r.buf)-n):])
}

func TestStress305(t *testing.T) {
	driver := realDriver(t)
	const vms = 4
	type guestVM struct {
		m    machine.Machine
		log  *ring
		logs bool
		inst machine.Instance
	}
	guests := make([]guestVM, vms)
	for i := range guests {
		g := &guests[i]
		g.log, g.logs = &ring{}, i%2 == 0
		level := "warn"
		if g.logs {
			level = "warn,devices::virtio::vsock=debug"
		}
		t.Setenv("RUST_LOG", level)
		inst, err := driver.Create(t.Context(), machine.InstanceSpec{Name: "stress-" + string(rune('a'+i)), CPUs: 2, Memory: 1 << 30})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = driver.Destroy(context.Background(), inst) })
		m, err := driver.Boot(t.Context(), inst, machine.BootOptions{Console: g.log})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Kill(context.Background()) })
		g.m, g.inst = m, inst
	}

	var wg sync.WaitGroup
	var report sync.Mutex
	deadline := time.Now().Add(15 * time.Minute)
	for i, g := range guests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			failures, n := 0, 0
			for ; time.Now().Before(deadline) && failures < 3; n++ {
				start := time.Now()
				step, err := stressRound(g.m)
				if err == nil {
					continue
				}
				failures++
				report.Lock()
				stopped := false
				select {
				case <-g.m.Done():
					stopped = true
				default:
				}
				t.Errorf("vm %d (vsock log %v), round %d, %s, round took %s, guest stopped %v: %v", i, g.logs, n, step, time.Since(start), stopped, err)
				if g.logs {
					t.Logf("--- launcher log tail\n%s", g.log.tail(48<<10))
				} else {
					t.Logf("--- launcher log tail\n%s", g.log.tail(8<<10))
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				var out bytes.Buffer
				_, derr := machine.Run(ctx, g.m, machine.ExecRequest{Argv: []string{"/bin/sh", "-c", `cat /proc/uptime; systemctl show disco-vm-guest -p MainPID -p NRestarts -p ExecMainStartTimestampMonotonic; journalctl -b -u disco-vm-guest --no-pager | tail -40; dmesg | tail -60`}}, nil, &out, &out)
				cancel()
				t.Logf("--- guest (%v)\n%s", derr, out.String())
				found, _ := filepath.Glob(filepath.Join(os.TempDir(), "TestStress305*", "*", "instances", g.inst.ID, consoleName))
				for _, path := range found {
					b, _ := os.ReadFile(path) //nolint:gosec // G304: the test's own console
					t.Logf("--- console tail\n%s", tail(b, 8<<10))
				}
				report.Unlock()
			}
			t.Logf("vm %d (vsock log %v): %d rounds, %d failures", i, g.logs, n, failures)
		}()
	}
	wg.Wait()
}

// stressRound is machinetest's checkClose: a sleeper closed, a probe for it,
// and an exec that exits.
func stressRound(g machine.Guest) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	p, err := g.Exec(ctx, machine.ExecRequest{Argv: []string{"/bin/sh", "-c", `echo $$; exec sleep 3600`}})
	if err != nil {
		return "sleeper", err
	}
	_ = p.CloseStdin()
	out, w := io.Pipe()
	waited := make(chan struct{})
	go func() {
		defer close(waited)
		_, err := p.Wait(w, io.Discard)
		w.CloseWithError(err)
	}()
	line, err := bufio.NewReader(out).ReadString('\n')
	go func() { _, _ = io.Copy(io.Discard, out) }()
	if err != nil {
		_ = p.Close()
		return "sleeper's pid", err
	}
	if err := p.Close(); err != nil {
		return "close", err
	}
	<-waited
	if _, err := machine.Run(ctx, g, machine.ExecRequest{Argv: []string{"/bin/sh", "-c", `kill -0 "$1"`, "sh", strings.TrimSpace(line)}}, nil, io.Discard, io.Discard); err != nil {
		return "probe", err
	}
	p, err = g.Exec(ctx, machine.ExecRequest{Argv: []string{"/bin/sh", "-c", "exit 0"}})
	if err != nil {
		return "exit exec", err
	}
	defer p.Close()
	_ = p.CloseStdin()
	if _, err := p.Wait(io.Discard, io.Discard); err != nil {
		return "exit wait", err
	}
	return "", nil
}
