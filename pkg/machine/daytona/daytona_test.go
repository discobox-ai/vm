package daytona

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/internal/execcopy"
)

// TestAStartReadStartingAgainIsStillRunning: right after a start, a read
// by ID may answer an earlier status, assigned, as Daytona's did (Dec 8,
// 2026). A VM read so is starting, not stopped: Attach and State wait for
// it to run.
func TestAStartReadStartingAgainIsStillRunning(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
		t.Fatal(err)
	}
	stale := func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.sandboxes[0].stale = 2
	}
	stale()
	if _, err := d.Attach(ctx, inst); err != nil {
		t.Fatalf("attach while a read answers assigned: %v", err)
	}
	stale()
	if state, err := d.State(ctx, inst); err != nil || state != machine.StateRunning {
		t.Fatalf("state while a read answers assigned: %s, %v, want running", state, err)
	}
}

// TestCreateWaitsForTheListing: Daytona's listing lags a create and a
// delete, and a VM made is listed, and one destroyed is not, once the call
// returns.
func TestCreateWaitsForTheListing(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	f.lag = 300 * time.Millisecond
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	all, err := d.Instances(ctx)
	if err != nil || len(all) != 1 || all[0].Name != "a" {
		t.Fatalf("instances once created: %+v, %v", all, err)
	}
	// Nothing shows that a Daytona guest holds nothing of the account.
	if !inst.AccountInGuest || !all[0].AccountInGuest {
		t.Fatalf("a VM reads as holding nothing of the account: made %+v, listed %+v", inst, all[0])
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	if all, err := d.Instances(ctx); err != nil || len(all) != 0 {
		t.Fatalf("instances once destroyed: %+v, %v", all, err)
	}
}

// TestASecondCreateOfANameGivesWay: Daytona keeps no name unique, so a
// create that finds an older sandbox labeled for its VM once it has made
// its own is refused, ErrExists, and removes its own.
func TestASecondCreateOfANameGivesWay(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	// The older sandbox is listed only once this create's own is made, as
	// a racing create's would be.
	f.lag = 200 * time.Millisecond
	older := &fakeSandbox{id: "sbx_older", name: "dvm-p--a", status: statusStopped, root: t.TempDir(),
		labels: map[string]string{labelRegion: d.region, labelPool: "p", labelInstance: "a"}, cores: 1, memoryMiB: 1024,
		created: time.Now().Add(-time.Minute), listedFrom: time.Now().Add(100 * time.Millisecond)}
	f.mu.Lock()
	f.sandboxes = append(f.sandboxes, older)
	f.mu.Unlock()
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "a"}); !errors.Is(err, machine.ErrExists) {
		t.Fatalf("a second create of a: %v, want ErrExists", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.id != older.id && s.status != statusDeleted {
			t.Errorf("the create that gave way left %s (%s)", s.id, s.status)
		}
	}
}

// TestOutputStreamResumes: an output stream that breaks before the process
// ends is opened again from its last cursor, and the output comes whole,
// once, into one writer given for both streams.
func TestOutputStreamResumes(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	f.breakStreams = true
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", "echo one; sleep 0.2; echo two; sleep 0.2; echo three"}}, nil, &out, &out)
	if err != nil || code != 0 || out.String() != "one\ntwo\nthree\n" {
		t.Fatalf("exec over a broken stream: %d, %v, %q", code, err, out.String())
	}
}

// TestASilentProcessOutlivesTheIdleCut: a process that writes nothing for
// longer than streamIdle has its stream opened again, which is not a
// failure, however often it happens.
func TestASilentProcessOutlivesTheIdleCut(t *testing.T) {
	old := streamIdle
	streamIdle = 50 * time.Millisecond
	t.Cleanup(func() { streamIdle = old })
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", "sleep 0.8; echo done"}}, nil, &out, &out)
	if err != nil || code != 0 || out.String() != "done\n" {
		t.Fatalf("a silent process: %d, %v, %q", code, err, out.String())
	}
}

// TestTheBaseIsPulledOnce: a base is pulled into the project under a name of
// its own, which every create of it shares.
func TestTheBaseIsPulledOnce(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "debian:sid")
	ctx := t.Context()
	for _, name := range []string{"a", "b"} {
		if _, err := d.Create(ctx, machine.InstanceSpec{Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.images) != 1 || f.images[0].ref != "debian:sid" || f.images[0].name != baseImageName("debian:sid") {
		t.Fatalf("images: %+v", f.images)
	}
	for _, s := range f.sandboxes {
		if image, _ := readFile(s.root, imageMarker); image != "debian:sid" {
			t.Errorf("%s runs %q", s.name, image)
		}
	}
}

// TestEveryVMHasItsLifecycle: a VM's sandbox is made persistent, paused
// rather than deleted when its timeout runs out, with no idle expiry, and
// a fork, which Daytona gives its source's policy, is given it too.
func TestEveryVMHasItsLifecycle(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	committed, err := d.Commit(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	if committed.ID == inst.ID {
		t.Fatal("a commit kept the sandbox's identity, which old tokens name")
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "b", From: &committed}); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sandboxes {
		if s.status != statusDeleted && s.lifecycle != vmLifecycle {
			t.Errorf("%s holds %+v, want %+v", s.name, s.lifecycle, vmLifecycle)
		}
	}
}

// TestConfigNeedsARegion: a configuration with no region is refused, naming
// what to set.
func TestConfigNeedsARegion(t *testing.T) {
	if err := Validate(json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "region is required") {
		t.Fatalf("no region: %v", err)
	}
	if err := Validate(json.RawMessage(`{"region":"us-east"}`)); err != nil {
		t.Fatal(err)
	}
}

// TestADeafToolboxIsRestarted: a sandbox that runs with a toolbox that
// never answers is restarted once, and the create, or start, goes on.
func TestADeafToolboxIsRestarted(t *testing.T) {
	oldLimit, oldAttempt := readyLimit, readyAttempt
	readyLimit, readyAttempt = 300*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { readyLimit, readyAttempt = oldLimit, oldAttempt })
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	f.mu.Lock()
	f.deafStarts = 1
	f.mu.Unlock()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatalf("create with a deaf toolbox: %v", err)
	}
	f.mu.Lock()
	f.deafStarts = 1
	f.mu.Unlock()
	m, err := d.Start(ctx, inst, machine.BootOptions{})
	if err != nil {
		t.Fatalf("start with a deaf toolbox: %v", err)
	}
	if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); err != nil || code != 0 {
		t.Fatalf("exec after the restart: %d, %v", code, err)
	}
}

