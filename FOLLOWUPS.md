# Follow-ups

Open items that are agreed but not built yet. Each one says what was seen,
what is wanted, and when it may be built.

## Book a job only when its tree can be scanned (built and reverted 2026-12-01)

**Seen.** A job placed on another node is booked there, in the origin's view,
before it is scanned (SPEC §6.1 step 6a). With the scans bounded (§6.7,
"Scans at a time") it can hold that room while it waits for a scan slot.

**Built and taken back.** Commit `fbe065e` placed such a job only when its
scan could run; until then it was `queued` (`wait_for` "other"), booked
nothing and had no `decision` event, where it is `syncing` with one. The
callers that read exactly that did worse with it than with the booking
(lokalaise, `origin/main` at `29a892319f`):
- `product/backend/cmd/lk/check_place.go:67,483,636,663`: a check job with no
  `decision` after 90 s is withdrawn, and the rest of the check runs on the
  origin.
- `ops/land/gate.sh:2970-2971` (read at `:3118`, `:3609-3623`) and
  `product/backend/cmd/lk/land_stage.go:812`: a `queued` gate job reads as a
  gate job waiting for room, so other sessions are not placed and, at
  `gate.sh:4275-4290` and `:4353-4369`, their jobs make way, running ones too.
- `ops/land/gate.sh:4222-4232`, `:4253-4269`: a session's wait for a turn
  counts against its short queue bound instead of its sync bound.
- `ops/land/gate.sh:3038`, `:3057`, `:5608`: a peer's free room reads higher
  while jobs wait.

**Wanted, before it comes back:** a `wait_for` word of its own for this wait,
**and** the gate (`gate.sh`, `land_stage.go`) and `lk check`
(`check_place.go`) reading it: not a gate job waiting for room, and not
counted against a placement bound.

**When.** Only once both are in the versions that submit jobs.

