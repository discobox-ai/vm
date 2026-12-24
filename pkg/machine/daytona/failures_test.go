package daytona

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// liveIDs are the fake's sandboxes not deleted.
func (f *fakeAPI) liveIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for _, s := range f.sandboxes {
		if s.status != statusDeleted {
			ids = append(ids, s.id)
		}
	}
	return ids
}

// set changes the sandbox id in the fake.
func (f *fakeAPI) set(id string, change func(*fakeSandbox)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.id == id {
			change(s)
		}
	}
}

// flushes is how many times the guest at root was flushed (haltScript).
func flushes(t *testing.T, root string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, fakeStops))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return bytes.Count(b, []byte("\n"))
}

// startedVM is a fresh, running VM of a driver of its own fake.
func startedVM(t *testing.T) (*fakeAPI, *Driver, machine.Instance) {
	t.Helper()
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	return f, d, inst
}

// TestACommitWhoseProcessDiedDoesNotBlockTheVM: a commit killed between any
// two of its calls leaves a fork of the old sandbox: with no labels, a
// candidate, or publishing. Once its window has passed, the next commit
// removes it and commits.
func TestACommitWhoseProcessDiedDoesNotBlockTheVM(t *testing.T) {
	for _, phase := range []string{"", phaseCandidate, phasePublishing} {
		t.Run("left "+phase, func(t *testing.T) {
			old := commitWindow
			commitWindow = 3 * time.Second
			t.Cleanup(func() { commitWindow = old })
			c := newCommitRace(t)
			ctx := t.Context()
			sb, err := c.d.api.sandbox(ctx, c.inst.ID)
			if err != nil {
				t.Fatal(err)
			}
			dead, err := c.d.api.fork(ctx, c.inst.ID, c.d.sandboxName("a"))
			if err != nil {
				t.Fatal(err)
			}
			if phase != "" {
				if err := c.d.api.setLabels(ctx, dead, withPhase(sb.Labels, phase)); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(commitWindow + 100*time.Millisecond)
			inst, err := c.d.Commit(ctx, c.inst)
			if err != nil || inst.ID == dead {
				t.Fatalf("the commit after: %+v, %v", inst, err)
			}
			c.want(t, []machine.Instance{inst}, []error{nil}, inst.ID)
		})
	}
}

// TestADestroyDuringACommitRemovesTheVM: a destroy while a commit's fork is
// not yet labeled leaves nothing, whether the listing showed the fork or
// not, and the commit does not bring the VM back.
func TestADestroyDuringACommitRemovesTheVM(t *testing.T) {
	for name, hidden := range map[string]bool{"fork listed": false, "fork not listed yet": true} {
		t.Run(name, func(t *testing.T) {
			c := newCommitRace(t)
			forked, destroyed := newGate(), newGate()
			c.f.holdLabels = func(id string) {
				if id == c.forks(1)[0] {
					forked.open()
					destroyed.wait()
				}
			}
			if hidden {
				c.f.hideFromSearch = func(id string) bool { return id != c.inst.ID }
			}
			result := make(chan error, 1)
			go func() {
				_, err := c.d.Commit(t.Context(), c.inst)
				result <- err
			}()
			forked.wait()
			if err := c.d.Destroy(t.Context(), c.inst); err != nil {
				t.Fatalf("destroy: %v", err)
			}
			c.f.mu.Lock()
			c.f.hideFromSearch = nil
			c.f.mu.Unlock()
			destroyed.open()
			if err := <-result; err == nil {
				t.Fatal("the commit of a destroyed VM succeeded")
			}
			if left := c.f.liveIDs(); len(left) != 0 {
				t.Fatalf("left %v", left)
			}
			if _, err := c.d.Instance(t.Context(), "a"); !errors.Is(err, machine.ErrNotFound) {
				t.Fatalf("the destroyed VM: %v, want ErrNotFound", err)
			}
		})
	}
}

// TestAnUnlabeledForkIsFound: a fork whose labels were never written is in
// the pool's resources, under its VM's name, and goes with a destroy of it.
func TestAnUnlabeledForkIsFound(t *testing.T) {
	c := newCommitRace(t)
	ctx := t.Context()
	fork, err := c.d.api.fork(ctx, c.inst.ID, c.d.sandboxName("a"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * c.f.lag)
	resources, err := c.d.PoolResources(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range resources {
		found = found || r.ID == fork && r.Name == "a"
	}
	if !found {
		t.Fatalf("resources %+v, want the fork %s", resources, fork)
	}
	if err := c.d.Destroy(ctx, machine.Instance{Name: "a"}); err != nil {
		t.Fatal(err)
	}
	if left := c.f.liveIDs(); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// TestACreateThatMayHaveHappenedLeavesNothing: a create Daytona made and
// never answered for is found by replaying it, and removed.
func TestACreateThatMayHaveHappenedLeavesNothing(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	f.dropCreate.Store(true)
	if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a"}); !errors.Is(err, machine.ErrUnavailable) {
		t.Fatalf("create: %v, want ErrUnavailable", err)
	}
	if left := f.liveIDs(); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// TestAnInterruptedVMsNameIsTaken: a VM whose commit was interrupted is
// still there, so a create of its name is ErrExists.
func TestAnInterruptedVMsNameIsTaken(t *testing.T) {
	c := newCommitRace(t)
	interruptAfterRefusedYield(t, c)
	if _, err := c.d.Create(t.Context(), machine.InstanceSpec{Name: "a"}); !errors.Is(err, machine.ErrExists) {
		t.Fatalf("create over an interrupted commit: %v, want ErrExists", err)
	}
}

// TestACommitNeverDeletesAVMStartedUnderIt: a VM started after the commit
// read it stopped is kept, still running or stopped again with writes the
// fork lacks, and the commit fails, keeping its fork for the next commit to
// remove.
func TestACommitNeverDeletesAVMStartedUnderIt(t *testing.T) {
	for status, want := range map[string]string{
		statusRunning: "stopped VM",
		statusStopped: "started while it was committed",
	} {
		t.Run(status, func(t *testing.T) {
			c := newCommitRace(t)
			commitStep = func(step, _ string) {
				if step == "read" {
					c.f.set(c.inst.ID, func(s *fakeSandbox) { s.status, s.started = status, time.Now() })
				}
			}
			if _, err := c.d.Commit(t.Context(), c.inst); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("commit: %v, want %q", err, want)
			}
			found, err := c.d.Instance(t.Context(), "a")
			if err != nil || found.ID != c.inst.ID {
				t.Fatalf("the VM: %+v, %v, want the old sandbox %s", found, err, c.inst.ID)
			}
			commitStep = func(_, _ string) {}
			c.f.set(c.inst.ID, func(s *fakeSandbox) { s.status = statusStopped })
			inst, err := c.d.Commit(t.Context(), c.inst)
			if err != nil {
				t.Fatalf("the next commit: %v", err)
			}
			c.want(t, []machine.Instance{inst}, []error{nil}, inst.ID)
		})
	}
}

// TestACommitThatClearedAForkKeepsItsOwn: one commit's delete of the old
// sandbox fails and is still pending. The next removes that commit's fork
// and then fails. It keeps its own, which is the VM when the delete lands.
func TestACommitThatClearedAForkKeepsItsOwn(t *testing.T) {
	c := newCommitRace(t)
	ctx := t.Context()
	c.f.mu.Lock()
	c.f.failDelete = func(id string) bool { return id == c.inst.ID }
	c.f.mu.Unlock()
	if _, err := c.d.Commit(ctx, c.inst); err == nil {
		t.Fatal("a commit whose delete of the old sandbox fails succeeded")
	}
	first := c.forks(1)[0]
	c.f.mu.Lock()
	// The removal of the first fork is made, and answered as failed.
	c.f.failDelete = func(id string) bool {
		if id != first {
			return false
		}
		c.f.set(id, func(s *fakeSandbox) { s.status = statusDeleted })
		return true
	}
	c.f.mu.Unlock()
	if _, err := c.d.Commit(ctx, c.inst); err == nil || !strings.Contains(err.Error(), "an earlier commit left") {
		t.Fatalf("the next commit: %v, want it failed on the removal", err)
	}
	second := c.forks(2)[1]
	c.f.set(c.inst.ID, func(s *fakeSandbox) { s.status = statusDeleted })
	inst, err := c.d.Commit(ctx, c.inst)
	if err != nil || inst.ID != second {
		t.Fatalf("recovered %+v, %v, want the second fork %s", inst, err, second)
	}
	c.want(t, []machine.Instance{inst}, []error{nil}, second)
}

// TestABootedFenceIsNeverTakenOnTrust: a running sandbox's fence must be
// applied: a read of the sandbox as stopped does not stand in, as it does
// for a stopped one's.
func TestABootedFenceIsNeverTakenOnTrust(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	fence := &networkRules{BlockAll: true}
	inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	// Stopped, with a policy not applied yet.
	f.set(inst.ID, func(s *fakeSandbox) { s.desired, s.applied, s.rev, s.waiting = fence, nil, 1, true })
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	if err := d.waitFence(ctx, inst.ID, fence, false); err != nil {
		t.Fatalf("a stopped sandbox's fence: %v", err)
	}
	if err := d.waitFence(ctx, inst.ID, fence, true); err == nil {
		t.Fatal("a fence not applied was taken as applied to a booted sandbox")
	}
}

// TestARunningVMReadStartingIsStillRunning: a read just after a start may
// answer assigned again. The VM still reads running, and a shutdown still
// flushes.
func TestARunningVMReadStartingIsStillRunning(t *testing.T) {
	f, d, inst := startedVM(t)
	ctx := t.Context()
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	stale := func() { f.set(inst.ID, func(s *fakeSandbox) { s.staleNext, s.stale = 0, 1 }) }
	stale()
	if state, err := d.State(ctx, inst); err != nil || state != machine.StateRunning {
		t.Fatalf("state: %v, %v, want running", state, err)
	}
	root := f.liveSandbox(t).root
	before := flushes(t, root)
	stale()
	if err := m.Shutdown(ctx, false); err != nil {
		t.Fatal(err)
	}
	if after := flushes(t, root); after != before+1 {
		t.Fatalf("flushed %d times, want once", after-before)
	}
}

// TestStdinThatDoesNotArriveFailsTheProcess: a write of stdin that fails
// kills the process before it reads an end of input, so it never succeeds
// on part of what it was given.
func TestStdinThatDoesNotArriveFailsTheProcess(t *testing.T) {
	f, d, inst := startedVM(t)
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.stdinCalls = 0
	f.mu.Unlock()
	f.failStdin.Store(true)
	in := bytes.NewReader(make([]byte, 3*stdinChunk))
	code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"cat"}}, in, io.Discard, io.Discard)
	if !errors.Is(err, machine.ErrUnavailable) {
		t.Fatalf("exit %d, %v, want the write's failure", code, err)
	}
}

