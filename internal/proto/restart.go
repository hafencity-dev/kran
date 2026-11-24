package proto

import "time"

// A daemon restart (kran upgrade, kran service restart) carries queued and
// running jobs over to the new daemon when their kran run comes back to it
// (SPEC §6.1 step 8). Both sides wait for each other with these bounds, so a
// client never gives up on a daemon that is only restarting:
//
//   - the new daemon keeps a restored job for its kran run ClientReconnect
//     after it restored it, whether the job runs on its target already or
//     has not started (queued, syncing, setup): a queued job holds nothing,
//     a job in setup is covered by the target's lease and its hand-over
//     hold, and a running one runs anyway (measured 2026-11-24: a precheck
//     on mariuspc was canceled 30 s after the restore of a 22 s upgrade,
//     its client not yet back);
//   - kran run redials ClientReconnect after it lost the daemon: the longest
//     a restart may take until the new daemon serves (DaemonStartBound) plus
//     ReattachWait. The daemon's window counts from the restore and the
//     client's from the drop, so the daemon outwaits the client: a client
//     that is still redialing always finds the job.
//
// Only a daemon that is not back after ClientReconnect is gone; then a kran
// run whose job never started runs it itself (or, with --remote or
// --no-fallback, exits 125).
const (
	ReattachWait = 20 * time.Second
	// DaemonStartBound is how long a restart may take from the old
	// daemon's stop to the new one serving its socket: the old one's
	// graceful stop (5 s), systemd's RestartSec or launchd's respawn (2 s),
	// and the new one's start (store, restore, slice) on a machine under
	// heavy load, with a wide margin.
	DaemonStartBound = 90 * time.Second
	ClientReconnect  = DaemonStartBound + ReattachWait
)
