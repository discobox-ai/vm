package archil

import (
	"context"
	"net/http"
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