// TestARunningOrResumedVMIsNotRestarted: a Start of a VM that ran, or was
// paused, before the call does not restart it when its toolbox does not
// answer, as a restart would end its processes: it fails, a running one is
// left running, and a resumed one is paused again.
func TestARunningOrResumedVMIsNotRestarted(t *testing.T) {
	oldLimit, oldAttempt := readyLimit, readyAttempt
	readyLimit, readyAttempt = 300*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { readyLimit, readyAttempt = oldLimit, oldAttempt })
	for _, tc := range []struct {
		name  string
		pause bool
		want  string
	}{
		{name: "running", want: statusRunning},
		{name: "resumed", pause: true, want: statusPaused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAPI(t, t.TempDir())
			d := f.driver(t, "p", "")
			ctx := t.Context()
			inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.Start(ctx, inst, machine.BootOptions{}); err != nil {
				t.Fatal(err)
			}
			if tc.pause {
				if err := d.pauseAndWait(ctx, f.liveSandbox(t).id); err != nil {
					t.Fatal(err)
				}
			}
			sb := f.liveSandbox(t)
			f.mu.Lock()
			sb.deaf = true
			f.mu.Unlock()
			_, err = d.Start(ctx, inst, machine.BootOptions{})
			if !errors.Is(err, errDeaf) {
				t.Fatalf("start with a deaf toolbox: %v, want errDeaf", err)
			}
			// The error says what Daytona reports of the sandbox, which
			// reads running while its toolbox is silent.
			if want := "[Daytona reports the sandbox running"; !strings.Contains(err.Error(), want) {
				t.Fatalf("start with a deaf toolbox: %v, want it to contain %q", err, want)
			}
			f.mu.Lock()
			restarts, status := f.restarts, sb.status
			f.mu.Unlock()
			if restarts != 0 {
				t.Fatalf("%d restarts, want none", restarts)
			}
			if status != tc.want {
				t.Fatalf("left %s, want %s", status, tc.want)
			}
		})
	}
}

// liveSandbox is the one sandbox not deleted.
func (f *fakeAPI) liveSandbox(t *testing.T) *fakeSandbox {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var live []*fakeSandbox
	for _, s := range f.sandboxes {
		if s.status != statusDeleted {
			live = append(live, s)
		}
	}
	if len(live) != 1 {
		t.Fatalf("%d live sandboxes, want one", len(live))
	}
	return live[0]
}

// TestADestroyedVMListedAgainIsGone: Daytona's listing was seen to show a
// sandbox deleted after it had once left it out, so a VM is what the
// listing shows and a read by ID confirms: one destroyed is not found,
// whatever the listing says.
func TestADestroyedVMListedAgainIsGone(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.relist = true
	f.mu.Unlock()
	if _, err := d.Instance(ctx, "a"); !errors.Is(err, machine.ErrNotFound) {
		t.Fatalf("a VM destroyed and listed again: %v, want ErrNotFound", err)
	}
	if all, err := d.Instances(ctx); err != nil || len(all) != 0 {
		t.Fatalf("instances: %+v, %v", all, err)
	}
	if _, err := d.Create(ctx, machine.InstanceSpec{Name: "a"}); err != nil {
		t.Fatalf("a VM made again under a destroyed one's name: %v", err)
	}
}

// TestAttachOutlivesARefusedRenew: Attach restarts the lifecycle countdown
// where Daytona takes it, and a renew it refuses fails no guest operation.
func TestAttachOutlivesARefusedRenew(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.refuseRenew = true
	f.mu.Unlock()
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatalf("attach with the renew refused: %v", err)
	}
	if code, err := machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"true"}}, nil, nil, nil); err != nil || code != 0 {
		t.Fatalf("exec: %d, %v", code, err)
	}
}

// TestConcurrentCommitsConverge: two commits of one stopped VM each fork
// it, and both return the one committed VM, the oldest fork; the other
// fork and the old sandbox are gone.
func TestConcurrentCommitsConverge(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	f.lag = 100 * time.Millisecond
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	var (
		wg   sync.WaitGroup
		got  [2]machine.Instance
		errs [2]error
	)
	for i := range got {
		wg.Go(func() { got[i], errs[i] = d.Commit(ctx, inst) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
	}
	if got[0].ID != got[1].ID {
		t.Fatalf("the commits returned %s and %s, want one VM", got[0].ID, got[1].ID)
	}
	f.mu.Lock()
	var live []string
	for _, s := range f.sandboxes {
		if s.status != statusDeleted {
			live = append(live, s.id)
		}
	}
	f.mu.Unlock()
	if len(live) != 1 || live[0] != got[0].ID {
		t.Fatalf("left %v, want %s alone", live, got[0].ID)
	}
	if found, err := d.Instance(ctx, "a"); err != nil || found.ID != got[0].ID {
		t.Fatalf("the VM is %+v, %v, want %s", found, err, got[0].ID)
	}
}

// commitRace is commits of one VM, made with a marker file on its disk,
// for a test to order against each other through holdLabels and
// commitStep.
type commitRace struct {
	f      *fakeAPI
	d      *Driver
	inst   machine.Instance
	marker string
}

func newCommitRace(t *testing.T) *commitRace {
	t.Helper()
	f := newFakeAPI(t, t.TempDir())
	f.lag = 100 * time.Millisecond
	d := f.driver(t, "p", "")
	inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	marker := randomHex(8)
	if err := os.WriteFile(filepath.Join(f.liveSandbox(t).root, "marker"), []byte(marker), 0o600); err != nil {
		t.Fatal(err)
	}
	old := commitStep
	t.Cleanup(func() { commitStep = old })
	return &commitRace{f: f, d: d, inst: inst, marker: marker}
}

// forks are the IDs of the VM's forks, oldest first, once there are n, or
// those there are after a while.
func (c *commitRace) forks(n int) []string {
	deadline := time.Now().Add(20 * time.Second)
	for {
		c.f.mu.Lock()
		var ids []string
		for _, s := range c.f.sandboxes {
			if s.forkedFrom == c.inst.ID {
				ids = append(ids, s.id)
			}
		}
		c.f.mu.Unlock()
		if len(ids) >= n || time.Now().After(deadline) {
			for len(ids) < n {
				ids = append(ids, "")
			}
			return ids
		}
		time.Sleep(time.Millisecond)
	}
}

// gate is a barrier a commit waits at until it is opened, or for a bounded
// while, so a commit that never reaches the other side of an ordering
// fails the test rather than hang it.
type gate struct {
	once sync.Once
	ch   chan struct{}
}

func newGate() *gate { return &gate{ch: make(chan struct{})} }

func (g *gate) open() { g.once.Do(func() { close(g.ch) }) }

func (g *gate) wait() {
	select {
	case <-g.ch:
	case <-time.After(20 * time.Second):
	}
}

// meet is a gate opened once n callers have arrived.
func meet(n int) func() {
	g := newGate()
	var mu sync.Mutex
	return func() {
		mu.Lock()
		n--
		if n == 0 {
			g.open()
		}
		mu.Unlock()
		g.wait()
	}
}

// run runs n commits and returns their results, all joined.
func (c *commitRace) run(t *testing.T, n int) ([]machine.Instance, []error) {
	t.Helper()
	got, errs := make([]machine.Instance, n), make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { got[i], errs[i] = c.d.Commit(t.Context(), c.inst) })
	}
	wg.Wait()
	return got, errs
}

// want checks every commit returned the fork id, that it and the forks kept
// beside it are all that is left, each holding the VM's disk, and that the
// VM by name is it.
func (c *commitRace) want(t *testing.T, got []machine.Instance, errs []error, id string, kept ...string) {
	t.Helper()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
		if got[i].ID != id {
			t.Fatalf("commit %d returned %s, want %s", i, got[i].ID, id)
		}
	}
	c.f.mu.Lock()
	var live []string
	for _, s := range c.f.sandboxes {
		if s.status == statusDeleted {
			continue
		}
		live = append(live, s.id)
		if b, err := os.ReadFile(filepath.Join(s.root, "marker")); err != nil || string(b) != c.marker {
			t.Errorf("sandbox %s holds marker %q, %v, want %q", s.id, b, err, c.marker)
		}
	}
	c.f.mu.Unlock()
	wanted := append([]string{id}, kept...)
	slices.Sort(live)
	slices.Sort(wanted)
	if !slices.Equal(live, wanted) {
		t.Fatalf("left %v, want %s and %v", live, id, kept)
	}
	if found, err := c.d.Instance(t.Context(), "a"); err != nil || found.ID != id {
		t.Fatalf("the VM is %+v, %v, want %s", found, err, id)
	}
}

