# pkg/machine/boxd review notes

- **Only boxd's own `PermissionDenied` from `ListVars` means an `org` key.**
  An outage, a revoked key, or a call boxd does not implement must fail the
  operation. So must a plain HTTP 403 from a proxy in the path, which gRPC
  also reports as `PermissionDenied`: `answeredByGRPC` tells them apart.
  Reading one as a kind would make a private machine shared with every member
  of the org, or skip the host-bound secret check for a `member` key. The
  first version of this check took a proxy's 403 for boxd's.
- **What boxd says about a key is remembered for the token it judged, never
  for the key's text.** Only the exchanged token itself is kept by the key's
  text (`client.exchange`). That is safe because the token's kind is kept with
  the token, so the two never disagree. An embedder
  may hand the driver a stand-in, and the real key behind it can change while
  the text stays the same. Remember nothing for a token the key source
  answered. The kind was first
  remembered by the text, so a `member` key that replaced an `org` key behind
  a stand-in went on making machines shared with the whole org.
- **A call that depends on the key's kind is made with the credential the kind
  was read for** (`withBearer`). The key may be replaced between two calls. A
  `member` key must not send `CreateVm` with `shared` because an `org` key was
  in use a moment before. `withBearer` fixes only the text, which for a token
  the key source answered may stand for another token on the next call, so
  `Create` also reads that token's kind again after the create.
- **A change to the fence needs a run on boxd.** Run `TestTheFenceOnBoxd` on
  boxd itself in every region the driver is used in, after any change to
  `fence.go` or to what Create sends for a fenced VM. That test makes
  fresh VMs only, so for a change to a restore or to Commit also run
  `TestConformance` and `TestACopyCutShortOnBoxd` on boxd. The fake API passes whatever boxd does (ADR 26-12-17-180 §5).
- **A restored machine starts on its snapshot's networks.** Every create from
  a committed VM must set or clear them. The fake once gave a restore none,
  so the leak showed only in the conformance suite's run on boxd.
- **A create can end after any of its calls, and what it leaves is never read
  as open or as fenced to a VM.** Check a change to Create, Commit, or a
  machine's networks by cutting the create after each call. Commit marks every
  copy (`markCopies`) for this. A mark once shared the name of a target's
  network, so a copy cut short after its allowlist read as fenced to the VM it
  was copied from. Every path that boots a machine, Commit's own included,
  first refuses one that was cut short (`cutShort`).
- **One read does not say what a write did.** boxd's `GetVm` can answer with
  what a machine had before a write that boxd already answered. Read back
  through `readBack`, and never skip a write that a fence needs because a read
  says it is not needed. A Commit that read back once failed in the
  conformance suite's run on boxd.
- **An `org` key makes no fenced VM.** Lift that only once
  `TestTheFenceOnBoxd` passes with an `org` key in every region the driver is
  used in (ADR 26-12-22-440).
- **An empty `org` on an API key or a machine's token is the org it is
  fenced to, never the personal scope.** boxd's credential fence resolves
  "" to the fenced org, so a call made with no org to reach "the caller's
  own" scope reaches the org's again. The fake resolves "" the same way.
  (A `Check` that listed personal secrets with no org read the org's
  `shared` ones as personal and refused the key.)
- **A boxd call documented for a login or an API key is not one a machine's
  token is known to make.** `inMachine` drivers use such a token; a call
  boxd does not document for it either degrades (no cap) or is listed as
  unverified, and the fake refuses it where a test says so. (A `Check` that
  failed on a refused `GetOrgMachineLimit` would have broken every
  in-machine driver.)
