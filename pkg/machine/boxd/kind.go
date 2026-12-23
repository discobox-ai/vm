package boxd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/discobox-ai/vm/pkg/machine/boxd/internal/boxdapi"
)

// keyKind is which of boxd's two kinds of credential the driver holds, which
// decides what its machines are (ADR 26-12-22-440).
type keyKind string

const (
	// kindMember acts as a person: its machines are private to them. A
	// `boxd login` session's token counts as one.
	kindMember keyKind = "member"
	// kindOrg acts for no person: it reaches only the org's shared
	// machines, which every member of the org can open a shell on.
	kindOrg keyKind = "org"
)

// kindCache is the kind last read, and the token boxd judged it by. It is
// kept for the token and not for the API key, which may be a stand-in: the
// real key behind it can be replaced by one of the other kind, and only the
// token it is exchanged for changes.
type kindCache struct {
	mu     sync.Mutex
	bearer string
	kind   keyKind
}

// last is the kind last read, or kindMember when none has been.
func (k *kindCache) last() keyKind {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.kind == "" {
		return kindMember
	}
	return k.kind
}

// known reports whether a kind has been read.
func (k *kindCache) known() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.kind != ""
}

// keyKind is the driver's credential and its kind: the one remembered for
// its token, or else read now. The kind of a token the key source answered
// (credential.given) is always read, since its text says nothing of which
// token boxd gets. The key may be replaced at any time, so a call that
// depends on the kind is made with this credential (withCredential).
func (d *Driver) keyKind(ctx context.Context) (credential, keyKind, error) {
	cred, kind, _, err := d.currentKind(ctx, true)
	return cred, kind, err
}

// currentKind is the driver's current credential and its kind: with remembered,
// the kind kept for its token where there is one, and else readKind's answer,
// with the secrets. A token another process saved may be one boxd no longer
// takes, so where boxd refuses it the kind is read once more, with a new token
// (ADR 26-12-21-618 §5). readKind pins its credential, so the call itself is
// not made again. Both waits for a token are at most tokenWait together.
func (d *Driver) currentKind(ctx context.Context, remembered bool) (credential, keyKind, []*boxdapi.VarItem, error) {
	started := time.Now()
	cred, err := d.api.credential(ctx, tokenWait)
	if err != nil {
		return credential{}, "", nil, err
	}
	left := tokenWait - time.Since(started)
	if remembered && !cred.given {
		d.kind.mu.Lock()
		bearer, kind := d.kind.bearer, d.kind.kind
		d.kind.mu.Unlock()
		if kind != "" && bearer == cred.bearer {
			return cred, kind, nil, nil
		}
	}
	kind, secrets, err := d.readKind(ctx, cred)
	if cred.saved && errors.Is(err, machine.ErrUnauthorized) {
		if cred, err = d.api.credential(ctx, left); err != nil {
			return credential{}, "", nil, err
		}
		kind, secrets, err = d.readKind(ctx, cred)
	}
	return cred, kind, secrets, err
}

// checkKind reads the kind of cred again, after a create made for a key of the
// given kind, and fails when it is another now: the machine may be shared
// where it should be private, or private where it should be shared.
func (d *Driver) checkKind(ctx context.Context, cred credential, kind keyKind) error {
	now, _, err := d.readKind(ctx, cred)
	if err != nil {
		return err
	}
	if now != kind {
		return fmt.Errorf("boxd: the key was replaced during the create: it was a key of kind %s, and is one of kind %s now", kind, now)
	}
	return nil
}

// readKind lists the org's secrets, and learns the credential's kind from
// whether boxd lets it: boxd documents that a member key may list them and an
// org key may not. PermissionDenied is an org key's answer, when it came over
// gRPC (answeredByGRPC); any other failure says nothing of the kind, and is
// returned. The secrets are a member's; an org key sees none.
//
// boxd puts the kind in some tokens too, as the claim scope_kind, which it
// does not document. The driver does not need it, but a claim that disagrees
// with the listing is an error: the machines would be private where they
// should be shared, or shared where they should be private.
func (d *Driver) readKind(ctx context.Context, cred credential) (keyKind, []*boxdapi.VarItem, error) {
	account, err := d.api.Account()
	if err != nil {
		return "", nil, err
	}
	// The call is made with this credential, even if the key is replaced
	// meanwhile, so the answer is about the one it is kept for.
	var header, trailer metadata.MD
	vars, err := account.ListVars(withCredential(ctx, cred), &boxdapi.ListVarsRequest{Kind: "secret"},
		grpc.Header(&header), grpc.Trailer(&trailer))
	kind := kindMember
	switch {
	case status.Code(err) == codes.PermissionDenied && answeredByGRPC(header, trailer):
		kind = kindOrg
	case err != nil:
		return "", nil, fmt.Errorf("boxd: list the secrets, which tells an org key from a member key: %w", err)
	}
	if claim := scopeKind(cred.bearer); (claim == kindMember || claim == kindOrg) && claim != kind {
		return "", nil, fmt.Errorf("boxd: cannot tell the kind of this key: its token says %s, and boxd's answer to listing the secrets says %s", claim, kind)
	}
	d.kind.mu.Lock()
	d.kind.bearer, d.kind.kind = cred.bearer, kind
	d.kind.mu.Unlock()
	return kind, vars.GetVars(), nil
}

// answeredByGRPC reports whether a call's answer came from a gRPC server.
// gRPC also reports a plain HTTP 403 as PermissionDenied, and a proxy in the
// path, such as one that approves each request, answers with one: read as
// boxd's, it would make a member key's machines shared with the whole org.
// gRPC keeps the content type of a gRPC answer, in the trailer when the
// answer is an error alone, and keeps nothing of any other.
func answeredByGRPC(header, trailer metadata.MD) bool {
	return len(header.Get("content-type")) > 0 || len(trailer.Get("content-type")) > 0
}

// scopeKind is a JWT's scope_kind claim, or empty when the token has none or
// is not a JWT. The token is boxd's own, read and not verified.
func scopeKind(token string) keyKind {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		ScopeKind string `json:"scope_kind"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return keyKind(claims.ScopeKind)
}

// checkShared fails when boxd does not report the machine shared with an org.
// An org key's machine that is private is one the key may not find again.
func checkShared(ctx context.Context, api boxdapi.BoxdApiClient, vm string) error {
	info, err := api.GetVm(ctx, &boxdapi.GetVmRequest{VmId: vm})
	if err != nil {
		return fmt.Errorf("boxd: read whether %s is shared: %w", vm, err)
	}
	if info.GetOrg() == "" {
		return fmt.Errorf("boxd: %s was made with an org key, and boxd does not report it shared with the org", vm)
	}
	return nil
}