// TestADelayedCommitYields: the older of two commits' forks, its labels held
// until the newer commit has published, yields to it.
func TestADelayedCommitYields(t *testing.T) {
	for range 3 {
		c := newCommitRace(t)
		published := newGate()
		c.f.holdLabels = func(id string) {
			if id == c.forks(1)[0] {
				published.wait()
			}
		}
		commitStep = func(step, fork string) {
			if step == "published" && fork == c.forks(2)[1] {
				published.open()
			}
		}
		got, errs := c.run(t, 2)
		c.want(t, got, errs, c.forks(2)[1])
	}
}

// TestAYieldThatSeesNothingPublishedKeepsItsForkForRecovery: the newer
// commit deletes the old sandbox and its published write is refused, so it
// is interrupted; the older, publishing and held until then, finds the old sandbox gone,
// yields, and times out waiting for a published fork. Its fork, fully
// prepared, is labeled publishing again, so recovery through the engine
// publishes it, and it alone is left, with the VM's disk.
func TestAYieldThatSeesNothingPublishedKeepsItsForkForRecovery(t *testing.T) {
	old := settleLimit
	settleLimit = 500 * time.Millisecond
	t.Cleanup(func() { settleLimit = old })
	c := newCommitRace(t)
	// Both are elected, and the older is publishing, before the newer
	// deletes the old sandbox.
	newerRead, olderElected, refused := newGate(), newGate(), newGate()
	var held sync.Once
	c.f.holdLabels = func(id string) {
		if id == c.forks(1)[0] {
			held.Do(newerRead.wait)
		}
	}
	commitStep = func(step, fork string) {
		switch {
		case step == "read" && fork != c.forks(1)[0]:
			newerRead.open()
			olderElected.wait()
		case step == "elected" && fork == c.forks(1)[0]:
			olderElected.open()
			refused.wait()
		}
	}
	c.f.failLabels = func(id string, labels map[string]string) bool {
		if labels[labelCommit] != phasePublished || id != c.forks(2)[1] {
			return false
		}
		refused.open()
		return true
	}
	_, errs := c.run(t, 2)
	for i, err := range errs {
		if err == nil {
			t.Fatalf("commit %d succeeded, want both to fail", i)
		}
	}
	c.f.mu.Lock()
	c.f.failLabels, c.f.holdLabels = nil, nil
	c.f.mu.Unlock()
	commitStep = func(_, _ string) {}
	older := c.forks(2)[0]
	e := &engine.Engine{Driver: c.d, Pool: "p"}
	inst, err := e.Get(t.Context(), "a")
	if err == nil {
		inst, err = e.Commit(t.Context(), inst)
	}
	if err != nil || inst.ID != older {
		t.Fatalf("recover: %+v, %v, want %s, the older fork", inst, err, older)
	}
	c.want(t, []machine.Instance{inst}, []error{nil}, older, c.forks(2)[1])
}

// TestACommitThatGivesWayAfterPublishingKeepsItsFork is the ordering the
// review of 32e9917 found to lose the VM: the newer fork wins its election
// and reads the old sandbox while the older fork's labels are held; the
// older then wins its own election and waits there; the newer deletes the
// old sandbox and sees the older listed. Both return the newer fork.
func TestACommitThatGivesWayAfterPublishingKeepsItsFork(t *testing.T) {
	for range 3 {
		c := newCommitRace(t)
		newerRead, olderElected, newerPublished := newGate(), newGate(), newGate()
		c.f.holdLabels = func(id string) {
			if id == c.forks(1)[0] {
				newerRead.wait()
			}
		}
		commitStep = func(step, fork string) {
			forks := c.forks(2)
			switch {
			case step == "read" && fork == forks[1]:
				newerRead.open()
				olderElected.wait()
			case step == "published" && fork == forks[1]:
				newerPublished.open()
			case step == "elected" && fork == forks[0]:
				olderElected.open()
				newerPublished.wait()
			}
		}
		got, errs := c.run(t, 2)
		c.want(t, got, errs, c.forks(2)[1], c.forks(2)[0])
	}
}

// TestThreeCommitsReturnThePublishedFork is the ordering the review of
// 0ee2568 found to return deleted forks: the newest fork deletes the old
// sandbox, and the two older ones both find it gone, each seeing the
// other, before either removes its fork. A yielded fork is never returned:
// all three return the newest, the one published. The middle commit is let
// on once the newest has deleted the old sandbox: let on once it had only
// read it, the middle one could read it too, and two commits that both
// read it settle on the older (TestTwoCommitsThatBothPublishSettleOnOne).
func TestThreeCommitsReturnThePublishedFork(t *testing.T) {
	for range 3 {
		c := newCommitRace(t)
		// All three are elected, each older one while the newer's labels
		// are not yet written, and are publishing before the newest deletes
		// the old sandbox.
		newestRead, middleElected, olderElected, newestPublished := newGate(), newGate(), newGate(), newGate()
		bothYielded := meet(2)
		c.f.holdLabels = func(id string) {
			switch id {
			case c.forks(1)[0]:
				middleElected.wait()
			case c.forks(2)[1]:
				newestRead.wait()
			}
		}
		commitStep = func(step, fork string) {
			forks := c.forks(3)
			switch {
			case step == "read" && fork == forks[2]:
				newestRead.open()
				olderElected.wait()
			case step == "elected" && fork == forks[1]:
				middleElected.open()
				newestPublished.wait()
			case step == "elected" && fork == forks[0]:
				olderElected.open()
				newestPublished.wait()
			case step == "published" && fork == forks[2]:
				newestPublished.open()
			case step == "yielded":
				bothYielded()
			}
		}
		got, errs := c.run(t, 3)
		c.want(t, got, errs, c.forks(3)[2], c.forks(3)[0], c.forks(3)[1])
	}
}