// TestEvictedOutputFailsTheProcess: a stream Daytona says it skipped output
// of, at its start or in its middle, is an error, not a short output with
// the process's exit code. It fails at once, though the process runs on, and
// nothing after the gap is passed on.
func TestEvictedOutputFailsTheProcess(t *testing.T) {
	f, d, inst := startedVM(t)
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	for name, knob := range map[string]*atomic.Bool{"head": &f.evictedHead, "middle": &f.evictedMiddle} {
		knob.Store(true)
		var out bytes.Buffer
		started := time.Now()
		code, err := machine.Run(t.Context(), m, machine.ExecRequest{Argv: []string{"sh", "-c", "echo hi; exec sleep 30"}}, nil, &out, io.Discard)
		knob.Store(false)
		if err == nil || !strings.Contains(err.Error(), "evicted") || out.Len() != 0 {
			t.Fatalf("%s: exit %d, %q, %v, want evicted output reported", name, code, out.String(), err)
		}
		if took := time.Since(started); took > 20*time.Second {
			t.Fatalf("%s: reported after %s, want at once", name, took)
		}
	}
}

// TestACachedTokenIsNotUsedWithoutItsKey: a toolbox token is used only
// while the key source answers the key it was minted with.
func TestACachedTokenIsNotUsedWithoutItsKey(t *testing.T) {
	_, d, inst := startedVM(t)
	ctx := t.Context()
	if _, err := d.api.accessToken(ctx, inst.ID, false); err != nil {
		t.Fatal(err)
	}
	revoked := errors.New("the key is revoked")
	d.api.keys = func(context.Context) (machine.Key, error) { return machine.Key{}, revoked }
	if _, err := d.api.accessToken(ctx, inst.ID, false); !errors.Is(err, revoked) {
		t.Fatalf("a token without a key: %v", err)
	}
}

