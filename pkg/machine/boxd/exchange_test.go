package boxd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/internal/tokenfile"
	"github.com/discobox-ai/vm/pkg/machine"
)

// TestProcessesWithOneKeyExchangeItOnce checks that drivers made one after
// another with the same API key, as each disco-vm process makes its own,
// exchange it for a token once between them: boxd allows 30 exchanges a
// minute per source IP, and a JWT lives an hour.
func TestProcessesWithOneKeyExchangeItOnce(t *testing.T) {
	d, fake := fakeDriver(t, t.TempDir())
	ctx := t.Context()
	key, err := d.IssueKey(ctx, machine.IssueRequest{Name: "cli", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	var exchanges atomic.Int64
	tokens := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchanges.Add(1)
		fake.serveTokens(w, r)
	}))
	t.Cleanup(tokens.Close)
	fake.tokenURL = tokens.URL
	dir := filepath.Join(t.TempDir(), "tokens")
	for range 3 {
		fake.tokens = tokenfile.New(dir, func(err error) { t.Error(err) })
		process := fakeKeyed(t, fake, machine.DefaultPool, func(context.Context) (machine.Key, error) { return key, nil })
		if _, err := process.Instances(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := exchanges.Load(); n != 1 {
		t.Fatalf("3 processes with one key exchanged it %d times, want 1", n)
	}
}
