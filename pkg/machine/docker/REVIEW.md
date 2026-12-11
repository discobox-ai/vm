# pkg/machine/docker review

- **Guard legacy storage before any container mutation.** Check
  labels, mounts and unfinished replacement containers. A fallback
  destroy by ID must inspect the container and verify its pool and VM.
- **A container inherits its image's labels, and `docker commit` copies the
  container's into the image.** Every label an instance's container carries
  about itself is blanked by the commit and set, empty if need be, at
  Create; one that is not leaks into every VM created from a committed one
  (`.committed` included, which would make a container read as committed).
- **A committed VM's tag is removed with `force`, never its image by ID.**
  Forced, the daemon only untags an image a container still runs, so a VM
  created from it stands alone; that container's Destroy removes the
  untagged image. A forced removal by ID would delete what a container
  runs, and an unforced one by tag is refused while one does.
- **A daemon connection that costs a process is never kept idle, and its
  dial has a deadline of its own.** `GuestDaemon`'s connections are relays
  the guest runs; `KeepIdle` is false so `net/http` closes each once its
  answer is read, and `processConn.Close` ends the Exec session, which the
  agent answers by killing and reaping the relay. A transport that pools
  them leaves a `disco-vm pipe` running in the host VM per request. And
  `net/http` dials on a context detached from the request (Go 1.27,
  `context.WithoutCancel`), so a request canceled while its relay starts
  does not stop the dial: `relayReady` does, and a dial that waits on ctx
  alone leaks a relay per canceled request (a review found it; ADR
  26-11-04-412 §3). Every daemon connection must also half-close: an exec's
  stdin ends that way.
- **Every VM on one daemon shares one network and one gateway address.**
  `Create` refuses a configuration that names its own (`spec.Bare` or
  `spec.Networks`, `ErrUnsupported`); a listener this driver binds to a
  network's gateway address, not a container's own, must pick its own
  port fresh (`:0`), never `guest.ServicePort` itself, or a second VM's
  listener collides with a first's (ADR 26-12-10-512 §2, a review found
  it before any code existed).
- **A per-instance behavior gated on "made before or after a change" must
  be checked everywhere that behavior is produced, not only where
  `Service` happens to look.** `Listen` runs at every `Start` and `Boot`,
  not only `Create` (`Engine.announceService`); a staleness check only on
  `Service` leaves `Listen` free to tell an old container's guest to bind
  somewhere its already-fixed Docker configuration no longer reaches,
  breaking it at its very next start instead of at the call the ADR meant
  to catch it at (ADR 26-12-10-512 §2, a review found it before any code
  existed).
