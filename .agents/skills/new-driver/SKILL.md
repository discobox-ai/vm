---
name: new-driver
description: Write a disco-vm driver for a new remote sandbox provider from its API docs and a key, and prove it with the shared harness (fake API conformance, the capability refusals, live conformance and internal/e2e). Use when asked to add, onboard or generate a driver for a provider disco-vm doesn't support yet.
---

# Adding a driver for a new provider

The goal is a driver that passes the shared suites, first against a fake of
the provider's API and then against the provider itself. A driver is done
when `go tool task test:driver DRIVER=<name>` passes, not when it compiles.

Work in this order. Each step ends with something you can check.

## 0. Inputs

- The provider's name (lowercase, one word: the driver's name), its API
  docs (an OpenAPI spec if it has one), and an env file with a key
  (`~/.<name>.env`, `<NAME>_API_KEY=...`). Never print the key, log it,
  or put it in a file in the repo.
- Read `pkg/machine/machine.go` (`Driver`, `Capabilities`, the sentinel
  errors), `docs/drivers/remote.md`, and one reference driver end to end:
  `pkg/machine/daytona`, a REST provider whose guest is reached through the
  provider's process API (`pkg/machine/archil` is another).
- Read [pitfalls.md](pitfalls.md) before writing any code.

## 1. Map the API

Write `pkg/machine/<name>/DESIGN.md` first, with a table: every `Driver`
method, the provider call(s) it makes, and what it does when the provider
can't. Then the `Capabilities` the driver declares.

- Declare a capability only when the provider really does it. Anything
  else is refused with the error `machine.go` names for it
  (`ErrUnsupported` for most), before any call is made.
- Commit is a fork or snapshot the provider keeps after its source is
  deleted. If it doesn't, there is no `Commit`.
- A fence is a capability only if the provider enforces it and can read
  it back. Note what an unfenced VM can reach.
- Note the provider's caps (machines, running), its regions, its idle
  timeouts and what it deletes on its own.

Check: every method has a row, and every capability left out says why.

## 2. Probe the provider

Before writing the driver, call the real API by hand (curl, with the key
from the env file) for: create, read, list, start, stop, delete, a fork or
snapshot, exec, and a file copy. Write down in `DESIGN.md` what you saw:
status codes, how long a create takes, whether a read right after a start
says running, whether a list shows a new sandbox at once, how errors look.
Remove everything you made.

Check: each surprise is in `DESIGN.md` with the date, and nothing is left
on the account.

## 3. Write the fake API

`pkg/machine/<name>/fakeapi_test.go`: an `httptest` server that answers as
the provider was seen to answer in step 2, including its lag (a start read
`starting` once, a listing that lags a create), its paging (two per page),
and its refusals. Guests are local processes or containers, as in the
reference driver. A guest that is a process on this host shares its
network, so `TestConformanceFakeAPI` sets `machinetest.Config.HostGuest`
to say so, and the suite skips the checks that look at the network from
inside the guest.

Check: the fake reproduces every surprise from step 2.

## 4. Write the driver

- `<name>.go` registers it (`machine.Register` in `init`), `config.go` its
  settings and its secret (where the key is sent: `SecretSends`), `api.go`
  the HTTP client, `guest.go` exec and copy.
- Everything goes through `Config.HTTPTransport()` / `Dialer()`; no
  `http.DefaultClient`, no `os.Getenv` outside config.
- No fixed sleeps. Wait on the provider's state, always with a bound.
- No copy of its own unless the provider has a copy API: without one,
  don't declare `Copy`, and the core copies over exec.
- Give the service a URL (`Capabilities.URLs`, `Service`): discobox reaches
  a pool host through it, and `internal/e2e` TestURL fails without one even
  though `machinetest` allows none. Declare `URLs.Credential` only if the
  provider can mint a new token per `Service` call.

Then register it everywhere in [registration.md](registration.md).

Check: `go build ./...`, `go vet`, and `go tool task check`.

## 5. Run the harness offline

```bash
go tool task test:driver DRIVER=<name>
```

