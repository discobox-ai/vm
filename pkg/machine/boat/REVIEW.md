# pkg/machine/boat review notes

- **A commit makes and deletes nothing.** The committed VM is the stopped
  sandbox itself (ADR 26-12-08-916 §5). A commit that forked and deleted
  the old sandbox could lose the VM's only disk: a delete Boat can't take
  back, two commits at once, a retry after a lost answer (PR #289 review;
  the merge score of #367). `TestACommitKeepsTheStoppedSandbox` fails a
  commit that forks or deletes.
- **A create or fork whose outcome is unknown is looked for by its
  token.** Every one labels its sandbox `ai.discobox.vm.made-by` with a
  token of its own, and a failure that isn't a 4xx goes through
  `Driver.made`, which finds it in the listing so the caller removes it
  (`TestACallWhoseAnswerIsLostLeavesNothing`: a lost answer to a create
  and to a copy's fork each leave nothing).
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
- **A copy must not carry the port's token.** A commit keeps its
  sandbox's token, which then reaches only the stopped committed VM, never
  started again; a fork that answered its source's token would open every
  copy to whoever held the original's URL. `machinetest` credentialed-url
  asks a copy of the committed VM for its own; a fake that carries tokens
  to a fork, or a driver that copies hosted ports into one, fails there.
- **A VM's labels come from its own spec.** A copy takes its ingress
  (`ai.discobox.vm.ingress`) from the spec it is made with, never from its
  source, or a copy asked strictly for ingress would get none
  (`TestIngressAskedOffIsTheVMsOwn`).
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