// TestTwoCommitsThatBothPublishSettleOnOne: two commits that both read the
// old sandbox before either deletes it both delete it. Both return the older
// fork, the newer is left, published, and a commit of the VM after returns
// the fork the VM is by name. A destroy removes them all.
func TestTwoCommitsThatBothPublishSettleOnOne(t *testing.T) {
	c := newCommitRace(t)
	// The older fork's labels are held until the newer has read the old
	// sandbox, so the newer elects itself; then the older elects itself as
	// the older, and reads the old sandbox too. Both wait at the read until
	// both have made it, then both delete it.
	newerRead := newGate()
	bothRead := meet(2)
	c.f.holdLabels = func(id string) {
		if id == c.forks(1)[0] {
			newerRead.wait()
		}
	}
	commitStep = func(step, fork string) {
		if step != "read" {
			return
		}
		if fork == c.forks(2)[1] {
			newerRead.open()
		}
		bothRead()
	}
	got, errs := c.run(t, 2)
	older, newer := c.forks(2)[0], c.forks(2)[1]
	c.want(t, got, errs, older, newer)
	commitStep = func(_, _ string) {}
	c.f.holdLabels = nil
	vm, err := c.d.Instance(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	next, err := c.d.Commit(t.Context(), vm)
	if err != nil {
		t.Fatal(err)
	}
	if found, err := c.d.Instance(t.Context(), "a"); err != nil || found.ID != next.ID {
		t.Fatalf("the VM after a second commit is %+v, %v, want %s, the commit's", found, err, next.ID)
	}
	if all, err := c.d.Instances(t.Context()); err != nil || len(all) != 1 || all[0].ID != next.ID {
		t.Fatalf("instances after a second commit: %+v, %v, want %s alone", all, err, next.ID)
	}
	if err := c.d.Destroy(t.Context(), next); err != nil {
		t.Fatal(err)
	}
	if left := c.f.liveIDs(); len(left) != 0 {
		t.Fatalf("left after a destroy: %v", left)
	}
}

// interruptAfterRefusedYield is the schedule the review of a3a0cca found:
// two commits publish and the loser's yielded label is refused, so it
// stays published; the winner is committed again, its old sandbox
// deleted, and its fork's published label refused. It returns the left
// fork and the interrupted commit's fork.
func interruptAfterRefusedYield(t *testing.T, c *commitRace) (left, cut string) {
	t.Helper()
	newerRead := newGate()
	bothRead := meet(2)
	c.f.holdLabels = func(id string) {
		if id == c.forks(1)[0] {
			newerRead.wait()
		}
	}
	commitStep = func(step, fork string) {
		if step != "read" {
			return
		}
		if fork == c.forks(2)[1] {
			newerRead.open()
		}
		bothRead()
	}
	c.f.failLabels = func(id string, labels map[string]string) bool {
		return id == c.forks(2)[1] && labels[labelCommit] == phaseYielded
	}
	got, errs := c.run(t, 2)
	winner, left := c.forks(2)[0], c.forks(2)[1]
	for i, err := range errs {
		if err != nil || got[i].ID != winner {
			t.Fatalf("commit %d: %s, %v, want %s", i, got[i].ID, err, winner)
		}
	}
	commitStep = func(_, _ string) {}
	c.f.holdLabels = nil
	vm, err := c.d.Instance(t.Context(), "a")
	if err != nil || vm.ID != winner {
		t.Fatalf("the VM is %+v, %v, want %s", vm, err, winner)
	}
	c.f.failLabels = func(id string, labels map[string]string) bool {
		c.f.mu.Lock()
		defer c.f.mu.Unlock()
		for _, s := range c.f.sandboxes {
			if s.id == id && s.forkedFrom == winner && labels[labelCommit] == phasePublished {
				cut = id
				return true
			}
		}
		return false
	}
	if _, err := c.d.Commit(t.Context(), vm); !errors.Is(err, ErrCommitInterrupted) {
		t.Fatalf("a commit whose published label is refused: %v, want ErrCommitInterrupted", err)
	}
	c.f.failLabels = nil
	return left, cut
}

// TestAnInterruptedCommitNeverExposesAnOlderDisk: after
// interruptAfterRefusedYield, the VM by name, and by the left fork's ID, is
// the interrupted commit's fork, stopped, never the left fork's older disk;
// a call that would use it reports the interruption. A commit through the
// engine, from a fresh lookup by name, recovers it, as disco-vm commit
// does; a remove through the engine, as disco-vm rm does, destroys it.
func TestAnInterruptedCommitNeverExposesAnOlderDisk(t *testing.T) {
	for _, recovers := range []bool{true, false} {
		t.Run(fmt.Sprintf("recover %v", recovers), func(t *testing.T) {
			c := newCommitRace(t)
			left, cut := interruptAfterRefusedYield(t, c)
			ctx := t.Context()
			for _, inst := range []machine.Instance{{Name: "a"}, {Name: "a", ID: left}} {
				if found, err := c.d.sandboxOf(ctx, inst); !errors.Is(err, ErrCommitInterrupted) {
					t.Fatalf("a call to the VM by %+v reaches %s, %v, want ErrCommitInterrupted", inst, found.ID, err)
				}
				if state, err := c.d.State(ctx, inst); err != nil || state != machine.StateStopped {
					t.Fatalf("the state of %+v: %s, %v, want stopped", inst, state, err)
				}
			}
			if all, err := c.d.Instances(ctx); err != nil || len(all) != 1 || all[0].ID != cut {
				t.Fatalf("instances of an interrupted VM: %+v, %v, want %s", all, err, cut)
			}
			e := &engine.Engine{Driver: c.d, Pool: "p"}
			inst, err := e.Get(ctx, "a")
			if err != nil || inst.ID != cut {
				t.Fatalf("the engine's VM by name: %+v, %v, want %s", inst, err, cut)
			}
			if !recovers {
				if err := e.Remove(ctx, inst, false); err != nil {
					t.Fatalf("remove an interrupted VM: %v", err)
				}
				c.f.mu.Lock()
				defer c.f.mu.Unlock()
				for _, s := range c.f.sandboxes {
					if s.status != statusDeleted {
						t.Fatalf("remove left %s", s.id)
					}
				}
				return
			}
			recovered, err := e.Commit(ctx, inst)
			if err != nil || recovered.ID != cut {
				t.Fatalf("recover through the engine: %+v, %v, want %s", recovered, err, cut)
			}
			for _, inst := range []machine.Instance{{Name: "a"}, {Name: "a", ID: left}} {
				if found, err := c.d.sandboxOf(ctx, inst); err != nil || found.ID != cut {
					t.Fatalf("the VM by %+v after recovery is %s, %v, want %s", inst, found.ID, err, cut)
				}
			}
			if found, err := e.Get(ctx, "a"); err != nil || found.ID != cut {
				t.Fatalf("the engine's VM after recovery is %+v, %v, want %s", found, err, cut)
			}
			if err := e.Remove(ctx, recovered, false); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestRecoveryNeverPublishesAForkStillBeingPrepared is the ordering the
// review of 3cf17b2 found: an older commit's fork, labeled a candidate, is
// held renewing its lifecycle, unseen by the listing, while a newer commit
// deletes the old sandbox and has its published label refused. Recovery
// publishes the newer, prepared fork, not the older candidate. The older
// commit then fails its renewal and removes its own fork, or goes on and
// yields to the recovered one; either way the recovered fork is the VM.
func TestRecoveryNeverPublishesAForkStillBeingPrepared(t *testing.T) {
	for _, olderFails := range []bool{true, false} {
		t.Run(fmt.Sprintf("older fails %v", olderFails), func(t *testing.T) {
			c := newCommitRace(t)
			ctx := t.Context()
			var hidden atomic.Bool
			hidden.Store(true)
			held, release := newGate(), newGate()
			// f.mu is held: the older fork is the first made.
			c.f.hideFromSearch = func(id string) bool {
				if !hidden.Load() {
					return false
				}
				for _, s := range c.f.sandboxes {
					if s.forkedFrom == c.inst.ID {
						return id == s.id
					}
				}
				return false
			}
			c.f.renewStep = func(id string) bool {
				if id != c.forks(1)[0] {
					return false
				}
				held.open()
				release.wait()
				return olderFails
			}
			var newer atomic.Value
			newer.Store("")
			c.f.failLabels = func(id string, labels map[string]string) bool {
				if id == c.forks(1)[0] || labels[labelCommit] != phasePublished {
					return false
				}
				newer.Store(id)
				return true
			}
			olderDone := make(chan error, 1)
			go func() {
				_, err := c.d.Commit(ctx, c.inst)
				olderDone <- err
			}()
			held.wait()
			if _, err := c.d.Commit(ctx, c.inst); !errors.Is(err, ErrCommitInterrupted) {
				release.open()
				<-olderDone
				t.Fatalf("the newer commit: %v, want ErrCommitInterrupted", err)
			}
			c.f.failLabels = nil
			// The older candidate is listed from here, so recovery sees it
			// and must pass it over.
			hidden.Store(false)
			e := &engine.Engine{Driver: c.d, Pool: "p"}
			inst, err := e.Get(ctx, "a")
			if err == nil {
				inst, err = e.Commit(ctx, inst)
			}
			release.open()
			olderErr := <-olderDone
			prepared, _ := newer.Load().(string)
			if err != nil || inst.ID != prepared {
				t.Fatalf("recover: %+v, %v, want %s, the prepared fork", inst, err, prepared)
			}
			if olderFails != (olderErr != nil) {
				t.Fatalf("the older commit: %v, want it to fail %v", olderErr, olderFails)
			}
			c.want(t, []machine.Instance{inst}, []error{nil}, prepared)
		})
	}
}

// TestAFailedCommitLeavesTheVMCommittable: a commit that can't read the
// old sandbox once its fork is publishing keeps the fork, labeled
// abandoned, and fails. The VM is still the old sandbox, and the next
// commit is not held up by the kept fork: it wins, removes it, and
// returns its own fork as the VM. One that can't remove it fails before
// it deletes the old sandbox.
func TestAFailedCommitLeavesTheVMCommittable(t *testing.T) {
	c := newCommitRace(t)
	ctx := t.Context()
	var kept string
	commitStep = func(step, fork string) {
		if step == "elected" && kept == "" {
			kept = fork
			c.f.mu.Lock()
			c.f.failRead = c.inst.ID
			c.f.mu.Unlock()
		}
	}
	if _, err := c.d.Commit(ctx, c.inst); err == nil || !strings.Contains(err.Error(), "abandoned") {
		t.Fatalf("a commit that can't read its old sandbox: %v, want it failed with its fork abandoned", err)
	}
	c.f.mu.Lock()
	c.f.failRead = ""
	var phase string
	for _, s := range c.f.sandboxes {
		if s.id == kept {
			phase = s.labels[labelCommit]
		}
	}
	c.f.mu.Unlock()
	if phase != phaseAbandoned {
		t.Fatalf("the kept fork is %q, want %q", phase, phaseAbandoned)
	}
	if found, err := c.d.Instance(ctx, "a"); err != nil || found.ID != c.inst.ID {
		t.Fatalf("the VM after a failed commit: %+v, %v, want the old sandbox %s", found, err, c.inst.ID)
	}
	commitStep = func(_, _ string) {}
	// A commit that can't remove the abandoned fork fails before it
	// deletes the old sandbox, which is still the VM.
	c.f.mu.Lock()
	c.f.failDelete = func(id string) bool { return id == kept }
	c.f.mu.Unlock()
	if _, err := c.d.Commit(ctx, c.inst); err == nil || !strings.Contains(err.Error(), "abandoned") {
		t.Fatalf("a commit that can't remove the abandoned fork: %v, want it failed", err)
	}
	if found, err := c.d.Instance(ctx, "a"); err != nil || found.ID != c.inst.ID {
		t.Fatalf("the VM after that: %+v, %v, want the old sandbox %s", found, err, c.inst.ID)
	}
	c.f.mu.Lock()
	c.f.failDelete = nil
	c.f.mu.Unlock()
	inst, err := c.d.Commit(ctx, c.inst)
	if err != nil {
		t.Fatalf("the next commit: %v", err)
	}
	if inst.ID == kept {
		t.Fatal("the next commit returned the abandoned fork")
	}
	c.want(t, []machine.Instance{inst}, []error{nil}, inst.ID)
}

// TestAnUndoThatCantRemoveItsForkLeavesTheVMCommittable: a commit whose
// fork's lifecycle renewal is refused fails and undoes; with the fork's
// delete refused too, the fork is left labeled yielded. The VM is still
// the old sandbox, and the next commit is not held up by the left fork: it
// removes it and returns its own fork as the VM.
func TestAnUndoThatCantRemoveItsForkLeavesTheVMCommittable(t *testing.T) {
	c := newCommitRace(t)
	ctx := t.Context()
	c.f.mu.Lock()
	c.f.renewStep = func(id string) bool { return id != c.inst.ID }
	c.f.failDelete = func(id string) bool { return id != c.inst.ID }
	c.f.mu.Unlock()
	if _, err := c.d.Commit(ctx, c.inst); err == nil || !strings.Contains(err.Error(), "labeled yielded") {
		t.Fatalf("a commit whose undo can't remove its fork: %v, want it failed with the fork labeled yielded", err)
	}
	c.f.mu.Lock()
	c.f.renewStep, c.f.failDelete = nil, nil
	var left, phase string
	for _, s := range c.f.sandboxes {
		if s.forkedFrom == c.inst.ID && s.status != statusDeleted {
			left, phase = s.id, s.labels[labelCommit]
		}
	}
	c.f.mu.Unlock()
	if phase != phaseYielded {
		t.Fatalf("the left fork %s is %q, want %q", left, phase, phaseYielded)
	}
	if found, err := c.d.Instance(ctx, "a"); err != nil || found.ID != c.inst.ID {
		t.Fatalf("the VM after the failed commit: %+v, %v, want the old sandbox %s", found, err, c.inst.ID)
	}
	inst, err := c.d.Commit(ctx, c.inst)
	if err != nil {
		t.Fatalf("the next commit: %v", err)
	}
	if inst.ID == left {
		t.Fatal("the next commit returned the left fork")
	}
	c.want(t, []machine.Instance{inst}, []error{nil}, inst.ID)
}

// TestALosingForkLeftBehindDoesNotBlockTheVM is the schedule the review of
// 9ff63a9 found: of two commits at once, the winner's publishing write is
// refused, so it undoes, and the loser can't remove its own fork, which is
// left labeled yielded. A third commit is not held up by it: it removes it
// and returns its own fork as the VM. The winner's refused publishing
// write waits until the other commit has lost, so the winner's fork is
// there for the other's election: without that, the winner could undo
// before the other forked, and both would be elected alone.
func TestALosingForkLeftBehindDoesNotBlockTheVM(t *testing.T) {
	c := newCommitRace(t)
	ctx := t.Context()
	lost := newGate()
	var loser atomic.Value
	loser.Store("")
	commitStep = func(step, fork string) {
		if step == "losing" {
			loser.Store(fork)
			lost.open()
		}
	}
	c.f.failLabels = func(_ string, labels map[string]string) bool {
		if labels[labelCommit] != phasePublishing {
			return false
		}
		lost.wait()
		return true
	}
	c.f.failDelete = func(id string) bool { return id == loser.Load() }
	_, errs := c.run(t, 2)
	left, _ := loser.Load().(string)
	if left == "" {
		t.Fatalf("no commit gave way: %v", errs)
	}
	for i, err := range errs {
		if err == nil {
			t.Fatalf("commit %d succeeded, want both to fail", i)
		}
	}
	c.f.mu.Lock()
	c.f.failLabels, c.f.failDelete = nil, nil
	phase := ""
	for _, s := range c.f.sandboxes {
		if s.id == left && s.status != statusDeleted {
			phase = s.labels[labelCommit]
		}
	}
	c.f.mu.Unlock()
	if phase != phaseYielded {
		t.Fatalf("the losing fork %s is %q, want %q left (errors %v)", left, phase, phaseYielded, errs)
	}
	commitStep = func(_, _ string) {}
	if found, err := c.d.Instance(ctx, "a"); err != nil || found.ID != c.inst.ID {
		t.Fatalf("the VM after both failed: %+v, %v, want the old sandbox %s", found, err, c.inst.ID)
	}
	inst, err := c.d.Commit(ctx, c.inst)
	if err != nil {
		t.Fatalf("the third commit: %v", err)
	}
	c.want(t, []machine.Instance{inst}, []error{nil}, inst.ID)
}

// TestAFailedDeleteOfTheOldSandboxKeepsTheFork: a delete that fails may yet
// land, so the commit keeps its fork, abandoned. With the old sandbox still
// there it is the VM, and the next commit removes the fork; if the delete
// lands after all, the fork holds the disk and is recovered.
func TestAFailedDeleteOfTheOldSandboxKeepsTheFork(t *testing.T) {
	for _, landsLate := range []bool{false, true} {
		t.Run(fmt.Sprintf("lands late %v", landsLate), func(t *testing.T) {
			c := newCommitRace(t)
			ctx := t.Context()
			c.f.mu.Lock()
			c.f.failDelete = func(id string) bool { return id == c.inst.ID }
			c.f.mu.Unlock()
			if _, err := c.d.Commit(ctx, c.inst); err == nil || !strings.Contains(err.Error(), "delete its old sandbox") {
				t.Fatalf("a commit whose delete of the old sandbox fails: %v", err)
			}
			c.f.mu.Lock()
			c.f.failDelete = nil
			c.f.mu.Unlock()
			fork := c.forks(1)[0]
			if left := c.f.liveIDs(); !slices.Contains(left, fork) {
				t.Fatalf("left %v, want the fork %s kept", left, fork)
			}
			if found, err := c.d.Instance(ctx, "a"); err != nil || found.ID != c.inst.ID {
				t.Fatalf("the VM: %+v, %v, want the old sandbox %s", found, err, c.inst.ID)
			}
			if landsLate {
				c.f.set(c.inst.ID, func(s *fakeSandbox) { s.status = statusDeleted })
			}
			inst, err := c.d.Commit(ctx, c.inst)
			if err != nil {
				t.Fatalf("the next commit: %v", err)
			}
			if landsLate && inst.ID != fork {
				t.Fatalf("recovered %s, want the fork %s", inst.ID, fork)
			}
			c.want(t, []machine.Instance{inst}, []error{nil}, inst.ID)
		})
	}
}

// TestAnAbandonedForkARecoveryPublishedIsStillTheVM is the schedule the
// review of 619d001 found to lose the VM. The older commit labels its fork
// publishing; the newer, elected while the listing lagged, deletes the old
// sandbox and has its published write refused; a recovery publishes the
// older fork; then the older commit can't read the old sandbox and labels
// its fork abandoned over the published label. The VM is still that fork,
// by name too, and a commit recovers it again.
func TestAnAbandonedForkARecoveryPublishedIsStillTheVM(t *testing.T) {
	c := newCommitRace(t)
	ctx := t.Context()
	newerRead, olderElected, newerRefused, recovered := newGate(), newGate(), newGate(), newGate()
	c.f.holdLabels = func(id string) {
		if id == c.forks(1)[0] {
			newerRead.wait()
		}
	}
	commitStep = func(step, fork string) {
		forks := c.forks(2)
		switch {
		case step == "read" && fork == forks[1]:
			newerRead.open()
			olderElected.wait()
		case step == "elected" && fork == forks[0]:
			olderElected.open()
			recovered.wait()
		}
	}
	c.f.failLabels = func(id string, labels map[string]string) bool {
		if labels[labelCommit] != phasePublished || id != c.forks(2)[1] {
			return false
		}
		newerRefused.open()
		return true
	}
	type result struct {
		got  []machine.Instance
		errs []error
	}
	done := make(chan result, 1)
	go func() {
		got, errs := c.run(t, 2)
		done <- result{got, errs}
	}()
	newerRefused.wait()
	older := c.forks(2)[0]
	e := &engine.Engine{Driver: c.d, Pool: "p"}
	inst, err := e.Get(ctx, "a")
	if err == nil {
		inst, err = e.Commit(ctx, inst)
	}
	if err != nil || inst.ID != older {
		recovered.open()
		<-done
		t.Fatalf("recover: %+v, %v, want %s, the older fork", inst, err, older)
	}
	// The older commit reads the old sandbox now, and the read fails.
	c.f.mu.Lock()
	c.f.failRead = c.inst.ID
	c.f.mu.Unlock()
	recovered.open()
	r := <-done
	c.f.mu.Lock()
	c.f.failRead, c.f.failLabels, c.f.holdLabels = "", nil, nil
	phase := ""
	for _, s := range c.f.sandboxes {
		if s.id == older {
			phase = s.labels[labelCommit]
		}
	}
	c.f.mu.Unlock()
	if phase != phaseAbandoned {
		t.Fatalf("the published fork is %q after the older commit failed, want %q (errors %v)", phase, phaseAbandoned, r.errs)
	}
	commitStep = func(_, _ string) {}
	found, err := c.d.Instance(ctx, "a")
	if err != nil || found.ID != older {
		t.Fatalf("the VM after its fork was abandoned: %+v, %v, want %s", found, err, older)
	}
	if inst, err = e.Commit(ctx, found); err != nil || inst.ID != older {
		t.Fatalf("recover again: %+v, %v, want %s", inst, err, older)
	}
	c.want(t, []machine.Instance{inst}, []error{nil}, older, c.forks(2)[1])
}

// TestTheVMIsTheLatestSettledSandbox: of a VM's sandboxes, a fork not yet
// settled counts once its source is gone, the latest generation holds the
// VM, and the VM is its oldest settled sandbox; with none settled there, the
// commit was interrupted and there is no VM to pick (""). A yielded fork
// never is.
func TestTheVMIsTheLatestSettledSandbox(t *testing.T) {
	d := &Driver{pool: "p"}
	at := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	sb := func(id string, age int, gen, phase string) sandbox {
		labels := map[string]string{labelPool: "p", labelInstance: "a"}
		if gen != "" {
			labels[labelGeneration] = gen
		}
		if phase != "" {
			labels[labelCommit] = phase
		}
		return sandbox{ID: id, Status: statusStopped, Labels: labels, Created: at.Add(time.Duration(age) * time.Second)}
	}
	from := func(fork sandbox, src string) sandbox {
		fork.ForkedFrom = src
		return fork
	}
	for _, tc := range []struct {
		name string
		all  []sandbox
		want string
	}{
		{"a candidate while its source stands", []sandbox{sb("src", 0, "", ""), from(sb("fork", 1, "1", phaseCandidate), "src")}, "src"},
		{"a publishing fork while its source stands", []sandbox{sb("src", 0, "", ""), from(sb("fork", 1, "1", phasePublishing), "src")}, "src"},
		{"a published fork", []sandbox{sb("fork", 1, "1", phasePublished)}, "fork"},
		{"the older of two published forks", []sandbox{sb("newer", 2, "1", phasePublished), sb("older", 1, "1", phasePublished)}, "older"},
		{"a later generation over a left published fork", []sandbox{sb("left", 1, "1", phasePublished), sb("next", 3, "2", phasePublished)}, "next"},
		{"never a yielded fork", []sandbox{sb("yielded", 1, "1", phaseYielded), sb("vm", 2, "1", phasePublished)}, "vm"},
		{"a candidate yield restored, its source gone and nothing published", []sandbox{sb("restored", 1, "1", phaseCandidate)}, ""},
		{"a publishing fork of the latest generation over an older one's published fork", []sandbox{sb("left", 1, "1", phasePublished), sb("cut", 3, "2", phasePublishing)}, ""},
		{"a published fork over a candidate yield restored", []sandbox{sb("restored", 1, "1", phaseCandidate), sb("vm", 2, "1", phasePublished)}, "vm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := d.vms(tc.all)["a"].ID; got != tc.want {
				t.Fatalf("the VM is %q, want %q", got, tc.want)
			}
		})
	}
	if _, ok := d.vms([]sandbox{sb("yielded", 1, "1", phaseYielded)})["a"]; ok {
		t.Fatal("a VM of yielded forks alone, want none")
	}
}

// TestAFailedStartIsTakenBack: a Start that fails once Daytona took its
// start or resume takes back that transition alone: a VM it started is
// stopped, one it resumed paused again, and one running before the call is
// left running. A take-back that fails is reported.
func TestAFailedStartIsTakenBack(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	status := func(id string) string {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, s := range f.sandboxes {
			if s.id == id {
				return s.status
			}
		}
		return ""
	}
	refuse := func(renew, stop bool) {
		f.mu.Lock()
		f.refuseRenew, f.refuseStop = renew, stop
		f.mu.Unlock()
	}

	stopped, err := d.Create(ctx, machine.InstanceSpec{Name: "stopped"})
	if err != nil {
		t.Fatal(err)
	}
	refuse(true, false)
	if _, err := d.Start(ctx, stopped, machine.BootOptions{}); err == nil {
		t.Fatal("a start whose renew was refused succeeded")
	}
	if s := status(stopped.ID); s != statusStopped {
		t.Fatalf("a failed start left a stopped VM %s", s)
	}

	refuse(false, false)
	paused, err := d.Create(ctx, machine.InstanceSpec{Name: "paused", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, paused)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	refuse(true, false)
	if _, err := d.Start(ctx, paused, machine.BootOptions{}); err == nil {
		t.Fatal("a resume whose renew was refused succeeded")
	}
	if s := status(paused.ID); s != statusPaused {
		t.Fatalf("a failed resume left a paused VM %s", s)
	}

	refuse(false, false)
	running, err := d.Create(ctx, machine.InstanceSpec{Name: "running", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	refuse(true, false)
	if _, err := d.Start(ctx, running, machine.BootOptions{}); err == nil {
		t.Fatal("a start whose renew was refused succeeded")
	}
	if s := status(running.ID); s != statusRunning {
		t.Fatalf("a failed start of a running VM left it %s", s)
	}

	refuse(false, false)
	if err := d.stopAndWait(ctx, running.ID); err != nil {
		t.Fatal(err)
	}
	refuse(true, true)
	_, err = d.Start(ctx, running, machine.BootOptions{})
	if err == nil || !strings.Contains(err.Error(), "may still run") {
		t.Fatalf("a start whose take-back failed: %v, want the take-back reported", err)
	}
	refuse(false, false)
}

// TestDestroyReportsAFailedRead: a VM the listing does not show yet is
// read by its ID, and a read that fails for any reason but not found fails
// the destroy, leaving the VM to destroy again, rather than report it gone.
func TestDestroyReportsAFailedRead(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	// The listing lags as it does a create, and the read by ID fails.
	f.mu.Lock()
	var sb *fakeSandbox
	for _, s := range f.sandboxes {
		if s.id == inst.ID {
			sb = s
		}
	}
	sb.listedFrom = time.Now().Add(time.Hour)
	f.failRead = inst.ID
	f.mu.Unlock()
	if err := d.Destroy(ctx, inst); err == nil {
		t.Fatal("a destroy whose read failed reported the VM gone")
	}
	f.mu.Lock()
	left := sb.status
	f.failRead = ""
	f.mu.Unlock()
	if left == statusDeleted {
		t.Fatal("the VM is deleted, yet the destroy failed")
	}
	if err := d.Destroy(ctx, inst); err != nil {
		t.Fatalf("destroy again, the listing still lagging: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if sb.status != statusDeleted {
		t.Fatalf("the VM is %s after the destroy", sb.status)
	}
}

// failingWriter fails every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("the disk is full") }

// TestAWriteErrorFailsWait: a process whose output can't be written still
// has its output read to the end, and Wait returns the write's error, not
// a bare exit 0.
func TestAWriteErrorFailsWait(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	_, err = machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"echo", "hi"}}, nil, failingWriter{}, nil)
	if err == nil || !strings.Contains(err.Error(), "the disk is full") {
		t.Fatalf("exec into a writer that fails: %v, want its error", err)
	}
	var stderr bytes.Buffer
	_, err = machine.Run(ctx, m, machine.ExecRequest{Argv: []string{"sh", "-c", "echo oops >&2"}}, nil, &stderr, failingWriter{})
	if err == nil || !strings.Contains(err.Error(), "stderr") {
		t.Fatalf("exec with a stderr that fails: %v, want its error", err)
	}
}

// TestACopyInSendsFullChunks: a copy in reaches the toolbox in
// execcopy.CopyChunk pieces, not io.Copy's 32 KiB, since each piece is a call.
func TestACopyInSendsFullChunks(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a", Start: &machine.BootOptions{}})
	if err != nil {
		t.Fatal(err)
	}
	m, err := d.Attach(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	const size = 4 << 20
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "big", Mode: 0o644, Size: size}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(bytes.Repeat([]byte{'x'}, size)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	before := f.stdinCalls
	f.mu.Unlock()
	if err := m.CopyTo(ctx, "/tmp/copy", &buf); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	calls := f.stdinCalls - before
	f.mu.Unlock()
	if want := size/execcopy.CopyChunk + 2; calls > want {
		t.Fatalf("a %d-byte copy made %d stdin calls, want at most %d", size, calls, want)
	}
}

// TestAServiceURLHoldsItsToken: a service's URL is a signed preview URL,
// its token in the URL and no header to send, lasting urlLife, with no ID,
// since Daytona revokes no signed URL alone.
func TestAServiceURLHoldsItsToken(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	ctx := t.Context()
	inst, err := d.Create(ctx, machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	svc, err := d.Service(ctx, inst)
	if err != nil {
		t.Fatal(err)
	}
	c := svc.Credential
	if c == nil || !c.InURL() || c.ID != "" {
		t.Fatalf("a credential in the URL with no ID: got one %v, header or ID set", c != nil)
	}
	if err := c.Check(svc.IngressURL, svc.PoolURL); err != nil {
		t.Fatal(err)
	}
	// The expiry is given to the second.
	if life := c.Expires.Sub(before); life < urlLife-2*time.Second || life > urlLife+time.Minute {
		t.Fatalf("a URL that lasts %s, want %s", life, urlLife)
	}
}

// serviceURLs calls Service n times, at once or one after another, checks
// each was given a token of its own, and returns the shortest and longest a
// URL lasts.
func serviceURLs(t *testing.T, d *Driver, inst machine.Instance, n int, atOnce bool) (shortest, longest time.Duration) {
	t.Helper()
	tokens := make([]string, n)
	lives := make([]time.Duration, n)
	var wg sync.WaitGroup
	for i := range n {
		call := func() {
			before := time.Now()
			svc, err := d.Service(t.Context(), inst)
			if err != nil || svc.Credential == nil {
				t.Errorf("call %d: a credential %v, %v", i, svc.Credential != nil, err)
				return
			}
			tokens[i], lives[i] = svc.Credential.Token, svc.Credential.Expires.Sub(before)
		}
		if atOnce {
			wg.Go(call)
		} else {
			call()
		}
	}
	wg.Wait()
	slices.Sort(tokens)
	if got := len(slices.Compact(tokens)); got != n {
		t.Fatalf("%d calls of Service gave %d tokens", n, got)
	}
	return slices.Min(lives), slices.Max(lives)
}

// TestEveryServiceCallGivesItsOwnURL: Daytona gives one token to every ask
// that ends on one second, and calls made back to back or at once still get a
// token each. The first lasts the full hour, and the rest only seconds less
// (vm#416).
func TestEveryServiceCallGivesItsOwnURL(t *testing.T) {
	for name, atOnce := range map[string]bool{"back to back": false, "at once": true} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAPI(t, t.TempDir())
			d := f.driver(t, "p", "")
			inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a"})
			if err != nil {
				t.Fatal(err)
			}
			const calls = 40
			shortest, longest := serviceURLs(t, d, inst, calls, atOnce)
			// The expiry is given to the second.
			if longest < urlLife-2*time.Second || longest > urlLife+time.Minute {
				t.Fatalf("the longest URL lasts %s, want %s", longest, urlLife)
			}
			if shortest < urlLife-2*calls*time.Second {
				t.Fatalf("the shortest of %d URLs lasts %s", calls, shortest)
			}
			if f.urlAsks > 6*calls {
				t.Fatalf("%d calls of Service asked Daytona %d times", calls, f.urlAsks)
			}
		})
	}
}

// TestSlowServiceURLsAtOnceStillGetTheirOwn: where a request takes over a
// second, Daytona's clock has moved on by the next one, and a retry that did
// not allow for it would land on the same taken second until its tries ran
// out.
func TestSlowServiceURLsAtOnceStillGetTheirOwn(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.urlDelay = 1100 * time.Millisecond
	f.mu.Unlock()
	serviceURLs(t, d, inst, 4, true)
	if f.urlAsks > 16 {
		t.Fatalf("4 calls of Service asked Daytona %d times", f.urlAsks)
	}
}

// pinnedDriver is a driver with a VM, on a fake whose next pinned asks all
// end on one second, whatever they ask.
func pinnedDriver(t *testing.T, pinned int) (*fakeAPI, *Driver, machine.Instance) {
	t.Helper()
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "a"})
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// Past urlLife, so no unpinned answer ends there.
	f.pinned, f.pinnedExpiry = pinned, time.Now().Add(urlLife+time.Minute).Truncate(time.Second)
	return f, d, inst
}

// TestAServiceURLThatWouldShareATokenIsAskedAgain: an answer that ends when a
// URL already given does is not given out, and the driver asks again.
func TestAServiceURLThatWouldShareATokenIsAskedAgain(t *testing.T) {
	f, d, inst := pinnedDriver(t, 3)
	serviceURLs(t, d, inst, 2, false)
	// One ask for the first, two repeats and a new second for the second.
	if f.urlAsks != 4 {
		t.Fatalf("asked Daytona %d times, want 4", f.urlAsks)
	}
	if len(d.aimed) != 0 {
		t.Fatalf("left %d seconds aimed at", len(d.aimed))
	}
}

// TestAServiceURLIsGivenUpOn: where every ask repeats a second, Service fails
// after urlTries rather than share a token.
func TestAServiceURLIsGivenUpOn(t *testing.T) {
	f, d, inst := pinnedDriver(t, urlTries+1)
	if _, err := d.Service(t.Context(), inst); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Service(t.Context(), inst); !errors.Is(err, machine.ErrUnavailable) {
		t.Fatalf("every ask ending on a second given out: %v, want ErrUnavailable", err)
	}
	if f.urlAsks != urlTries+1 {
		t.Fatalf("asked Daytona %d times, want %d", f.urlAsks, urlTries+1)
	}
	if len(d.aimed) != 0 {
		t.Fatalf("left %d seconds aimed at", len(d.aimed))
	}
}

// TestAServiceURLNeverLastsUnderTheFloor: with every second down to urlFloor
// taken, Service fails at once rather than give a shorter URL.
func TestAServiceURLNeverLastsUnderTheFloor(t *testing.T) {
	f, d, inst := pinnedDriver(t, 0)
	now := time.Now()
	for life := urlFloor - 5*time.Second; life <= urlLife+5*time.Second; life += time.Second {
		d.claim(inst.ID, now.Add(life))
	}
	if _, err := d.Service(t.Context(), inst); !errors.Is(err, machine.ErrUnavailable) {
		t.Fatalf("no second free above the floor: %v, want ErrUnavailable", err)
	}
	if f.urlAsks != 1 {
		t.Fatalf("asked Daytona %d times, want 1", f.urlAsks)
	}
}

// TestOnlySecondsStillReachableAreKept: an expiry second a later answer can
// still end on is kept, one none can is forgotten, and another sandbox's
// same second is its own.
func TestOnlySecondsStillReachableAreKept(t *testing.T) {
	d := &Driver{}
	at := time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)
	if !d.claim("a", at) || d.claim("a", at) || !d.claim("b", at) {
		t.Fatal("a second is claimed once for each sandbox")
	}
	kept := urlLife - urlFloor + urlLag
	if !d.claim("a", at.Add(kept)) || d.claim("a", at) || d.claim("b", at) {
		t.Fatal("a second a later answer can end on was forgotten")
	}
	if !d.claim("a", at.Add(2*kept+time.Second)) || len(d.given) != 1 {
		t.Fatalf("kept %d seconds, want the latest alone", len(d.given))
	}
}

