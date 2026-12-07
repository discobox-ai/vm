package machine_test

import (
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// TestCredentialCheck: a credential a request can carry passes, in a header
// or in its URLs; one it can't is refused, and the error carries no token.
func TestCredentialCheck(t *testing.T) {
	const token = "s3cr3tt0k3n"
	signed := "https://7302-" + token + ".proxy.example"
	expires := time.Now().Add(time.Hour)
	for _, c := range []struct {
		name string
		cred machine.Credential
		urls []string
		ok   bool
	}{
		{"in a header", machine.Credential{Header: "X-Archil-Token", Token: token, Expires: expires}, []string{"https://a.example"}, true},
		{"in the hostname", machine.Credential{Token: token, Expires: expires}, []string{signed}, true},
		{"in the query", machine.Credential{Token: token, Expires: expires}, []string{"https://a.example/?sig=" + token}, true},
		{"in every URL, an empty one skipped", machine.Credential{Token: token, Expires: expires}, []string{signed, "", signed + "/x"}, true},
		{"no token", machine.Credential{Header: "X-Archil-Token", Expires: expires}, nil, false},
		{"no header, and no URL", machine.Credential{Token: token, Expires: expires}, nil, false},
		{"no header, and only empty URLs", machine.Credential{Token: token, Expires: expires}, []string{"", ""}, false},
		{"no header, in a URL whose last labels hold it", machine.Credential{Token: token, Expires: expires}, []string{"https://x." + token + ".io"}, true},
		{"no header, and in no URL", machine.Credential{Token: token, Expires: expires}, []string{"https://7302-other.proxy.example"}, false},
		{"no header, in one URL of two", machine.Credential{Token: token, Expires: expires}, []string{signed, "https://pool.example/" + "x"}, false},
		{"no header, missing from a URL whose last labels look like it", machine.Credential{Token: token, Expires: expires}, []string{signed, "https://x." + token[:5] + ".io"}, false},
		{"a header that is no name", machine.Credential{Header: "X Token", Token: token, Expires: expires}, nil, false},
		{"a token that is no header value", machine.Credential{Header: "X-Token", Token: "a\r\nb", Expires: expires}, nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := c.cred.Check(c.urls...)
			if (err == nil) != c.ok {
				t.Fatalf("Check(%v) = %v, want ok %v", c.urls, err, c.ok)
			}
			if err != nil && strings.Contains(err.Error(), token) {
				t.Fatalf("the error carries the token: %v", err)
			}
		})
	}
}

func TestCredentialInURL(t *testing.T) {
	if !(machine.Credential{Token: "t"}).InURL() || (machine.Credential{Header: "X-T", Token: "t"}).InURL() {
		t.Fatal("InURL is not Header being empty")
	}
}
