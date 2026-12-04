package machinetest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestRefusedWithATokenInTheURL runs credentialed-url's checks for a token
// that is part of the URL against a stand-in for a provider's edge, which
// answers only a path holding the token, and refuses any other with 401:
// a wrong token, and none, are refused, and the URL as given is answered.
func TestRefusedWithATokenInTheURL(t *testing.T) {
	const token = "a1b2c3d4e5f6"
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Any-Token") != "" {
			t.Errorf("a request for a URL credential sent a header")
		}
		if !strings.HasPrefix(r.URL.Path, "/s/"+token+"/") {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer edge.Close()
	ctx := context.Background()
	cred := &machine.Credential{Token: token}
	u := edge.URL + "/s/" + token + "/"
	if err := cred.Check(u); err != nil {
		t.Fatal(err)
	}
	refused(ctx, t, nil, "with a wrong token in it", withToken(u, token, wrongToken(token)), nil)
	refused(ctx, t, nil, "with its token removed", withToken(u, token, ""), nil)
	if code, err := urlStatus(ctx, nil, u, cred); err != nil || code != http.StatusOK {
		t.Fatalf("GET the URL as given: %d, %v", code, err)
	}
	if w := wrongToken(token); len(w) != len(token) || w == token || strings.ContainsAny(w, "/?#.@:") {
		t.Fatalf("wrongToken(%q) = %q", token, w)
	}
	if got := redactURL(u, cred); strings.Contains(got, token) {
		t.Fatalf("redactURL left the token in: %s", got)
	}
}
