# pkg/machine review notes

- **A driver method never acts on the `Egress` of the `Instance` it is
  given** (ADR 26-12-22-165): a caller may pass one from `Instances`, whose
  nil on a fenced VM would skip the fence's checks. boxd's boot reads the
  machine's.
- **A libkrun stream's host side never half-closes.** libkrun 1.19 resets a
  vsock stream the host half-closes, before the guest has read what came
  before, so every host-side conn of `pkg/machine/libkrun` overrides
  `CloseWrite`: a no-op on a caller's `Dial` (the guest never reads the
  caller's EOF), a full close on a fenced guest's relay (the guest reads EOF once
  the far end is done). A new conn type there, or a splice that half-closes
  by another path, gets one of the two, never the default. A review found a
  relay that kept its half open and hung a guest that read to EOF.
- **Every guest port a caller reaches is known at boot** (ADR 26-11-03-247):
  `Machine.Dial` takes the agent's port and the service's
  (`guest.DialablePort`), and a fenced guest's relay is one fixed port
  (`guest.TargetPort`). Widening
  `DialablePort`, or dialing a booted machine past the seam's checks, passes
  every test on hcs, vz, and fake, whose hypervisors connect to any port at
  any time, and fails only on libkrun, which maps ports before its VM starts
  and never after.
- **A window in a process that attached the machine reaches the display
  through the shim's `/display` alone** (ADR 26-11-11-746). Only a process
  holding the machine (the shim, an install), or reaching an install's VM
  by its runtime ID (`gui --install`, which has no shim), dials
  `guest.DisplayPort` itself, and nothing adds it to `DialablePort`, which would hand a Windows
  desktop and its input to every `disco-vm dial`.
- **A check-then-write against the credential manager is not a claim.**
  CredRead then CredWrite lets two hcs windows take one loopback address,
  and one guest then gets the other's sign-in. A window claims its address
  by binding a fixed port there first (`listenRDP`); only then is its
  sign-in stored.
