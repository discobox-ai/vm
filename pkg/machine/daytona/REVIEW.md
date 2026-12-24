# pkg/machine/daytona review notes

The driver was rewritten on Daytona's v2 API on Dec 5, 2026. The notes on
the v0 version (its log stitching, its idle intervals, its snapshot commit,
its copy-out tar) went with the code they were about. These are the v2
version's.

- **The client speaks HTTP/1.1 alone.** Over HTTP/2, every process's
  output stream to a toolbox host shares one connection. A stream whose
  reader has not drained it (a copy's tar while its consumer is slow, a
  `pipeBuffer` at its limit) fills the connection's flow-control window, and
  every other call on it waits, a new process's start among them. The first
  full runs against Daytona hung that way during concurrent copies, every
  later start timing out. `newAPI` turns HTTP/2 off on its transport's
  clone (`TestTheClientSpeaksHTTP1`). A change that gives the toolbox a
  shared HTTP/2 client brings the hang back.
- **Every create sends a lifecycle, and every start renews it.** With none,
  Daytona deletes a sandbox 300 s after it is made, and pauses a persistent
  one after 300 s with a timeout and no action; the plan allows 86400 s at
  most. `createSandbox.Lifecycle` has no `omitempty`, `vmLifecycle` pauses
  at 86400 s, and Start and Attach restart the countdown
  (`TestEveryVMHasItsLifecycle`, which checks forks and commits too, since
  Daytona copies a fork's from its source).
- **Create, Commit, and Destroy wait for the listing.** Daytona's search
  lagged a create by about 4 s and a delete by about 14 s. A create checks
  for an older sandbox of its name only once its own is listed, and a
  destroy returns once its sandboxes aren't (`TestCreateWaitsForTheListing`,
  on a fake that lags). Calls given an instance read its sandbox by ID
  first, which doesn't lag (`sandboxOf`); `Instance(name)` has only the
  listing.
- **Names aren't unique.** Two creates of one name both made a sandbox.
  `resolve` alone says which is the VM, and a create that finds another
  gives way and removes its own (`TestASecondCreateOfANameGivesWay`).
- **A commit survives being killed between any two calls.** Process death
  labels nothing, so a rule that depends on a failing commit's label write
  does not cover it: a dead commit's fork once won every later election.
  A fork outlived by `commitWindow` loses, so every call up to the old
  sandbox's delete runs under the window's context; one on the caller's
  context breaks that (`TestACommitWhoseProcessDiedDoesNotBlockTheVM`).
- **Think of Destroy beside Commit.** An old sandbox found gone may be a
  destroyed VM, not another commit's delete. Keeping the fork then brought
  a removed VM back, over a new one of its name
  (`TestADestroyDuringACommitRemovesTheVM`).
- **Anything that lists a VM's sandboxes to remove or inventory them looks
  for unlabeled forks too** (`ofVM`, `leftovers`): a label listing alone
  leaves them billed forever.
- **The report's guest-init `down` restarts the VM**: an embedder acts on
  it (ADR 26-12-10-732). Never report `down` where systemd may run: a VM
  started by an earlier driver runs it untagged, and a start that finds it
  running leaves it, so a report that looks by tag alone found nothing and
  called every running VM down (`TestTheReportFindsAnUntaggedSystemd`). A
  change to how systemd is launched keeps the report finding what every
  earlier launch left running.
- **One read of a status just after a start may say starting** (`sb.runs`,
  `settled`). A check for `running` alone skipped a shutdown's flush.
- **A Daytona URL token is fixed by the sandbox, the port, and the expiry
  second** (Dec 24, 2026), not by the call or the lifetime asked. A URL is
  signed only through `signURL`, which gives out no second twice: it asks
  `urlLife`, and on a repeat for the nearest free second below. Calls at once
  must aim at different seconds (`aim`), and a retry must allow for
  Daytona's clock moving between asks, or a slow request lands on the same
  taken second every time. Two drivers can still
  be given one token. The fake signs as Daytona does
  (`TestAServiceURLThatWouldShareATokenIsAskedAgain`).
- **A commit forks, and deletes the original.** A signed URL names its
  sandbox and the driver revokes none, so a committed VM kept as its own
  stopped sandbox would answer its old URLs if it were started. Forking it
  gives it a sandbox the URLs don't name.
- **A service URL is the secret.** Its token is in the hostname: no error or
  log holds the URL (`Service`, `TestTokensAfterACommit`). Daytona answers a
  token it does not honor 404, so the daytona runs set
  `machinetest.Config.URLRefusalStatus`, and `URLRemovedStatus` for the
  token removed (502).
