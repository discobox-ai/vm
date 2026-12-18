# pkg/machine/boat review notes

- **Once the old sandbox's delete is sent, a commit never removes its
  fork.** Boat can't take a delete back, and one whose answer was lost may
  still be taken, so the fork may be the VM's only disk. Before that, a
  commit that fails removes its fork only while a read shows the old
  sandbox still there, since another commit of the VM may have deleted it.
  (PR #289 review: a 503 after the delete, and two commits at once, each
  lost the VM.)
- **A create or fork whose outcome is unknown is looked for by its
  token.** Every one labels its sandbox `ai.discobox.vm.made-by` with a
  token of its own, and a failure that isn't a 4xx goes through
  `Driver.made`, which finds it in the listing so the caller removes it
  (`TestACallWhoseAnswerIsLostLeavesNothing`: a lost answer to a create,
  a commit's fork and a copy's fork each leave nothing).
- **Only a resume whose outcome is unknown is taken back.** A resume Boat
  refused (a 4xx, such as the 409 `sandbox_not_stopped` Boat's OpenAPI
  documents, or 429 at the cap) did nothing, and a stop then could stop
  another caller's VM. No answer, a canceled call or a 5xx may have
  resumed it, and is undone.
  (`TestARefusedResumeIsNotTakenBack`.) Boat answers a resume of a
  running sandbox 202, so two starts at once still can't tell whose resume
  it was; that race is in `DESIGN.md`.
- **The guest's argv is exec'd, never run as a shell builtin.**
  `execScript` keeps a shell alive for the pidfile, and a bare `"$@"` there
  ran `echo` and `printf` as dash's builtins (`echo 'a\nb'` printed a
  newline). It runs `(exec "$@")`. `TestACommandLineRunsInARealShell`
  passes the quoted line to this host's `sh`, as root and through a
  stand-in `sudo -u`, with a backslash argument.
- **A process is killed as root, not by an SSH signal.** The signal reaches
  only `sudo`, which forwards no `SIGKILL`; the fake ignores signals for
  that reason, so a Close that only signals fails `TestClosingAProcessKillsIt`.
- **Close answers once, and says whether the process is gone.** Nil
  means the kill worked or the process had exited; the kill's error means
  it may still run. A session's close error is not the answer. A second
  Close returns the first's, waiting for it if it still runs, since a
  caller may close a process again while the first Close runs
  (`TestACloseWhoseKillFailsSaysSoEveryTime`).
- **A handed-out machine holds no connection between calls** (root
  `REVIEW.md`): every operation dials, and `Attach` reads Boat alone.
- **The service's URL is a secret, and the same for every caller.** It
  holds the port's token, which Boat neither expires nor revokes alone, so
  no error, log line or test message may hold it (`hostedToken`'s errors
  name what is wrong, never the URL), and the service listens on the
  guest's loopback alone, so the token is the only way in
  (`TestServiceGivesTheSharedPortToken`).
- **A commit or a copy must not carry the port's token.** The owner
  accepted a shared token on the premise that a commit retires it; a fork
  that answers its source's token would open every copy to whoever held
  the original's URL. `machinetest` credentialed-url asks a committed VM
  and a copy of it for theirs; a fake that carries tokens to a fork, or a
  driver that copies hosted ports into one, fails there.
- **Nothing a request carries goes through sudo but its argv.** sudo writes
  its command line (`COMMAND=`) and each variable it lets through (`ENV=`,
  `--preserve-env` included) to the guest's journal. A request's variables
  go on the session's stdin, ahead of its input (`envLine`), and are read
  after the last `sudo` (`envScript`). A test's stand-in sudo records its
  environment as well as its arguments (`TestACommandLineRunsInARealShell`).
  (vm#354 on boxd; boat ran `env K=V` on sudo's line until #368.)
- **No argv word ever sits where env reads variables.** env takes every
  leading word with a `=` as a variable, and `--` does not end that, so a
  program path like `./a=b/t` would never run: env prints the environment
  and exits 0. `envScript` puts `/bin/sh -c 'exec "$@"'` between env and
  the argv (TestACommandLineRunsInARealShell runs `./a=b/t`). (A review of
  #368 found envScript ending in `env -- "$@"`; boxd's has the same shape.)
- **A sandbox that can become the VM keeps the VM's fence for good.** A
  commit writes no policy: its fork keeps the VM's from its source, and
  the committed VM keeps it after. A commit cut short after the old
  sandbox is deleted leaves the fork the VM, and a VM must never come
  back open. A copy, not the commit, sends the policy the new VM needs.
  (PR #304 review: dropping the fork's fence before the delete left a VM
  unfenced; `TestACommitCutShortLeavesTheVMFenced`.) So `SetEgress` writes
  the fence to the VM's sandbox and then to a commit's fork, or one set
  during the commit is lost (`TestAFenceSetDuringACommitIsKept`).
- **A fence counts only once Boat reports it, as asked.** `enforced`
  waits for Boat's `enforced` (or `none` for an open policy) and refuses
  any other status once its wait ends, and every read-back is compared with
  the fence asked, entries in canonical form; a create that gets another
  removes its sandbox. A Boat that drops or rewrites the field must not
  leave a VM unfenced that reads as made.
  (PR #304 review; `TestOnlyEnforcedCountsForAFence`,
  `TestAPolicyNotTheFenceAskedIsRefused`.) A mode the driver doesn't know
  fails every read of that VM, and so a listing of its pool, on purpose: a
  list without it would read as the VM gone, and one with it as unfenced,
  or fenced as it is not. `disco-vm rm` finds its VM by such a read, so
  that VM is removed on Boat, or its mode set to one Boat documents there.
- **A wait added to a command is a wait in `Shutdown` too.** The driver's
  own flush runs through `guestMachine.start`, and once waited for a fence
  that was never enforced, so the stop was forced with nothing flushed (PR
  #304 review; `TestAHeldHandleWaitsForTheNextBootsFence`). The driver's own
  commands go through `ownCommands`.
- **No fence is the environment's policy, never a demand for open.** A
  sandbox sent no policy, or `environment`, follows its environment's,
  which may limit it: the read-back for no fence accepts any policy that
  isn't the sandbox's own (Boat's `source`), and waits for it like a
  fence. A VM reports only its own policy as its fence. A VM's own open
  policy is no fence either; a copy of it is sent `environment`. Only
  Boat's `environment` and `default` sources are another's: an unknown
  source is the VM's own, so a fence is never read as none.
  (PR #304's second review: an unfenced copy failed where the environment
  set a policy; `TestAnUnfencedVMFollowsItsEnvironmentsPolicy`.)
  (Third review: a VM's own open policy stopped starts and commits;
  `TestAVMsOwnOpenPolicyIsNoFence`.)