Without `LIVE=1` this runs only the offline stages, whatever keys are in
the environment. The first three count only this driver's own subtests:

- registration: `TestEveryRemoteDriverIsRegisteredEverywhere/<name>`. Fails
  if the driver isn't registered (no blank import), or isn't remote (its
  secret declares no `Sends`), or misses a place it checks
  ([registration.md](registration.md) lists them).
- refusals: `TestEveryDriverRefusesWhatItDoesNotDeclare/<name>`.
- definition: the driver's subtests of `TestSecrets`, `TestSizes`,
  `TestPrivileged`, `TestBaseFormat` and
  `TestEveryDriverDecodesItsDefinition`.
- fake-api: `TestConformanceFakeAPI`, every test in it, which must pass.

Fix the driver until they pass. Don't weaken a test to pass it.

## 6. Run the harness live

```bash
set -a && . ~/.<name>.env && set +a
LIVE=1 go tool task test:driver DRIVER=<name>
```

With `LIVE=1` it also runs `TestConformance` and `internal/e2e` against the
provider, in pools `conformance` and `e2e`. A driver with no case of its
own in `internal/e2e` gets the generic one, which needs
`DISCO_VM_E2E_REMOTE=1` (the harness sets it; set it in the driver's own
`test:<name>` task too): a fresh VM of
`DISCO_VM_E2E_IMAGE` (or its default base), written in `DISCO_VM_E2E_DIR`
(`/srv`), with `DISCO_VM_E2E_LASTING_URL=1` if its URL answers while the VM
is stopped and `DISCO_VM_E2E_NO_FROM=1` if a copy doesn't say what it was
made from. It is held to the remote drivers' checks (the service file's
`tcp:0.0.0.0:7302`, an https ingress URL, and with a lasting URL the same
URLs running and stopped), but not to a driver's own: give it a case of its
own when it needs one.

`TestConformance` removes what it made and fails if anything of its run
is left, but an interrupted run (Ctrl-C, a timeout) skips that sweep. Its
VMs are named `conformance-<run>-<n>` in pool `conformance`, and it also
makes pools `conformance-<run>` (across-pools) and `conformance-<run>-m`
(members). Take `<run>`, eight hex digits, from a leftover VM's name, or
from the stage's log with `grep -o 'conformance-[0-9a-f]\{8\}'`.

`internal/e2e` doesn't fail on leftovers either way. Without
`DISCO_VM_E2E_ROOT` it removes every VM in its pool (`e2e`, or
`DISCO_VM_E2E_POOL`) at the end. With a root it removes nothing at the end:
the next run removes its own names at the start, and keeps `e2e-base` on
purpose, to reuse it. That one is not a leftover; don't remove it.

So after every live run, and after an interrupted one, list the pools and
remove what's left:

```bash
disco-vm --driver <name> --pool conformance ls -a
disco-vm --driver <name> --pool conformance-<run> ls -a
disco-vm --driver <name> --pool conformance-<run>-m ls -a
disco-vm --driver <name> --pool e2e ls -a
disco-vm --driver <name> --pool <pool> rm -f <vm>
```

A failure is one of three things:

1. The driver is wrong: fix it, and make the fake reproduce what the
   provider did, so the fake run fails without the fix.
2. The provider can't: take the capability out, refused cleanly.
3. The suites missed it: something broke that no test caught. Add the test
   to the shared suite (`pkg/machine/machinetest`, `internal/e2e`, or the
   refusals test), not only to this driver, and add a line to
   [pitfalls.md](pitfalls.md). This is how the next driver gets caught.

## 7. Record what ran

- `docs/drivers/<name>.md`: what to set, what it supports, what it doesn't.
- The driver's column in the root `DESIGN.md` proof table: what passed,
  where, and the date. What didn't run stays ⬜, with why.
- In the PR: the harness's summary for the offline and the live run.

## Done when

- `go tool task test:driver DRIVER=<name>` passes offline, and with `LIVE=1`, with
  every skip a capability the driver doesn't declare.
- Nothing is left on the provider's account.
- Every failure found on the way is a test now, in the driver's package or
  the shared suite.