// TestAnEmptyPageIsNotTheLast: a page with nothing on it that names another
// is followed.
func TestAnEmptyPageIsNotTheLast(t *testing.T) {
	f, d, inst := startedVM(t)
	f.emptyFirstPage.Store(true)
	all, err := d.api.sandboxes(t.Context(), d.poolLabels(""))
	if err != nil || len(all) != 1 || all[0].ID != inst.ID {
		t.Fatalf("listing %+v, %v, want %s", all, err, inst.ID)
	}
}

// TestRegionsKeepTheirOwnVMs: one pool in two regions is two sets of VMs.
func TestRegionsKeepTheirOwnVMs(t *testing.T) {
	f, d, inst := startedVM(t)
	other := f.driver(t, d.pool, "")
	other.region = "elsewhere"
	ctx := t.Context()
	if _, err := other.Instance(ctx, "a"); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("another region's VM: %v, want ErrNotFound", err)
	}
	if resources, err := other.PoolResources(ctx); err != nil || len(resources) != 0 {
		t.Fatalf("another region's resources: %+v, %v", resources, err)
	}
	if err := other.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if left := f.liveIDs(); len(left) != 1 {
		t.Fatalf("left %v, want the VM kept", left)
	}
}

// TestALateYieldKeepsTheForkARecoveryPublished: two commits publish, one
// deletes the old sandbox, and the other's yielded label lands after a third
// commit has recovered by publishing its fork. Neither fork is removed: the
// recovery does not touch the deleter's, and the yield does not remove the
// one the recovery published.
func TestALateYieldKeepsTheForkARecoveryPublished(t *testing.T) {
	old := settleLimit
	settleLimit = 500 * time.Millisecond
	t.Cleanup(func() { settleLimit = old })
	c := newCommitRace(t)
	// The older fork's first labels are held until the newer has read the
	// old sandbox, so both are elected.
	newerRead, olderElected, deleted, yielding, recovered := newGate(), newGate(), newGate(), newGate(), newGate()
	var mu sync.Mutex
	writes := map[string]int{}
	c.f.holdLabels = func(id string) {
		mu.Lock()
		writes[id]++
		n := writes[id]
		mu.Unlock()
		forks := c.forks(1)
		switch {
		case id == forks[0] && n == 1:
			newerRead.wait()
		case id == forks[0] && n == 3: // yielded
			yielding.open()
			recovered.wait()
		case id != forks[0] && n == 3: // published
			deleted.open()
			recovered.wait()
		}
	}
	commitStep = func(step, fork string) {
		switch {
		case step == "read" && fork != c.forks(1)[0]:
			newerRead.open()
			olderElected.wait()
		case step == "elected" && fork == c.forks(1)[0]:
			olderElected.open()
			deleted.wait()
		}
	}
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := c.d.Commit(t.Context(), c.inst)
			errs <- err
		}()
	}
	yielding.wait()
	older := c.forks(2)[0]
	got, err := c.d.Commit(t.Context(), c.inst)
	if err != nil || got.ID != older {
		t.Fatalf("recovery: %s, %v, want %s", got.ID, err, older)
	}
	recovered.open()
	<-errs
	<-errs
	newer := c.forks(2)[1]
	c.f.mu.Lock()
	c.f.holdLabels = nil
	c.f.mu.Unlock()
	vm, err := c.d.Instance(t.Context(), "a")
	if err != nil || vm.ID != newer {
		t.Fatalf("the VM is %+v, %v, want %s, the deleter's fork", vm, err, newer)
	}
	c.want(t, []machine.Instance{vm}, []error{nil}, newer, older)
}

