package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Commands that share a root exchange boxd's key once between them. One whose
// token directory cannot be used says so, naming it and no token, and goes on.
func TestCommandsShareAnExchangedToken(t *testing.T) {
	var exchanges atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"token":"live-%d","expires_at":%d}`, exchanges.Add(1), time.Now().Add(time.Hour).Unix())
	}))
	t.Cleanup(server.Close)
	for name, value := range map[string]string{
		"BOXD_API_KEY": "bxd_secret", "BOXD_REGION": "fra", "BOXD_TOKEN_URL": server.URL,
		// Nothing answers here, so each command fails once it has a token.
		"BOXD_GRPC_ADDR": "127.0.0.1:1",
	} {
		t.Setenv(name, value)
	}
	var warnings bytes.Buffer
	was := stderr
	stderr = &warnings
	t.Cleanup(func() { stderr = was })

	root := t.TempDir()
	list := func(root string) {
		t.Helper()
		if code := Main([]string{"--driver", "boxd", "--root", root, "ls"}, nil); code == 0 {
			t.Fatal("ls succeeded with no boxd to ask")
		}
	}
	for range 3 {
		list(root)
	}
	if n := exchanges.Load(); n != 1 {
		t.Errorf("3 commands made %d exchanges, want 1", n)
	}
	if warnings.Len() != 0 {
		t.Errorf("warned: %s", &warnings)
	}
	entries, err := filepath.Glob(filepath.Join(root, "cache", "cli", "tokens", "*.json"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("entries %v: %v, want one", entries, err)
	}
	if data, err := os.ReadFile(entries[0]); err != nil || !strings.Contains(string(data), "live-1") || strings.Contains(string(data)+entries[0], "bxd_") {
		t.Errorf("the entry has the key, or not the token: %v", err)
	}

	blocked := t.TempDir()
	dir := filepath.Join(blocked, "cache", "cli", "tokens")
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	list(blocked)
	if got := warnings.String(); strings.Count(got, "warning") != 1 || !strings.Contains(got, dir) || strings.Contains(got, "live-") {
		t.Errorf("warned %q, want one warning that names %s and no token", got, dir)
	}
	if n := exchanges.Load(); n != 2 {
		t.Errorf("%d exchanges, want 2: a command with no cache makes its own", n)
	}
}
