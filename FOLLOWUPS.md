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
callers that read exactly that did worse with it than with the booking:
- A check runner that withdraws a job with no `decision` after 90 s: the rest
  of the check then runs on the origin.
- A CI land gate's placement reader: a `queued` gate job reads as a gate job
  waiting for room, so other sessions are not placed and their jobs make
  way, running ones too.
- A gate's queue bound: a session's wait for a turn counts against its short
  queue bound instead of its sync bound.
- A gate's free-room reader: a peer's free room reads higher while jobs
  wait.

**Wanted, before it comes back:** a `wait_for` word of its own for this wait,
**and** the callers above reading it: not a gate job waiting for room, and
not counted against a placement bound. `TestAJobWaitingForAScanSlotIsPlacedAndSyncing`
holds today's contract and changes with them.

**When.** Only once both are in the versions that submit jobs.

## Before the next public copy: scrub one commit message (2026-12-01)

**Seen.** The message of `f388524` (the revert of `fbe065e`) names a private
caller's files and line numbers. History is not rewritten for it.

**Wanted.** When `public-prep` is next built from this history, squash or
reword `f388524` with the other commits that name private callers.

**When.** At that build.