// TestKillIsBoundedWhileTheSandboxStaysPausing: killLimit bounds the whole
// Kill, the wait for a sandbox still pausing before its stop included, and
// the engine waits longer for it (Capabilities.KillLimit), so a Daytona stop
// still under way is not abandoned and a Kill that runs out returns its own
// error (vm#385).
func TestKillIsBoundedWhileTheSandboxStaysPausing(t *testing.T) {
	if limit := (&Driver{}).Capabilities().KillLimit; limit <= waitLimit {
		t.Fatalf("Capabilities.KillLimit %s, want more than Kill's own bound, %s", limit, waitLimit)
	}
	f, d, inst := startedVM(t)
	t.Cleanup(func() { f.set(inst.ID, func(s *fakeSandbox) { s.status = statusStopped }) })
	sb, err := d.api.sandbox(t.Context(), inst.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.set(inst.ID, func(s *fakeSandbox) { s.status = statusPausing })
	m := newMachine(d.api, sb, inst.Name, pollEvery)
	m.killLimit = 3 * time.Second
	start := time.Now()
	err = m.Kill(context.Background())
	if err == nil || !strings.Contains(err.Error(), "was not stopped within 3s") || !strings.Contains(err.Error(), "may still be running") {
		t.Fatalf("a kill of a sandbox that stays pausing: %v, want an error naming its bound", err)
	}
	if took := time.Since(start); took < m.killLimit || took > m.killLimit+5*time.Second {
		t.Fatalf("a kill bounded by %s returned after %s", m.killLimit, took.Round(time.Second))
	}
}
