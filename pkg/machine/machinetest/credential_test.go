package machinetest

import (
	"context"
	"errors"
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
	refused(ctx, t, Config{}, true, "with a wrong token in it", withToken(u, token, wrongToken(token)), nil)
	refused(ctx, t, Config{}, true, "with its token removed", withToken(u, token, ""), nil)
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

// TestRefusedByAnEdgeThatSetsACookie runs those checks against a stand-in
// for Boat's edge: the token in the URL is answered with a cookie and a
// redirect that drops it, a request with the cookie reaches the service,
// and any other is answered 404. The URL as given is answered, and a
// cookie one GET was given does not answer another's wrong token.
func TestRefusedByAnEdgeThatSetsACookie(t *testing.T) {
	const token, cookie = "a1b2c3d4e5f6", "signed-a1b2"
	edge := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("_token") == token {
			q.Del("_token")
			http.SetCookie(w, &http.Cookie{Name: "_port_auth", Value: cookie, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
			r.URL.RawQuery = q.Encode()
			http.Redirect(w, r, r.URL.RequestURI(), http.StatusFound) //nolint:gosec // G710: a path of this edge's own, as Boat's redirect is
			return
		}
		if c, err := r.Cookie("_port_auth"); err != nil || c.Value != cookie {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer edge.Close()
	ctx := context.Background()
	cred := &machine.Credential{Token: token}
	u := edge.URL + "/?_token=" + token + "&_generation=1"
	if code, err := urlStatus(ctx, edge.Client(), u, cred); err != nil || code != http.StatusOK {
		t.Fatalf("GET the URL as given: %d, %v", code, err)
	}
	refused(ctx, t, Config{URLClient: edge.Client(), URLRefusalStatus: http.StatusNotFound}, true, "with a wrong token in it", withToken(u, token, wrongToken(token)), nil)
	refused(ctx, t, Config{URLClient: edge.Client(), URLRefusalStatus: http.StatusNotFound}, true, "with its token removed", withToken(u, token, ""), nil)
}

// TestRefusalByShape: where the credential goes in a header, a URL is
// refused only by 401, as before URL credentials; where it is in the URL,
// by 401, 403, or a failed connection, and by the status a driver's runs
// name for its provider's edge.
func TestRefusalByShape(t *testing.T) {
	dns := errors.New("no such host")
	for _, c := range []struct {
		inURL bool
		also  int
		code  int
		err   error
		want  bool
	}{
		{false, 0, http.StatusUnauthorized, nil, true},
		{false, 0, http.StatusForbidden, nil, false},
		{false, 0, 0, dns, false},
		{false, 0, http.StatusOK, nil, false},
		{false, http.StatusNotFound, http.StatusNotFound, nil, false},
		{true, 0, http.StatusUnauthorized, nil, true},
		{true, 0, http.StatusForbidden, nil, true},
		{true, 0, 0, dns, true},
		{true, 0, 0, context.Canceled, false},
		{true, 0, http.StatusOK, nil, false},
		{true, 0, http.StatusNotFound, nil, false},
		{true, http.StatusNotFound, http.StatusNotFound, nil, true},
		{true, http.StatusNotFound, http.StatusConflict, nil, false},
		{true, http.StatusNotFound, http.StatusOK, nil, false},
	} {
		if got := refusal(c.inURL, c.also, c.code, c.err); got != c.want {
			t.Errorf("refusal(inURL %v, %d, %d, %v) = %v, want %v", c.inURL, c.also, c.code, c.err, got, c.want)
		}
	}
}