// TestAForkThatMayHaveHappenedLeavesNothing: a copy whose fork Daytona made
// and never answered for finds it, and removes it.
func TestAForkThatMayHaveHappenedLeavesNothing(t *testing.T) {
	c := newCommitRace(t)
	c.f.dropFork.Store(true)
	_, err := c.d.Create(t.Context(), machine.InstanceSpec{Name: "b", From: &c.inst})
	if !errors.Is(err, machine.ErrUnavailable) {
		t.Fatalf("create: %v, want ErrUnavailable", err)
	}
	if left := c.f.liveIDs(); len(left) != 1 || left[0] != c.inst.ID {
		t.Fatalf("left %v, want %s alone", left, c.inst.ID)
	}
}

// TestExecCloseSaysWhetherTheProcessIsGone: Close of a running process is
// nil once Daytona kills it, and of one that exited too; a kill Daytona
// refuses is Close's error, the process possibly still running, and every
// Close's after it (machine.Process.Close).
func TestExecCloseSaysWhetherTheProcessIsGone(t *testing.T) {
	f, d, inst := startedVM(t)
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	p, err := m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close of a running process: %v", err)
	}
	p, err = m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"true"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = p.CloseStdin()
	if code, err := p.Wait(io.Discard, io.Discard); err != nil || code != 0 {
		t.Fatalf("Wait = %d, %v", code, err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close of an exited process: %v", err)
	}

	f.refuseSignal.Store(true)
	t.Cleanup(func() { f.refuseSignal.Store(false) })
	p, err = m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"sleep", "30"}})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := p.Close(); err == nil || !strings.Contains(err.Error(), "the signal was not delivered") {
			t.Fatalf("Close = %v, want Daytona's refusal of the kill", err)
		}
	}
	f.refuseSignal.Store(false)
}

