# 26-12-10-803 — daytona's service URLs are signed preview URLs that last an hour

- **Status**: Accepted (supersedes in part 26-12-03-271: its §7, the private
  preview URL with a 24 h token in a header;
  §1's pool URL,
  superseded by
  [26-12-17-180](26-12-17-180-an-instances-egress-is-open-or-reaches-one-instance-and-allowlists-networks-and-forwards-leave-the-seam.md))
- **Date**: 2026-12-10
- Accepted with #313; the owner chose signed preview URLs on vm#300

## Context

The daytona driver gives its service's private preview URL with a sandbox
access token for the port, in `X-Daytona-Preview-Token`, for 24 h
(26-12-03-271 §7). That ADR rejected Daytona's signed preview URLs, whose
token stands in the hostname, only because `machine.Credential` could not
describe a token in a URL. 26-12-04-945 can: a credential with no header.

From Daytona's documents (read Dec 10, 2026): `POST
/sandboxes/{id}/ports/{port}/signed-preview-urls` gives
`https://{port}-{token}.{domain}/` for one port, lasting 1 s to 7 days,
60 s unless asked. `POST /sandboxes/{id}/signed-preview-urls/revoke` revokes
every signed URL of the sandbox, on every port. None revokes one.

Seen on Daytona (Dec 10, 2026): a signed URL answers with no other call to
expose the port; one with a wrong token in its hostname, or of a sandbox
deleted, is 404, not 401; one with the token removed is 502, from the proxy,
not the guest; and a stopped VM's is 409 and does not wake it,
though Daytona's documents say an authenticated request wakes a sandbox
"when possible".

The owner chose signed URLs on vm#300, knowing that discobox does not yet
accept a credential with no header and that the token shows in DNS and SNI.

## Decision

1. **`Service` gives a signed preview URL of `guest.ServicePort`**, as the
   ingress URL (unless asked off) and the pool URL, new at each call. Its
   `Credential` has no header; `Token` is the token in the hostname.
2. **A URL lasts one hour.** Its token is in DNS queries and the TLS SNI in
   the clear, and Daytona revokes no signed URL alone, so its life bounds
   both. A holder asks `Service` again before it ends.
3. **No single credential is revoked.** A credential carries no `ID`, and
   `RevokeCredential` stays `ErrUnsupported` (26-12-08-286). Revoking all of
   a sandbox's signed URLs is not that: it would end URLs other callers
   hold.
4. **A commit and a destroy end URLs by identity**, as they did tokens: each
   URL names one sandbox, which both delete.

5. **Conformance takes the edge's own answers.** A run names the status its
   provider's edge answers, besides 401 and 403, to a URL token it does not
   honor (`machinetest.Config.URLRefusalStatus`, Daytona's 404), and a URL as
   given must not answer that one. It may name another for a URL with the
   token removed (`URLRemovedStatus`, Daytona's 502), which a URL as given
   may also answer where the guest has nothing listening. They replace
   `GoneStatus`, which only the header token needed. This widens 26-12-04-945
   §4 for such a run.

## Alternatives rejected

- **Keeping the header token** (recommended at triage, rejected by the
  owner on vm#300). It keeps the secret out of DNS and SNI and works with
  discobox today.
- **Revoke-all as `RevokeCredential`**, with the sandbox as every
  credential's `ID`. 26-12-08-286 revokes one credential alone; this one
  would cut off every other holder of the VM's URLs.
- **The 24 h of the header token**: that token was only in a header, inside
  TLS. **7 days**, Daytona's longest, is worse again. **Daytona's 60 s**
  would have every holder ask again each minute, two calls of its API each
  time.
- **Calling revoke before a commit or a destroy.** The delete that both do
  already leaves the URLs naming nothing, and a commit that failed after
  revoking would have ended a living VM's URLs.

## Consequences

- A URL is the secret: `url` prints it, with or without `--credential`, and
  whoever logs it has logged the credential until it expires.
- Callers renew hourly, where they renewed daily.
- discobox refuses a credential with no header today (26-12-04-945), so it
  cannot take a disco-vm with this daytona driver until it learns one.

## Deferred

- **Revoking one signed URL**: when Daytona can. Until then 26-12-08-286's
  deferral is closed: a daytona credential only expires.
