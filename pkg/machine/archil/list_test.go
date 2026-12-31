package archil

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A pool is listed whole and promptly while Archil fails, or never answers,
// the read of one VM's network policy. A lookup of that VM by name, which
// reports its fence, fails rather than report it unfenced.
func TestAListOutlastsOneUnreadableFence(t *testing.T) {
	for name, unreadable := range map[string]func(w http.ResponseWriter, r *http.Request){
		"fails": func(w http.ResponseWriter, _ *http.Request) {
			fail(w, http.StatusInternalServerError, "", "network read failed")
		},
		"hangs": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) {
			f, d := fakeDriver(t, "p")
			if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: "target"}); err != nil {
				t.Fatal(err)
			}
			var stuck string
			for _, vm := range []string{"a", "b", "c"} {
				inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: vm, Egress: &machine.EgressTo{Instance: "target"}})
				if err != nil {
					t.Fatal(err)
				}
				if vm == "b" {
					stuck = inst.ID
				}
			}
			f.set(func() {
				f.networkRead = func(w http.ResponseWriter, r *http.Request) bool {
					if r.PathValue("sid") != stuck {
						return false
					}
					unreadable(w, r)
					return true
				}
			})

			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if got, err := d.Instance(ctx, "b"); err == nil {
				t.Errorf("the VM whose fence cannot be read is found with egress %+v, want an error", got.Egress)
			}

			ctx, cancel = context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			began := time.Now()
			all, err := d.Instances(ctx)
			if err != nil || len(all) != 4 {
				t.Fatalf("listed %d of 4 VMs after %s while one VM's fence cannot be read: %v", len(all), time.Since(began).Round(time.Millisecond), err)
			}
			for _, inst := range all {
				if inst.Egress != nil {
					t.Errorf("the list reports %s fenced to %s, and a list reports no fence", inst.Name, inst.Egress)
				}
			}
		})
	}
}

// Listing a pool and learning every VM's state takes as many requests for
// 300 VMs as for 1, where Archil does not page the list.
func TestListingStatesTakesTheSameRequestsForOneVMAndForMany(t *testing.T) {
	requests := map[int]int64{}
	for _, n := range []int{1, 300} {
		f, d := fakeDriver(t, "p")
		for i := range n {
			if _, err := d.Create(t.Context(), machine.InstanceSpec{Name: fmt.Sprintf("vm%d", i)}); err != nil {
				t.Fatal(err)
			}
		}
		f.set(func() { f.pageSize = 0 })
		var count atomic.Int64
		next := f.srv.Config.Handler
		f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			count.Add(1)
			next.ServeHTTP(w, r)
		})
		all, err := d.Instances(t.Context())
		if err != nil || len(all) != n {
			t.Fatalf("listed %d of %d VMs: %v", len(all), n, err)
		}
		for _, inst := range all {
			if inst.State != machine.StateStopped {
				t.Fatalf("the list reports %s as %q, want stopped", inst.Name, inst.State)
			}
		}
		requests[n] = count.Load()
	}
	if requests[1] != requests[300] {
		t.Errorf("requests to list with states: %d for 1 VM, %d for 300", requests[1], requests[300])
	}
}

// A list reports the state of a sandbox whose status is settled, and none for
// one that is between states or whose status the driver does not know.
func TestAListReportsSettledStatesAlone(t *testing.T) {
	f, d := fakeDriver(t, "p")
	inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	for status, want := range map[string]machine.State{
		"running": machine.StateRunning,
		"paused":  machine.StatePaused,
		"pausing": machine.StatePaused,
		"stopped": machine.StateStopped,
		"exited":  machine.StateStopped,
		"failed":  machine.StateStopped,
		"pending": "", "stopping": "", "novel": "",
	} {
		f.set(func() { f.sandboxes[0].status = status })
		all, err := d.Instances(t.Context())
		if err != nil || len(all) != 1 || all[0].ID != inst.ID || all[0].State != want {
			t.Errorf("a %s sandbox is listed as %+v, %v; want state %q", status, all, err, want)
		}
		if want == "" {
			continue
		}
		// What the list does report is what State answers.
		if state, err := d.State(t.Context(), inst); err != nil || state != want {
			t.Errorf("a %s sandbox reads %q, %v; the list reports %q", status, state, err, want)
		}
	}
	got, err := d.Instance(t.Context(), "vm")
	if err != nil || got.State != "" {
		t.Errorf("a lookup reports the state %q, %v; only a list reports one", got.State, err)
	}
}
