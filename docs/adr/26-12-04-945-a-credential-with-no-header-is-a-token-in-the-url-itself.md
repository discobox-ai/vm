# 26-12-04-945 — A credential with no header is a token in the URL itself

- **Status**: Accepted (supersedes in part 26-11-17-311, its §3 credential
  always in a header; §3's 311 §4 held for a token in the URL, and §4's
  refusal of a wrong one by 401 or 403, superseded for Boat by
  [26-12-08-916](26-12-08-916-a-boat-vm-is-a-sandbox-its-labels-name-and-its-guest-is-reached-over-ssh.md) §8)
- **Date**: 2026-12-04

Accepted by the owner by merging #270, 2026-12-07.

## Context

26-11-17-311 §3 lets a driver's URLs answer only a credential it mints,
given beside them in `Service`: `machine.Credential{Header, Token,
Expires}`, the token sent in the named header. Archil is the one driver that
mints one (`X-Archil-Token`).

Not every provider takes its token in a header. From the shortlist's
providers' documents (read Dec 4, 2026, none yet seen on the providers):

- **In a header:** Archil, E2B, Modal, Northflank.
- **In the URL:** Daytona's signed preview URL
  (`GET /api/sandbox/{id}/ports/{port}/signed-preview-url?expiresInSeconds=`)
  is `https://{port}-{token}.{proxyDomain}`, minted per call, expiring, and
  expirable early (`.../signed-preview-url/{token}/expire`). Cloudflare's
  sandboxes put theirs in the URL too.

A signed URL meets 311 §4 as it stands: minted per call, finite,
revocable. What it can't do is fit §3's shape, since there is no header to
name. The owner asked for a better model than the current one if one
turned up (Discord, Dec 3, 2026), and on Dec 4 for a PR with a possible one.

Since then (Dec 5, 2026) the daytona driver moved to Daytona's v2 platform
(#263, 26-12-03-271 as rewritten). There its URLs need no change of model:
it gives the private preview URL with a sandbox access token minted per
call for that port alone, in `X-Daytona-Preview-Token`, expiring after
24 h. What that token can't be is revoked: Daytona revokes no token it
signs. v2's signed preview URLs (`POST
/sandboxes/{id}/ports/{port}/signed-preview-urls`, `https://{port}-{token}.{domain}`)
are revoked together (`POST /sandboxes/{id}/signed-preview-urls/revoke`),
and still carry their token in the hostname. So this ADR is what Daytona
needs to give URLs whose credential a commit or a destroy revokes, no
longer what it needs to give URLs at all.

## Decision

1. **An empty `Credential.Header` means the token is part of every URL it
   came with.** A request carries nothing more. `Token` is the secret as it
   is written in the URL, so a holder can find it there and keep it out of
   logs. `Expires` keeps its meaning. No field is added, and a credential
   in a header is unchanged.
2. **`Credential.Check(urls...)` says whether a request can carry a
   credential.** It refuses no token; for a header, a header name that isn't
   one or a token that isn't one header value; for no header, a token some
   URL doesn't hold, or no URL to hold it. Its errors never hold the token,
   nor a URL that may. An empty header that is a mistake, rather than a URL
   credential, is caught here, since its token is then in no URL.
   `Credential.InURL()` reads the case.
3. **311 §4 holds unchanged for a URL credential:** a new one per `Service`
   call, a finite life, none kept by the driver, all revoked when the
   machine is destroyed, upgraded or committed, and a fork answering none
   of its source's.
4. **Conformance (`credentialed-url`) checks both shapes.** For a URL
   credential: `Check` passes on the `Service`'s URLs; the URL with a wrong
   token in it, and with the token removed, is refused before the guest
   (401 or 403, or no connection, since another token in a hostname may
   name no host); the URL as given is answered; and after a commit the old
   URL is refused. A header credential is checked as before.
5. **The CLI's `url --credential`** prints `(in the URL)` and the expiry in
   place of `HEADER: TOKEN`.

This supersedes 311 §3 in part: its `Credential` "the token in the header
`Header` names" becomes "in that header, or in the URL where `Header` is
empty".

## Alternatives rejected

- **A field for where the token goes** (`In: header|url`, or a `Query`
  name beside `Header`). It says the same as an empty header, with one more
  field every holder must read, and a zero value that must still mean
  something. `Check` catches the empty header that a field would guard
  against.
- **The signed URL alone, with no `Credential`.** A holder couldn't tell
  that the URL is a secret that expires, nor when to ask for a new one,
  and `URLs.Credential` would be true with no credential to show for it.
- **Daytona's plain preview token as a header credential.** On v0 it is one
  per sandbox, never expires, and nothing revokes it short of the sandbox's
  delete, which 311 §4 refuses. (v2's access tokens do expire, and the v2
  driver gives one; see the Context.)

## Consequences

- A URL credential is more exposed than a header one. In a hostname it is
  in the provider's DNS queries and in the TLS SNI, in the clear; in a query
  it reaches access logs. Its short life and early expiry are what bound
  that, so a driver giving one must keep the life short.
- discobox refuses a credential with no header today. `heldCredential`
  checks the header name (`sandboxconfig.ValidateEdgeCredential`), the pool
  edge file takes it for half a credential (`proxy/bridge/edge.go`), and
  `edgeCredential.RoundTrip` would set a header with no name. So a
  discobox that hasn't learned this fails closed, refusing the URL,
  rather than sending the token anywhere. It must learn it (skip the header
  where the token is in the URL) before a driver that gives one serves it.
- No driver gives one yet. The daytona driver can move to signed preview
  URLs once this is accepted, so a commit or a destroy revokes its
  credentials, and the URL path of `credentialed-url` first runs against a
  driver then; until then a stand-in edge proves it
  (`TestRefusedWithATokenInTheURL`).
