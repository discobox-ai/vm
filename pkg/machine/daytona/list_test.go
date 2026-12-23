package daytona

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A pool is listed whole and promptly, with no fence, while Daytona fails, or
// never answers, the read of one VM's network policy. A lookup of that VM by
// name, which reports its fence, fails rather than report it unfenced.
func TestAListOutlastsOneUnreadableFence(t *testing.T) {
	for name, unreadable := range map[string]func(w http.ResponseWriter, r *http.Request){
		"fails": func(w http.ResponseWriter, _ *http.Request) {
			fail(w, http.StatusInternalServerError, "", "network read failed")
		},
		"hangs": func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAPI(t, t.TempDir())
			d := f.driver(t, "p", "")
			var stuck string
			for _, vm := range []string{"a", "b", "c"} {
				inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: vm})
				if err != nil {
					t.Fatal(err)
				}
				fenceAsBefore(f, inst.ID)
				if vm == "b" {
					stuck = inst.ID
				}
			}
			f.mu.Lock()
			f.networkRead = func(w http.ResponseWriter, r *http.Request) bool {
				if r.PathValue("id") != stuck {
					return false
				}
				unreadable(w, r)
				return true
			}
			f.mu.Unlock()

			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if got, err := d.Instance(ctx, "b"); err == nil {
				t.Errorf("the VM whose fence cannot be read is found with egress %+v, want an error", got.Egress)
			}

			ctx, cancel = context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			began := time.Now()
			all, err := d.Instances(ctx)
			if err != nil || len(all) != 3 {
				t.Fatalf("listed %d of 3 VMs after %s while one VM's fence cannot be read: %v", len(all), time.Since(began).Round(time.Millisecond), err)
			}
			for _, inst := range all {
				if inst.Egress != nil {
					t.Errorf("the list reports %s fenced %s, and a list reports no fence", inst.Name, inst.Egress)
				}
			}
		})
	}
}

// A list reports the state of a sandbox whose status is settled, and none for
// one that is starting, stopping, or in a status the driver does not know.
func TestAListReportsSettledStatesAlone(t *testing.T) {
	f := newFakeAPI(t, t.TempDir())
	d := f.driver(t, "p", "")
	inst, err := d.Create(t.Context(), machine.InstanceSpec{Name: "vm"})
	if err != nil {
		t.Fatal(err)
	}
	for status, want := range map[string]machine.State{
		statusRunning: machine.StateRunning,
		statusPaused:  machine.StatePaused,
		statusPausing: machine.StatePaused,
		statusStopped: machine.StateStopped,
		statusFailed:  machine.StateStopped,
		statusLost:    machine.StateStopped,
		"queued":      "", "pending": "", "assigned": "", "booting": "",
		statusStopping: "", "novel": "",
	} {
		f.mu.Lock()
		f.sandboxes[0].status = status
		f.mu.Unlock()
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