- **A NotFound for a machine the driver has just made, or is cleaning up
  after, is not proof that it is gone.** Nor is a listing without it, to a key
  that replaced the one that made it: an `org` key finds no private machine,
  and an undo that trusted it left one running and billed, named nowhere. boxd answered one to a call on a
  machine `CreateVm` had just made (region fra, 2026-11-15), so a create
  that counted it final, or a cleanup that counted a destroy's NotFound as
  done, left the machine running unseen with its default proxy open. Retry
  a create's steps on NotFound, and confirm a destroy's NotFound against
  `ListVms`. (vm#169.)
- **A removal boxd answered is not proof that its reads no longer find the
  thing removed.** In `Destroy`, remove a snapshot or a machine with
  `untilGone`, which reads both the lookup by name and the listing until
  neither finds the ID. Checking only `GetSnapshot` misses a snapshot that
  `ListSnapshots` still lists, which `Instance` then returns. `destroyVM`, the
  cleanup after `Commit` and after a failed create, does not wait. After a
  `Commit`, `Instance` finds the snapshot first, and `Destroy` later removes a
  machine that was left. After a failed create, the caller was never given the
  VM, and boxd refuses a new create while the old machine holds the name.
  (vm#409.)
- **Delete a snapshot by its ID, not its name.** A delete by name that is made
  again can remove a new committed VM. It does so when another caller has
  deleted the old snapshot, a `Commit` has reused the name, and a read still
  finds the old one. (vm#409.)
- **A proxy lock boxd answered OK is not yet a lock.** boxd applied
  `SetProxyPort` after it answered (region fra, 2026-11-21), and a create
  that read the proxy back once failed. `lockProxy` reads it back until it
  shows, for a bounded while, asking again only seldom, since boxd does not
  say whether a lock asked again restarts a pending one; it fails naming
  what it read. (vm#210.)
- **On a machine whose ingress URL is off, nothing that loosens access to
  its proxies runs until they read back closed.** Create closes them with
  the guest already running, a restore's servers already listening, so a
  step that loosens first (bot protection off before the port is locked to
  0) leaves an open proxy unguarded, and a failed create whose destroy
  fails too can leave it so. (Bot protection was first turned off before
  the close.)
- **A wait for the guest accepts only what a settled guest prints, and keeps
  what it was told when it gives up.** Early in a boot, systemd answers
  `offline` or a bus error at once, so a wait that took any answer for
  settled let Commit snapshot a guest still initializing, and one that drops
  stderr fails after minutes with no reason. Its exit code alone decides
  nothing: `is-system-running` exits 0 only for `running`. (vm#180.)
- **A wait for the guest is proven on boxd itself, on the image it is for,
  not on the fake alone.** The fake answers whatever the test tells it, and
  systemd's early-boot answers differ by image: the default image never
  showed `--wait`'s hang or its early `offline`. (vm#179, vm#180.)
- **A refusal `untilRunning` tolerates is one of the calls that boot the
  machine, and only for a while.** Its loop writes one `err` from every call
  it makes, so a case added to the error switch at its end catches the
  resize's `StopVm` too, whose refusal no later read undoes, and the wait
  then lasts its full limit. Mark the calls a refusal may race (`booting`),
  and bound the tolerance by time, not a count of refusals: how long boxd's
  reads lag a move it has begun is not known (the proto's `GetVm`), so a
  count of polls is a guess at it in units of `waitEvery`. (vm#214.)
- **An error a boxd call answers reaches the check after it.** A restore's
  `created, err =` ran in a branch that had declared its own `err` with
  `:=`, so boxd's refusal of it was dropped and the create went on with an
  empty answer, naming the machine `""` in every step: it read as boxd
  answering no ID (vm#247). Don't `:=` an `err` in a branch whose call's
  error is checked after it, and in a test, make the fake refuse the call
  and check the create fails with that refusal.
- **A request field boxd's proto calls optional is not one boxd takes.**
  `CreateVmFromSnapshot`'s `config` is "optional overrides", yet boxd
  refuses any size there (fra, 2026-12-01); the fake refuses it too, and a
  copy is resized after its restore. Record what boxd answered in the proto
  and make the fake answer the same.
- **Nothing a request carries goes through sudo but its argv.** sudo writes
  its command line (`COMMAND=`) and each variable it lets through
  (`ENV=`, `--preserve-env` included) to the guest's journal, which pool
  admins read. A request's variables go on the command's stdin, ahead of its
  input (`envLine`). A test's stand-in sudo records its environment as well
  as its arguments. (vm#354: `env K=V` on sudo's line logged every exec's
  variables, and moving them to `--preserve-env` still logged them, as
  `ENV=`.)
- **Every fence target in a test needs `accountInGuest`.** boxd peers no
  fenced VM with an isolated one. `machinetest` makes targets through
  `Config.Pool` in another pool, and in the driver's own when `Config.From`
  names a committed VM. Check each path after a change to either. The path
  through `Config.From` made an isolated target twice: first from the wrong
  driver, then from a committed VM that was isolated, which boxd restores
  as isolated under any driver.