// TestAProcessTheFakeEndsWithItsStdinOpenEnds: a running process the fake
// ends (halt, as a stop or the test's cleanup does) while its stdin is open
// ends, signaled, though nothing ever closed its stdin. Before, its
// command's Wait waited on a stdin copy no kill could end, so the process
// never ended, and the cleanup's server Close hung on its log stream
// (vm#322). The halt waits until the command prints, so it can't get in
// before the command (and its stdin copy) starts.
func TestAProcessTheFakeEndsWithItsStdinOpenEnds(t *testing.T) {
	f, d, inst := startedVM(t)
	m, err := d.Attach(t.Context(), inst)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(t.Context(), machine.ExecRequest{Argv: []string{"sh", "-c", "echo up; exec sleep 30"}}); err != nil {
		t.Fatal(err)
	}
	var proc *fakeProc
	up := time.Now().Add(10 * time.Second)
	for proc == nil && time.Now().Before(up) {
		f.mu.Lock()
		for _, p := range f.procs {
			p.mu.Lock()
			for _, fr := range p.frames {
				if fr.channel == "stdout" && bytes.Contains(fr.data, []byte("up\n")) {
					proc = p
				}
			}
			p.mu.Unlock()
		}
		f.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if proc == nil {
		t.Fatal("the command did not start within 10s")
	}
	f.mu.Lock()
	for _, s := range f.sandboxes {
		if s.id == proc.sandbox {
			f.halt(s)
		}
	}
	f.mu.Unlock()
	ended := make(chan struct{})
	go func() {
		proc.mu.Lock()
		for !proc.done {
			proc.cond.Wait()
		}
		proc.mu.Unlock()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not end within 10s of the fake ending it", proc.id)
	}
	proc.mu.Lock()
	defer proc.mu.Unlock()
	if proc.reason != "signaled" {
		t.Errorf("%s ended %s (code %d), want signaled by the halt", proc.id, proc.reason, proc.code)
	}
}
