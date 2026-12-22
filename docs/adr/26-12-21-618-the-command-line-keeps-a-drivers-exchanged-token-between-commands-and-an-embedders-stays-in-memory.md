# 26-12-21-618 — The command line keeps a driver's exchanged token between commands, and an embedder's stays in memory

- **Status**: Accepted (supersedes in part, since it has shipped:
  [26-10-23-417](26-10-23-417-the-engine-is-stateless-and-a-driver-keeps-its-state-in-its-provider.md)'s
  "boxd and docker keep no file on the host", for the token boxd exchanges
  an API key for, and only when the command line runs the driver)
- **Date**: 2026-12-21

Accepted by merging #390, 2026-12-22.

## Context

boxd takes an API key (`bxd_...`) only at its token exchange, which answers
a JWT that lives an hour. boxd allows 30 exchanges in 60 seconds from one
source IP. Its refusal says to reuse one JWT "across your workers instead of
exchanging per process" (issue #360).

The driver keeps the JWT in memory (`client.token`,
`pkg/machine/boxd/api.go`). Each `disco-vm` command is a new process, so
each one exchanges the key again. On 2026-12-16 `internal/e2e` ran more than
30 commands in a minute against boxd, twice, and was refused. The cleanup
commands that followed were refused too, and left two VMs and two committed
VMs. A user's script that runs `disco-vm` in a loop meets the same limit.

A program that embeds the engine, such as discobox, holds one driver for
many calls, so the copy in memory is enough for it.

These rules limit where a token can be kept:

- `machine.Config.Dir` is for a driver whose provider is this host's disk. A
  driver whose provider is a service ignores it, and keeps no file on the
  host (ADR 26-10-23-417).
- `internal/cli` holds no code for one provider, so it cannot make boxd's
  exchange itself.
- A driver's secret is never written to disk (ADR 26-11-12-461 §2). That ADR
  treats the JWT as something the provider returns for the secret, not as
  the secret. The JWT is still a live credential: for up to an hour it
  reaches what the key reaches.

Two facts about the code make a saved token workable. Every command's first
call to boxd is `ListRegions` or an account call such as `Whoami`, and both
are unary, so a refused token shows up before any stream opens. And
`internal/fsutil.TryLock` already gives a lock that the operating system
releases when its holder dies.

Two others limit how the driver may wait for a token. `client.token` holds a
mutex during the exchange, and a call waiting on a mutex cannot give up when
its context ends. And a create that fails destroys its machine within one
minute in all (`destroyVM`, `pkg/machine/boxd/boxd.go`), so a cleanup that
spends that minute waiting for a token leaves the machine, which may not
have its egress fence yet.

## Decision

1. **`machine.Config` gains an optional token cache.** It is a value the
   caller passes, as `Dial` is, and not configuration. For an entry's name it
   returns a saved token and its expiry, or runs the driver's exchange and
   saves the answer, a 429's retry time included (§4). It can also drop an entry, but only while the entry
   still holds the token the caller was refused with, so one process does not
   drop a token that another has just renewed. Nil means the driver keeps the
   token in memory alone, as today. The Go names are left to the
   implementation.
2. **The driver decides what is saved, and the caller decides where.** boxd
   saves the JWT it exchanged an API key for, and nothing else. It does not
   save the API key, a JWT given as the key (`BOXD_TOKEN`), or an in-machine
   token. An entry's name is a SHA-256 over the driver's name, the token URL,
   and the key, so another key or another cluster never gets this token. A
   driver with no exchange ignores the cache.
3. **The command line passes a cache of files.** They are in
   `cache/cli/tokens` under the directory `--root` or `$DISCO_VM_ROOT` names,
   or else the per-OS data directory (`machine.DefaultDir`). The carried
   agent's cache is already in `cache/cli`.
   One rule covers every root, the default one included: only this user can
   read a token, and the command line uses only a token this user wrote.
   - **The directory.** `tokens` must be a real directory, not a link, that
     this user owns. The command line sets its access each time, on one that
     already exists too: mode 0700 on Unix, and on Windows an access list
     that names this user alone and inherits nothing from the directory
     above, with this user as the owner. On macOS a directory or file that
     has an access list, which it can inherit, fails the check.
   - **Each file.** It is created new and empty under a temporary name, with
     that access (0600 on Unix). Its access is read back, and only then is
     the token written and the file renamed into place. A file system that
     does not keep the access, such as FAT, so never gets a token. A file
     holds a token with its expiry, a retry time (§4), or both, and never the
     key.
   - **Each read.** The command line opens the file without following a link,
     and checks the owner and the access of the file it opened, not of its
     path. A file that another user owns, or that another user can open, is
     not used. So a user who can write to a directory above `tokens`, and
     swaps in one of their own, can neither supply a token nor read one.
   - When any check fails, or the cache cannot be read, written, or locked,
     the command line uses no cache. It warns on stderr, naming the directory
     and the reason and no token. The driver then keeps its token in memory
     alone.
   - Each write removes the entries that have expired.
4. **One caller exchanges a key at a time, and a 429 is shared.** This holds
   for the processes that share a cache, and for the calls within one
   process, with or without a cache.
   - The lock is held for one exchange request, which has a limit of 30
     seconds, and never during a wait. A caller that gets the lock reads the
     entry again before it exchanges.
   - A 429 is recorded in the entry as a retry time: what `Retry-After` says,
     or boxd's window of 60 seconds without one, and never more than 60
     seconds ahead. Recording it keeps the token the entry holds. Until then
     no caller sends an exchange for that key. A
     recorded time more than 60 seconds ahead, as after a clock change, is
     ignored.
   - No caller exchanges without the lock. So 50 commands started at once
     make one exchange when it succeeds. When it is refused, they make one
     more after the retry time, not 50.