- **The key goes to Daytona's API alone.** The toolbox's host is per region
  and comes from the API, so it is called with a token minted for one
  sandbox (`api.accessToken`), cached only with the key it was minted with,
  and the definition declares the key for
  `api.daytona.com` alone (`TestTheKeyGoesWhereTheDefinitionSays`, whose
  fake refuses the key on its toolbox).
- **Output streams resume.** A stream that breaks is opened again from its
  last cursor, and one silent for 20 s too, without counting against the
  retries (`TestOutputStreamResumes`, `TestASilentProcessOutlivesTheIdleCut`).
  Daytona keeps 8 MiB of a process's output; past that it skips ahead and
  says so only in a `warning` event, which fails the process. Ignoring that
  event is a short output reported as success.
- **A fork that has said publishing is never removed once the old sandbox
  may be gone**, by a commit or a recovery, whatever other forks' labels say
  or do not say. Any label write can land after another's, so each commit
  that removed its fork for another's has had an ordering where both went.
  Only a candidate, which no recovery publishes, is removed then (`bowOut`).
  A leftover stopped fork is the destroy's.
- **A delete that fails may still land.** Never remove the fork because the
  old sandbox reads as there after its delete failed. And after
  `clearLeftovers`, which removes forks kept for such a delete, a commit
  never removes its own, however it fails
  (`TestACommitThatClearedAForkKeepsItsOwn`).
- **A failed commit never blocks a later one.** A commit that keeps its
  fork, because it couldn't read the old sandbox, because its delete of
  the old sandbox failed, or because it failed after `clearLeftovers`,
  labels it `abandoned`. One whose undo can't remove its fork, and a
  losing one that can't remove its own (`giveWay`), label it `yielded`,
  since that fork may not be fully prepared and must never count. While the old
  sandbox stands, neither counts, no election (`commitWinner`) picks
  either, and no commit waits on them (`awaitPublished`); the next commit
  that reads the old sandbox there removes them (`clearLeftovers`) before
  it deletes that sandbox, or fails
  (`TestAFailedCommitLeavesTheVMCommittable`,
  `TestAnUndoThatCantRemoveItsForkLeavesTheVMCommittable`,
  `TestALosingForkLeftBehindDoesNotBlockTheVM`,
  `TestAFailedDeleteOfTheOldSandboxKeepsTheFork`).
  Every way for a commit to fail and keep its fork labels it one of these
  ways, or every later commit of the VM gives way to it and fails. Only if
  that label write fails too is the fork left as it was, and the error
  says so.
- **An abandoned fork counts once its source is gone.** The label is
  written whatever the fork's labels are by then, and a recovery may have
  published it in between, so it may be the VM's only disk. `resolve`
  counts it as a publishing fork once the old sandbox is gone, so the VM
  is still found and recovery publishes it again
  (`TestAnAbandonedForkARecoveryPublishedIsStillTheVM`). Making it never
  count loses the VM in that case.
- **A commit's listing of one VM fits in one page.** The driver lists with
  `limit=200`, and a VM has a few sandboxes at a time, so Daytona returns
  them in one page. Whether Daytona's cursor holds a place or a count is
  not checked, and the fake pages by count, the cautious model: a VM with
  more sandboxes than a page, or a pool listing (`Instances`) past 200,
  could miss one that leaves the listing between pages, and a VM mid-commit
  would read as interrupted for that call.
- **The fake plays the driver's scripts, not sh.** Like archil's, it runs a
  request's argv on the host and acts out `ensureScript`, `haltScript`, the
  copies, and Info in Go, so the scripts themselves run only against
  Daytona. They are archil's, which archil's container test runs in a real
  guest.
- **The fake runs a command through `runWithStdin`, never `cmd.Stdin` set to
  the fake's `io.Pipe`.** `exec.Cmd.Wait`, even after `WaitDelay`, waits for
  the copy of a stdin that isn't a file, which ends only when the pipe is
  closed: a halt that only canceled left such a process running (vm#322),
  and a command that exited with its stdin open was never reported (vm#327).
  The helper copies in a goroutine `Wait` doesn't wait for, and
  `fakeProc.kill` closes the pipe to end it. A test that ends a fake process waits until the command
  has started (it prints), so the end can't get in before the stdin copy
  exists (`TestAProcessTheFakeEndsWithItsStdinOpenEnds`).
- **A measurement of silence counts only calls to which nothing came back.**
  An error status is counted apart, because it does not show whether the
  toolbox is deaf: a gateway or a proxy in front can send a 401, a 502, or a
  504 for one that is. Only a 2xx, with the held token or a new one, shows
  that it is not. `TestToolboxProbe` keeps these apart (`verdict`), because a
  deaf toolbox and a stale token need different repairs.
