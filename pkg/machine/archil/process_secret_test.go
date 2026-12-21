package archil

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestAFailedProcessDialKeepsItsURLsTokenOut: the signed URL is a bearer
// credential for the sandbox, and callers log the errors a dial returns.
func TestAFailedProcessDialKeepsItsURLsTokenOut(t *testing.T) {
	for _, tc := range []struct {
		name string
		// url is the signed URL, given the server's host.
		url string
		// process answers the handshake; cancel ends the dial's context.
		process func(w http.ResponseWriter, cancel context.CancelFunc)
		is      error
	}{
		{"canceled", "ws://%s/process?token=secret", func(_ http.ResponseWriter, cancel context.CancelFunc) { cancel() }, context.Canceled},
		{"connection closed", "ws://%s/process?token=secret", func(http.ResponseWriter, context.CancelFunc) { panic(http.ErrAbortHandler) }, io.EOF},
		{"handshake refused", "ws://%s/process?token=secret", func(w http.ResponseWriter, _ context.CancelFunc) { w.WriteHeader(http.StatusForbidden) }, nil},
		{"handshake stays unauthorized", "ws://%s/process?token=secret", func(w http.ResponseWriter, _ context.CancelFunc) { w.WriteHeader(http.StatusUnauthorized) }, machine.ErrUnavailable},
		{"redirected", "ws://%s/process?token=secret", redirect("/process?token=secret"), nil},
		{"redirected to a URL that does not parse", "ws://%s/process?token=secret", redirect("/%zz?token=secret"), nil},
		{"URL does not parse", "ws://%s/%%zz?token=secret", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/sandboxes/sb1/connections" {
					_, _ = fmt.Fprintf(w, `{"success":true,"data":{"url":%q}}`, fmt.Sprintf(tc.url, r.Host))
					return
				}
				tc.process(w, cancel)
				if errors.Is(tc.is, context.Canceled) {
					<-r.Context().Done()
				}
			}))
			defer srv.Close()
			a := &api{base: srv.URL, keys: machine.StaticKey(machine.Key{Driver: "archil", Secret: "k"}), http: srv.Client()}
			conn, err := a.dialProcess(ctx, "sb1")
			if err == nil {
				_ = conn.CloseNow()
				t.Fatal("the dial succeeded, want an error")
			}
			if strings.Contains(err.Error(), "secret") {
				t.Errorf("the error holds the signed URL's token: %v", err)
			}
			if tc.is != nil && !errors.Is(err, tc.is) {
				t.Errorf("the error is %v, want it to wrap %v", err, tc.is)
			}
		})
	}
}

// redirect answers a handshake with a redirect to location.
func redirect(location string) func(http.ResponseWriter, context.CancelFunc) {
	return func(w http.ResponseWriter, _ context.CancelFunc) {
		w.Header().Set("Location", location)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}
}

// TestAProcessDialFollowsNoRedirect: a client that follows one sends the
// signed URL to the new address as the Referer.
func TestAProcessDialFollowsNoRedirect(t *testing.T) {
	var followed atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/sandboxes/sb1/connections" {
			_, _ = fmt.Fprintf(w, `{"success":true,"data":{"url":"ws://%s/process?token=secret"}}`, r.Host)
			return
		}
		redirect(other.URL)(w, nil)
	}))
	defer srv.Close()
	a := &api{base: srv.URL, keys: machine.StaticKey(machine.Key{Driver: "archil", Secret: "k"}), http: srv.Client()}
	conn, err := a.dialProcess(t.Context(), "sb1")
	if err == nil {
		_ = conn.CloseNow()
		t.Fatal("the dial succeeded, want an error")
	}
	if n := followed.Load(); n != 0 {
		t.Errorf("the dial followed the redirect %d times, want none", n)
	}
}