- **What wraps `ErrUnavailable` is retried by the staged copy**
  (`copyRetry`, `pkg/machine/internal/execcopy/copy.go`). A change that makes more failures
  wrap it checks every caller there: each call must be safe to run again
  while the earlier one still runs, and a retry's own failure must not
  replace an unknown outcome with a definite one. A lost connection did
  (vm#345): the retried unpack's `mv` failed for an unpack that had run.
- **A driver's setting is a field of its configuration, never an
  environment variable it reads** (ADR 26-11-11-215). A new one is a field of
  the driver's `Config`, a `ConfigField` in its `Definition` with the
  variable the command line reads as `Env`, and a check in its `decode`. An
  `os.Getenv` in a driver passes every test that sets the variable, and
  fails for an embedder, which sets none, and for a shim, which reads its
  configuration from the VM's file. A process-wide convention every client
  honours (boxd's `ALL_PROXY`, as gRPC honours `HTTPS_PROXY`) is not a
  driver's setting.
- **A new field is placed on the privileged list or argued off it**
  (`TestPrivileged`): one that names a host path, socket, or directory, or
  an endpoint the key or a guest's data reaches, is `Privileged`. A
  validator's error names the field and never its value, and a path is
  checked with `machine.CheckFile` before anything reads it.
- **A Privileged field's description gives its form, never disco-vm's
  rule on its values** (discobox-ai/discobox#1517): "a URL", "HOST:PORT",
  "an absolute path" are fine; "https, or http to a loopback address" is
  not. An embedder shows the description as its own catalog's help, beside
  its own, stricter rule: discobox refuses http whatever the host, so a
  description that offered it named a value discobox's server refuses. The
  `CheckKeyURL` error and `docs/drivers` are where disco-vm's rule is
  stated; don't copy their text into a description.
- **A driver sends its key only where its definition says** (ADR
  26-11-12-461): a new call that carries the key, a new header or body field
  for it, or a new host, is a `SecretSend` in the definition and a case in
  the driver's secret test, which drives the real client and compares what
  arrived with `machine.SecretSends`. A send the definition lacks passes
  every other test and fails the first time discobox's proxy refuses the
  stand-in there. A new connection to a service dials through the
  embedder's dialer where one is set (`Config.Dialer()`,
  `Config.HTTPTransport()`, or `Config.Dial` handed to gRPC), and then reads
  no proxy variable; never a bare `net.Dialer` or `http.DefaultClient`
  regardless of it. A review found a driver that dialed through it for gRPC
  and through `HTTPS_PROXY` for its token exchange. Its TLS trusts
  `Config.RootCAs`: through `Config.HTTPTransport()` or
  `Config.TLSConfig()`, never a `tls.Config` built in the driver, which
  would trust only the system's roots and fail behind an embedder's proxy
  that terminates TLS.
- **A test that a dial skips the proxy reads the transport, not a proxy
  variable**: assert `Proxy == nil` on what `Config.HTTPTransport()` returns.
  A dial recorded against an `httptest` server proves the embedder's dialer
  was used, not that the proxy was skipped, and setting `HTTP_PROXY` around
  it proves nothing: Go never proxies a loopback host and reads the variables
  once per process. A review found a test whose proxy variable could fail
  nothing.
- **A local driver's `Hypervisor` is made by its `newHypervisor`**, from
  `machine.Config` and the decoded configuration, in `New` and in every
  test. A field `New` sets from the config (the registry transport) and a
  test's literal leaves unset passes CI, which skips the hardware suites,
  and fails only in `task test:libkrun` or on a Mac: go-containerregistry
  panics on a nil transport. A review found both drivers' conformance
  tests building literals without it.
- **A secret is never configuration and never read back**: no field holds
  one, and nothing printed, logged, returned, or written carries its value.
- **A field is never removed or renamed**: it is `Retired`, with
  `ReplacedBy` where it has a replacement, and stays accepted for good.
- **A driver's configuration that scopes what it lists is part of the
  reaper contract.** The pool does, and so does a region (boxd's,
  archil's, and daytona's `region`): a driver lists only its region's VMs, so a reaper that
  lists with another region, or none, never sees them and they are billed
  forever. A credential can narrow the listing as a setting does: a boxd `org`
  key does not see a `member` key's machines. A new setting, or a new kind of
  credential, that narrows what `Instances` returns updates the
  reaping paragraph of `pkg/engine/DESIGN.md` in the same change. A review
  found the region added without it, and then the `org` key. Such a setting never defaults to
  something the provider can change or a credential may not read (boxd's
  org default region): a driver that followed it would list somewhere other
  than where it made its VMs. Make it required instead. A change proposed
  it for boxd's region (vm#161).
- **A cache keyed by digest replaces only an entry that is broken.**
  `linuximage.Pull` and `agent.Pull` let a boot read an entry another pull
  has just returned, so a pull that finds a good entry at its key when it is
  done keeps that one and drops its own. Removing the key unconditionally
  before the rename deletes a guest image or an agent from under a boot of
  the same digest; a review found the agent's pull copied from `Pull` without
  that check.
- **A real-hypervisor test skips before it requires anything.** Its first
  check is the variable naming its base or image; only once one is named may
  it fail for a missing `DISCO_VM_TEST_BINARY` or agent. CI's macos job runs
  `go test ./...` with cgo, so a darwin test that fails first breaks CI, and
  `task test:vz` always sets the binary, so the author's runs never see it. A
  review found a vz test that did.
- **A URL's reach that depends on the rest of the spec is refused in the
  driver's Create, and documented as conditional.** `Capabilities.URLs` is
  one value a scope, which `URLRequests.Check` reads alone; where a driver can
  meet a strict request only with some other part of the spec, or another
  URL's mode, its Create refuses the rest, and the capability table and the
  driver's DESIGN.md say when. Why: the engine passes such a request, so a
  reach stated as unconditional would promise what the driver then refuses.
- **A URL or name built from a host path is exercised on Windows.** A
  Windows path starts with its drive and holds backslashes, so a
  `url.URL{Path: p}` of it does not parse back (`SocketURL` once made
  `unix://C:%5C…`); a test that builds one from `t.TempDir()` runs in the
  `windows` CI job, which is where it fails. Why: a review found one that
  would have failed there on every run.
- **A test that reads a peer's reply on Windows reads the bytes it
  expects, not to EOF, under a deadline.** When the peer writes its last
  bytes and closes at once, a Windows read can get the bytes and then never
  see the close, so `io.ReadAll` waits for an EOF that never comes. Why:
  `TestDialURL` read "hi" and then hung the `windows` job to the 10-minute
  test timeout that way.
- **A test that checks a file's owner-only mode skips the check on
  Windows**, which reports no owner-only mode: 0666 for a writable file,
  0444 for a read-only one (`agent` TestPull,
  `local` TestShimSocket, `vz` TestAgentDrive). A test in a file with no
  build tag runs in the `windows` CI job, and a review found one that would
  fail there on every run.
- **A string vz writes into a launchd plist escapes `&`, `<` and `>` and
  nothing else** (`plistEscape`). launchd's reader ends a string at a
  character reference, so `encoding/xml`'s `&#xA;` for a newline ran the
  macOS stub as its first line alone and no install's agent ever started.
  `plutil`, `plistlib` and `encoding/xml` all read the references, so only
  a real guest showed it; `TestDaemonPlist` now refuses any `&#`.
- **An in-machine endpoint is declared whether the driver uses it or not**
  (`Definition.InMachine`). The endpoint is the provider's (boxd's metadata
  adapter answers any process on a non-isolated boxd machine), so whether
  the driver's configuration turns it on never decides whether it is listed:
  an embedder blocks every endpoint listed, whatever the configuration. Its
  field defaults to off, as every way a driver acts as its host does. A
  review found a first draft that listed the adapter only when the driver
  used it, and so told an embedder holding a key there was nothing to block.
- **hcs matches no HNS endpoint to an instance by its MAC.** An instance's
  `state.json` keeps the MAC it asks for again, but while it is stopped the
  MAC is HNS's to give another VM's endpoint, so an endpoint holding it may
  be a running VM's NIC. hcs frees only an endpoint whose ID the instance
  recorded before making it (`instanceState.NIC`). A review caught a
  delete-by-MAC fallback that would have taken a running VM's network.
- **A connection refused proves a boundary only to a port that serves.**
  A case that checks one guest cannot reach another has the other serve
  on the port first, or a refused connection passes whether or not the
  provider lets them peer. Reviews caught a probe of an empty port twice,
  in a boxd check and in a later pool check.
- **A fence is asked on more than the web's ports, and told by what only the
  target could send.** Daytona's proxy accepts every connection, answers 403
  with a certificate the guest trusts, and refuses an address on 443 that its
  policy lets through on every other port (Dec 14, 2026). So `machinetest`'s
  `fenceScript` reads what the fence answers at an unrouted address first,
  asks 853 and 22 too, and judges a fence only to what an unfenced guest
  reached.
- **A fence probe's retry may forgive a lost answer, never a reach.** Two
  quiet asks after a reach passed a fence that took effect late, or leaked
  now and then, and a bare handshake under the fence's issuer passed a leak
  behind it (PR #348 review; `TestJudgeFence`).
- **A fence that isn't exactly the driver's never reads as open, and never
  names a target** (ADR 26-12-17-180 §7). A caller trusts `Instance.Egress`
  to decide whether a VM is safe to hand out, so a driver compares the whole
  of what the provider holds: the rule, the resolvers, the isolation, and the
  label or network that names the target. A comparison that ignores one of
  them reports a VM fenced to a target it can reach more than.
- **A stand-in gets the narrow skip field for the check it can't run, never
  `HostGuest` for one case.** `HostGuest` skips every check a guest of its
  own would show, so setting it on boxd's fake for the fence probe made
  `StopKeepsGuest` and `SkipPowerOff` dead, and would have hidden any later
  `HostGuest` skip; main's `8b5f8c7` had taken it off once already. The
  probe has `SkipFenceProbe` instead (PR #348 review).
- **`machinetest` never drops a removal's error.** Every VM, cache, and key
  it makes is removed through `remove`, `deleteCache`, or `revoke`, which
  fail the case on an error, and its last cleanup fails on, and removes,
  any VM or cache of its run still in a pool it used, sweeping every pool
  in the same rounds, since hcs chains a VM to one in another pool. An `_ = driver.Destroy(...)` in a cleanup let
  an hcs run pass while leaving two VMs in its pool (vm#166).
- **A new machine sentinel gets a wire code in `errors.go` the same
  change.** The served driver and the guest relay carry a sentinel's
  identity only through `errorCodes`, so one left out reads as a plain
  error behind them, and a caller's `errors.Is` fails there alone; add it to
  `TestGuestOperationSentinelsCrossTheStream` too when a guest operation
  returns it. `ErrUnreachable` was added without one (vm#179), which would
  have made a served boxd start fail where it should try again.
- **A driver's declaration is held by the suite from the declaration
  itself, never by a test hook a driver can leave out.** `machinetest`
  reads `Definition.Sizes` through `DefinitionOf(driver.Name())` and fails a
  declaring driver's run that reads nothing back (`Config.Size`) and says
  no reason (`Config.SkipSize`). A case that only skips when its hook is
  missing lets a driver declare what no test checks; the first review of
  `Sizes` found three drivers so.
- **A `Process.Close` is nil only for a process the driver knows is gone.**
  Closing the driver's own stream or connection proves nothing about the
  guest's process: Close kills it and waits for the guest, or its provider,
  to say so, and a second Close returns the first's answer (ADR
  26-12-09-731). A kill that cannot reach the guest is tested in the
  driver's own fake, since `machinetest` cannot make one.
- **Every way a copy in fails can happen with a stage in the guest**, the
  caller's own stream included: a copy over exec stages parts while it is
  still reading (`execcopy.CopyTo`). A new failure returns through the one
  deferred clean and runs no unpack. The host spool hid these until ADR
  26-12-16-612, when no test failed the input.
- **Every call of a staged copy in can run late.** A call a provider
  answered 502 may still run later (`ErrUnavailable` says only that it may
  not have been done). So each try of a part writes a new file under
  `set -C` and each part is read into a buffer of its own: a try that reused
  a name or a buffer could empty or change, late, a part already read back
  right. The unpack and the clean claim the stage by `mv` before acting, so
  of two that run, late or not, one acts, and both are safe to try again.
  A claim is not a removal: a stage an unpack claimed and its process
  never finished (the driver killed it, and `Close` confirmed it) is the
  copy's to remove, which the clean does when told so (ADR 26-12-11-517
  §5). An unpack whose start failed keeps its claim, since it may yet
  run; so after one, a killed retry's clean leaves the claimed stage, which
  may be the lost unpack's, still being read.
- **A conformance GET of a credentialed URL keeps its own cookies, and
  only its own.** `urlStatus` gives each GET a new cookie jar: an edge such
  as Boat's trades the token in the URL for a cookie and a redirect, so a
  GET with no jar never reaches the guest, and one jar shared across GETs
  lets the cookie the URL as given earned answer a later wrong token,
  passing a refusal that never happened. A driver whose edge refuses a
  token in the URL otherwise than 401 or 403 names that status
  (`Config.URLRefusalStatus`) rather than the suite taking it from every
  driver, since a guest may answer it too.
- **A conformance case that lets `ErrNotRunning` through still checks
  something on every driver that reaches it.** credentialed-url's check
  that a committed VM answers a token of its own once let a stopped VM's
  `ErrNotRunning` pass, and on boat, the only driver that reaches it,
  checked nothing (vm#290 review): ask a VM that runs.
- **A driver's URL reach is in two rows of the capability table.** The
  "pool URL" row and the "URLs" row of [DESIGN.md](DESIGN.md) both say
  what a driver gives; a change to its `URLs.Pool` changes both, or the
  table contradicts itself (boat's pool URL, Dec 23, 2026).
- **A URL capability is checked both ways.** `urlStatus` follows redirects
  with a cookie jar for every driver, so a check made only through it lets
  a driver misreport `URLs.Cookie` either way. credentialed-url asks the
  URL's first answer, redirects not followed (`cookieRedirect`), and fails
  a driver whose edge's cookie trade disagrees with what it reports
  (vm#368 review).
