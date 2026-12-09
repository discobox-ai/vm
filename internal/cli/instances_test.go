package cli

import (
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"
)

// A credential's expiry prints as RFC 3339 in UTC, and a shared one's, with
// no expiry, as never.
func TestExpiry(t *testing.T) {
	at := time.Date(2026, 12, 9, 22, 0, 0, 0, time.FixedZone("x", 3600))
	if got := expiry(&machine.Credential{Token: "t", Expires: at}); got != "2026-12-09T21:00:00Z" {
		t.Errorf("expiry of a credential expiring %s: %q", at, got)
	}
	if got := expiry(&machine.Credential{Token: "t"}); got != "never" {
		t.Errorf("expiry of a credential with none: %q, want never", got)
	}
}