5. **A saved token that boxd refuses is replaced within the command.** When a
   unary call answers `Unauthenticated` to a token read from the cache, the
   driver drops the entry, exchanges the key, and makes the call once more.
   boxd did not authenticate the first call, so it did not run it. A token
   this process exchanged itself is not retried: its refusal is
   `machine.ErrUnauthorized`, as today.
6. **A token that has not expired is used before anyone waits.** The driver
   renews a token five minutes before it expires, as today. When that renewal
   is answered 429, or cannot be served (502, 503, or 504), or the key's
   retry time has not come, the call uses the token it has until that token
   expires. It does not wait.
7. **A call with no usable token waits, for at most 90 seconds in all.** That
   covers the retry time, the lock, and the exchange, so it allows one 60
   second window and one more try.
   - Each call waits under its own context. A call whose context ends stops
     waiting, and does not end another call's exchange.
   - When the retry time is past the call's deadline or its 90 seconds, the
     call returns the 429 at once. It stays boxd's own error, not
     `machine.ErrUnavailable`, as today. A call that could not get the lock
     in time returns an error that says so.
   - `destroyVM` gets its token before its one minute starts, so a wait for a
     token takes nothing from the time to destroy the machine.
   - An embedder's calls wait too. Without the wait the call would fail, and
     an embedder that wants the 429 sooner sets a deadline.
8. **`internal/e2e` uses one root for a whole run against a remote driver.**
   Today each test has a temporary root of its own when no root is
   configured, so each test would exchange the key again. The run's root is
   temporary and is removed at its end, and the token with it.

## Alternatives rejected

- **Only `internal/e2e` exchanges the key, and hands its commands the JWT as
  `BOXD_TOKEN`.** It writes nothing to a user's disk. But a user's script
  would still be refused, and the suite would need its own copy of the
  exchange and of the renewal, since `test:boxd` allows e2e 90 minutes and a
  JWT lives 60.
- **The driver writes the file itself, in `Config.Dir` or a directory it
  picks.** Every embedder would then have a live credential on its disk
  without asking for one, and gain nothing from it, since its one process
  already keeps the token in memory.
- **`internal/cli` makes the exchange, in the key source it passes.** The
  driver would need no change. But the token URL, the `bxd_` prefix, the
  expiry, and what a refusal means are all boxd's, and code for one provider
  belongs below the seam.
- **A command that prints a token, for a script to export as `BOXD_TOKEN`.**
  Every script would have to know about the limit and renew the token within
  the hour. A script that already has a JWT can pass it this way today.
- **The operating system's keychain.** A Linux server or a container often
  has none, so the file would still be needed there. On macOS a new build of
  the binary can prompt the user, which a script cannot answer.
- **A background process that holds the token in memory.** A remote driver
  has no process on the host today. This would add one, with a socket to
  protect and a lifetime to manage, for a token that expires in an hour.
- **Waiting on a 429, with no cache.** Every script of more than 30 commands
  a minute would stop for up to a minute at a time, and would still use the
  whole limit of its address.
- **Checking the owner and mode of every directory above the cache,** as
  sshd does for a user's keys. It would refuse a home directory that its
  user's own group can write to, which some Linux distributions create. The
  check of each opened file already keeps another user's token out.
- **Holding the lock while waiting out a 429.** Each waiting process would
  then repeat the refused exchange and its wait in turn, and 50 commands
  would take 50 minutes or give up on the lock and all exchange at once.

## Consequences

- Commands that share a root and a key make about one exchange every 55
  minutes. #360 is done when `go tool task test:boxd` passes with an API key,
  which needs a run against boxd itself.
- A live boxd token is on the user's disk for up to an hour after a command.
  Only that user can open the file, whichever root it is under. The user's
  own processes, and an administrator, can still use the token until it
  expires. A user who does not want that gives a JWT in `BOXD_TOKEN`, which
  is not saved.
- A command can keep using a saved token after its key is revoked or expires.
  Whether boxd honors a JWT then is unverified (ADR 26-10-24-562). Until now
  that concerned only a long-lived process.
- In a discobox whose proxy swaps a stand-in key for the real one, boxd's
  answer is a real JWT unless the proxy swaps that too (ADR 26-11-12-461).
  The box already receives it in memory, and would now have it on disk.
- A call with no usable token can take up to 90 seconds longer before it
  fails or goes on, an embedder's included. Callers wait at the same time,
  not one after another. Whether boxd counts a refused exchange against the
  limit is not known.
- A command whose renewal is refused goes on with its token for the five
  minutes the token has left, so a create or its cleanup does not fail at the
  first 429.
- A run that is refused before its first exchange has made no VM, so it
  leaves none. A rate limit can still leave a VM in one case: the address
  stays over the limit until the token expires, and then through cleanup's 90
  seconds. The command's error names the machine, as today.
- A process that is suspended while it holds the lock makes the others with
  no usable token fail after 90 seconds, until it resumes or ends.
- The implementation updates `Config.Dir`'s comment, `docs/drivers/remote.md`
  ("Nothing is kept on the host"), `docs/drivers/boxd.md`, the root
  `DESIGN.md` and its proof table, `pkg/machine/DESIGN.md`,
  `pkg/machine/boxd/DESIGN.md`, and the note in `REVIEW.md` on caching a key.
  The fake API's exchange counts its calls, so CI holds these with no key:
  the single exchange, the refused token, one retry shared by many callers,
  a renewal refused with a token in hand, and a cleanup that has to wait for
  a token. The access rules are tested on Unix and on Windows, each with a
  root whose own access is open to every user.
