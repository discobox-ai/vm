# pkg/machine/served review notes

- **Resolve instances by name and ID in the server’s pool.** A local driver
  uses the instance's ID as a directory. Always hand the driver the instance
  returned by `server.find`, never one built from the request's ID. A new
  route about one VM goes through `vm`, and its client call through
  `vmPath`: a call by name alone acted on a later VM of the name, removing it
  in place of the interrupted install the caller held. A create's
  `From` goes through `from`, never `find`: `find` can return a VM from the
  pool's list, which reports no egress fence, and the create hook may read
  `From`'s.
- **A new route or body field is refused until it is listed.** Every route
  goes through `op` or `vm` with an `Op`; every create field is a `Field`
  checked in `createRequest.set`, and the body is decoded with unknown
  fields refused. A field added to `machine.InstanceSpec` is not served
  until it is added to both, and to `capabilities` where a capability
  reports it. The one exception is a create asked to start
  (`createRequest.Start`): it is not a `Field` but the start it asks for, so
  it is refused unless `OpStart` is allowed, as a start is; an operation a
  create carries out is gated on that operation's `Op`, never listed as a
  field an embedder could allow without it.
- **The version is checked before routing.** `versioned` wraps the whole
  mux, so a client of another version learns nothing else, an unknown path
  included.
- **Every check the engine makes is made again on the server's side.** The
  engine runs on the client, which is the caller's, so a check that lives
  only in `pkg/engine` is skipped by a client that calls the protocol
  itself. The served driver refuses it, or the server does (an egress target of
  another pool).
- **Machine sentinel codes are shared with the guest relay.** Add them in
  `machine.ErrorCode` / `ErrorSentinel`, so JSON refusals and guest
  operations preserve the same `errors.Is` identity. Served-only refusals
  stay in this package. Exec refuses before upgrading; errors after headers
  or frames start cannot acquire a response header, and only a process's
  `Wait` error carries its code, in its error frame.
- **A seam type the protocol decodes whole is a field a pool sends.**
  `createRequest.Egress` is a `machine.EgressTo`, so a field added to that
  type reaches the driver unless `server.target` checks it. The same holds for
  any type the requests embed.
- **What must not reach the guest is forced in `Options.Create`, never left
  to the allow-list.** A listed field lets a client ask, in any direction,
  and an unlisted one leaves the driver's default: neither withholds what the
  default gives. An ingress URL is the case: unlisted, a served boxd's default
  pins one on the internet, so an embedder that serves a driver which can
  give one sets `spec.URLs.Ingress` off, strictly, in its hook. Why: such a
  URL is an inbound path to the guest that its egress fence never sees (ADR
  26-11-12-604).
