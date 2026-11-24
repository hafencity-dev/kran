# Changelog

All notable changes to kran. Versions follow [semantic versioning](https://semver.org/).

## Unreleased

### A job in a VM is charged only its share of the never-touched pages
- Measured on 2026-11-24 on the Dev-Mac (Mac Studio, 96 GiB; Colima VZ VM of 43 GiB, which never returns memory to macOS): after about two hours the VM had touched 40.2 GiB, inside it MemFree was 13.6 GiB, Cached 23 GiB, MemAvailable 38.7 GiB; the host had 11.2 GiB available, 3.2 GiB above the 8 GiB reserve. kran charged a job with all the free memory the VM never touched (a 10 GiB job about 5 GiB), although most of what the VM serves a job from is resident on the host already.
- Where the node reads what the VM touched, the jobs in it are charged `max(min(old(x), part(x) + c), old(x) - B)` of new host memory, x being their memory together: `part(x) = min(U, max(0, x - T))` (U the never-touched free memory, T = max(0, F - U) the free memory the VM touched before, F the VM's MemFree less its headroom), c the compressed pages, `old(x) = min(x, U + c)` the rule before (never-touched first, the worst case) and B half the node's memory reserve. The guest takes touched pages first, measured on 2026-11-24 on macbook-main (VZ, 16 GiB, right after a restart): touching 8 GiB moved the VM's footprint by +8.80 GB, and with U 5.40 GiB, guest MemFree 13.84 GiB and T about 8.4 GiB a 4 GiB plain allocation moved it by +2.7 MB and a 4 GiB THP allocation by +0.7 MB (predicted: 1.56 GiB uniform, about 0 touched-first, 4 GiB never-touched-first). Untested: jobs beyond T (charged x - T, the logical minimum; reclaim of page cache could make it lower), high-order allocations under fragmentation, other guest kernels; the cap B bounds them, and the reserve takes the rest. A job pays the difference of the sums' charges (the compressed pages once for the VM), the pending claims likewise, so a burst past F claims exactly U + c; U is cut to MemFree, not to F, so a near-fresh VM is charged in full. The host figure, the reserve, every other guard and the unmeasured fallback are unchanged. On the Dev-Mac numbers (U 4.95, F 11.45, T 6.5 GiB) a 10 GiB job is charged 3.5 GiB and does not fit the 3.2 GiB, the largest that fits is 9.675 GiB and the cap does not bind there; after a restart (U 19.15, F 38.35, T 19.2 GiB, 8 GiB reserve) the cap binds: 10 GiB is charged 6.0 GiB. SPEC section 6.3 has the rule.

### Fixed: a job tool run with a `HOME` that does not exist no longer hangs
- Measured on 2026-11-24: in the runner image `go version -m <file>` with `HOME=/nonexistent/x` ran until the job's timeout (rc 124), 8 ms with an empty existing `HOME`; it hung a lokalaise suite for 30 minutes on every container node. Cause (strace, `MISE_LOG_LEVEL=trace`): with a `HOME` that is not a directory mise drops its global config (`Config Files: []`), so the shim finds no version of the tool and runs the next `go` on the system, which is the `/usr/local/bin/go` wrapper, which runs the shim again: an exec loop (196 execve in 3 s).
- The wrappers runner-init places in `/usr/local/bin` now set `MISE_GLOBAL_CONFIG_ROOT=/` for mise when `HOME` is unset, empty or not a directory (the tool keeps the job's `HOME`; a `HOME` that exists changes nothing and nothing is written), and end 127 with "kran: mise has no <tool> for this job" when the same process runs the same wrapper again (other causes of the loop: `MISE_DISABLE_TOOLS`, a job's own global config without the tool, `go = "system"` in a project). Test: `TestRunnerInitWrapperSurvivesMissingHome` (`KRAN_TEST_DOCKER=1`).

### fsync off: the line says what blocks it when a layer above kran holds the seccomp listener
- Measured on 2026-11-24 (mariuspc, WSL2): 50 of 50 container jobs printed `kran: fsync stays on in this job: seccomp: device or resource busy`. The cause is not in kran's call: the kernel allows one seccomp notification listener per process tree while its holder keeps it open, and WSL2's `init-systemd` (parent of systemd, with `Seccomp_filters: 1`) holds one for the whole distro, so `SECCOMP_FILTER_FLAG_NEW_LISTENER` gets EBUSY in every process there, a bare container with `seccomp=unconfined` and the ssh login shell included. Nested `kran internal nofsync` (a kran job starting a job) fails the same way.
- The job still runs with fsync on, but the one line now names the cause ("a seccomp notification listener is already installed in this process tree by a layer above kran ..."). New tests `TestNoFsyncOuterListener` and `TestNoFsyncNestedSupervisors` play the outer layer; the supervisor tests skip with that reason where the environment holds the listener; `TestContainerFsyncOff` fails when the placed job says "fsync stays on". Fsync off itself still needs a mechanism without a listener on such nodes (SPEC 6.8).

### A container job gets a tmpfs of its own at `$KRAN_TMPFS`, and a full one is named
- Measured on 2026-11-24 (mariuspc, WSL2 on a DRAM-less NVMe, fsync-heavy Go test selections, every test green): moving the job's `TMPDIR` from the disk to tmpfs cut wall time by 53-71 %, the job's fsync wait fell from 72-275 s to under 0.2 s and disk flushes from 8-51k to under 1.1k; `TMPDIR` peaked at 237-256 MiB. Until now a container job's `/tmp` was a Docker volume on disk, `/dev/shm` was `noexec,nodev`, and a job could not mount anything.
- Every container job now has a tmpfs at `/kran/tmp` made by the container runtime (`--tmpfs`, mode 1777, exec allowed, `nosuid,nodev`), and kran exports `KRAN_TMPFS=/kran/tmp`. kran does not set `TMPDIR`: a repository opts in (`TMPDIR=$KRAN_TMPFS` in its command or env). `/tmp` and `/dev/shm` are as before. The setup step has a tmpfs of its own; its contents do not carry over to the main step. The size is the lesser of 2 GiB and a quarter of the memory the job books (a 16 GiB job gets 2 GiB, a 4 GiB job 1 GiB; 2 GiB where the booking is not known). `kran run --tmpfs SIZE` or a `[[rule]]`'s `tmpfs = "512MiB"` (or an integer of bytes) in `.kran.toml` sets it; `0` means no tmpfs and no `KRAN_TMPFS`. `kran run` warns about `--tmpfs` above `--mem` or with `--local`; native jobs ignore it. Native jobs, and gx10's local jobs (which are not containers), get no tmpfs and no `KRAN_TMPFS`.
- tmpfs pages count in the container's memory, so a job that fills it meets ENOSPC at the size, or the OOM killer if memory ran out first. A failed job whose ENOSPC line names a path under the tmpfs, or whose tmpfs was at its cap shortly before the mark (a test's cleanup empties it again before the job ends), ends with `tmpfs full: KRAN_TMPFS hit its <size> cap ...` (not marked disk short: a rerun fails the same way); a line naming another path stays the disk's. A job the OOM killer ended says how much the tmpfs held at its last reading; the most it held is `usage.tmpfs_peak`. kran reads it through one `docker exec` of the image's kran (`internal tmpfswatch`, statfs at 40 Hz without forks) that backs off and gives up (logged once) if exec keeps failing.
- Opting in breaks binds of temp files: Docker runs on the Docker host, where `/kran/tmp` is an empty directory, so a container the job starts with a bind under `/kran/tmp` would see nothing. The job's Docker proxy refuses such binds with a message.
- A `.kran.toml` setting this kran does not know is now a warning on stderr (the setting is ignored) and not an error; known settings with bad values stay errors. Kran versions already deployed still stop every `kran run` on an unknown setting, so write `tmpfs` in a repository's `.kran.toml` only after every kran that reads it is this version or newer (`kran version` on each machine and in each image).

### `[runtime.container] fsync = "off"`: a node can skip the disk flushes its jobs ask for
- Measured on 2026-11-24 (mariuspc, WSL2 on a DRAM-less NVMe, three precheck walls jobs): 6,378 fsync-family calls in 60 s caused 3,702 disk flushes; by process, Go test binaries and `lk` 66 % (lk.test 1,918, lk 1,215, release.test 986, core.test 97), containerd and dockerd 23 % (host side), python3 8 %, git 1 %. Go issues fsync as raw system calls, so `LD_PRELOAD` cannot catch them.
- With the setting off (default `"on"` = as before), a seccomp user-notification filter, installed by the job's own user in `kran internal nofsync` (the last exec of kran-init, after every root step), answers `fsync`, `fdatasync`, `sync_file_range`, `msync` and `syncfs` on the job's own files with 0 without doing them, and `sync` with 0. `/kran/cache`, `/kran/tools` and a shared home still sync for real; pipes, sockets and devices keep the kernel's errors. The job's stderr says once that fsync is off; where the kernel (before 5.5) cannot do it the job syncs as before and says why.
- Review fixes: a signal during a receive no longer removes a supervisor worker (16 threads calling fsync under signals hung within 2 s), notification struct sizes are checked before installing, the slot mark is synced and a job whose mark cannot be written keeps fsync on, an image whose kran lacks `internal nofsync` keeps fsync on.
- A slot a job with fsync off used is deleted and synced again when the boot ID of its kernel has changed (a crash left no torn file in `node_modules` or `.next/cache`). `kran status` and `kran doctor` show the setting per node (`info.runtimes[].fsync_off`). SPEC section 6.8 and docs/config.md describe it.

### Fixed: a restored running job waits for its `kran run` the client's whole redial window
- Measured on 2026-11-24 (04:30Z, gx10): `kran upgrade --local-only` took 22 s; of four gx10 jobs running on other nodes, one (a precheck walls job on mariuspc) reattached to its target at 04:30:31 and the new daemon canceled it at 04:31:01 with "its kran run did not reconnect after the daemon restarted", because a restored job was kept for its client only `ReattachWait` (20 s) after the restore, while `kran run` redials for `ClientReconnect` (110 s).
- A restored job that already runs on its target now waits the whole `ClientReconnect` (it runs anyway, and the client is still redialing); a job that has not started (queued, syncing, setup) keeps the 20 s. When the wait ends the daemon logs whether any run session dialled the new daemon for the job and after how long, or that none did ("no kran run dialled the new daemon"), so the next case is diagnosable. A job whose client never comes is still canceled, just later.

### A sync step that runs out its deadline is a busy node, not a failure
- Measured on 2026-11-24 (00:23-00:34Z): three precheck jobs pinned with `kran run -n mariuspc` ended `infra_error` 125 "mariuspc failed to start the job (sync: slot.commit: context deadline exceeded) and no other node can run it" (twice, once `slot.diff`) because the node's WSL disk was saturated (I/O pressure about 60 %, 12.6 ms per write); the node was busy, not broken.
- A `slot.acquire`, `slot.diff` (with its blobs) or `slot.commit` that runs out its own deadline, detected as a typed error where the step runs and never when the job itself is canceled, now queues a job that may run only there (`-n`, `--remote`, `--no-fallback`) again ("waiting: ...") after a pause growing from 1 s to 20 s, for at most 10 minutes, then ends 125 naming the attempts; any other job goes to another node, and the deadline never counts toward the node's circuit breaker. Real sync failures (refusal, digest mismatch, full disk, the job's own setup) fail as before.
- The first retry no longer fails on a commit that outlives the origin's deadline (the node answers `busy` for the canceled reservation until it is released), the 10-minute bound counts steps and pauses only (not time queued behind the I/O gate) and starts again at a rerun, and a call's stream deadline now falls 2 s after its context's so a step deadline is never typed as a transport error.
- `kran jobs` lists only jobs the daemon holds (a stored row without a live entry no longer reads running forever); `--limit` says jobs that have not ended are always listed.

### Fixed: `kran jobs` always lists the jobs that have not ended
- Measured on 2026-11-23: `kran jobs --json` (and `-a`) on gx10 stopped listing job 0hswr7zvx6, running on macbook-temp since 15:30Z, at 22:49Z, and at 16:01Z it missed four gx10 jobs running on mariuspc, while `kran status --json` still showed them; a drain-wait script that read "ended" from the list got it wrong. The list was the newest N by queue time (50 by the API, 20 by the CLI, 1000 with `-a`), so a long-running job fell out once enough newer jobs had been queued.
- Every queued, placed, syncing, setup, running or other non-terminal job that matches the owner, node and state filters is now always listed (live jobs of the daemon included, newest queued first, no duplicates); the limit applies to the finished history only. `kran jobs --help` says so.

### A machine whose I/O is saturated takes no new job
- Measured on 2026-11-23: mariuspc (WSL2, ext4 on a vhdx) was booked with 9 jobs (17.4 CPUs, 47 GiB) while its I/O pressure was 61-86 % and its CPUs 7 % busy (load 50 on 24 threads); jobs failed on timeouts that had nothing to do with their code (vitest "Timeout waiting for worker to respond", a workspace sync's `slot.commit` deadline), and the only lever was a CPU reserve that idles cores.
- `accept.io_pressure_max` (percent, default 50, 0 = off) and `accept.io_pressure_window` (default 60s): a node whose I/O pressure stayed above the limit for the whole window takes no new job, jobs already running are never touched. The node judges it from its own samples and publishes `io_gate` in its state, so every origin applies the same answer: the wait reason says "mariuspc: I/O pressure 72% above its 50% limit for 60 s" ("waiting: ..." where a refused start is shown), and the node's own admission refuses with `busy` (wait, not failure). An older node publishes nothing and has no limit; a short spike admits, and the gate reopens only after a whole window at least 10 points under the limit (no flapping); a stale sample opens it. The origin's own machine and a node's hold class are not held by it. Only Linux nodes measure I/O pressure; a Mac never closes.

### Fixed: the cache trim never leaves a Go module version half there
- Measured on 2026-11-23: mariuspc's trim ("removed 31090 least recently used entries, reclaimed 13 GiB") took Go modules apart by file: it removed rarely read `cache/download/<module>/@v/<version>.info` files while the `.mod`, `.zip` and extracted source stayed, so `go mod download` and `go list -m all` online were fine but an offline `go list -m -json all` (GOPROXY=off) failed with "module lookup disabled by GOPROXY=off" and every wall that loads types went red on mariuspc and devmac.
- A module version is now one unit: its extracted directory and its `.info`, `.mod`, `.zip`, `.ziphash`, `.lock` and `.partial` files, aged by the newest use of any of them, moved out together in the order Go repairs from at every step (extracted directory first, then zip, ziphash, lock and partial, then `.mod`, `.info` last; a failed rename puts everything back) and then deleted. pnpm store versions and mise tool versions were already whole units. Cargo's registry `cache` (.crate) and `src` entries are still trimmed separately (follow-up).
### Fixed: a restart, an upgrade or a flapping link no longer loses a running job
- Measured on 2026-11-23: a restart of mariuspc's daemon that took 71 s ended two running jobs (72 and 85 minutes) "lost contact ... its lease expired"; a 48 s outage of its link (one of several of 13 to 48 s that day) ended two more (93 and 22 minutes); a swap of macbook-main's daemon during a sync ended a `--remote` job "and no other node can run it". About 4.5 hours of running work.
- The lease a supervisor allows without a heartbeat is 120 s (was 15 s); nodes publish it and an origin never gives a job up before the longer of its own and the target's. A daemon that stops on purpose marks its jobs (`handover`): their supervisors wait 10 minutes for the next daemon, and the daemon tells its peers (`node.restarting`), who hold the leases of its jobs, show the node as restarting and wait for it. The first upgrade to this version does not protect jobs that already run (their supervisors are older).
- `--rerun-evicted` now also covers a job lost after it started: it starts again (a new attempt, the rerun mark in its output, at most twice) only after the target confirms that the old attempt is gone (lost exit, or unknown job); a target that does not answer is no confirmation, the job ends `infra_error` and is never run twice. Jobs of an origin older than this version keep the 15 s lease and get no hand-over. A pinned, `--remote` or `--no-fallback` job whose start is cut by a node restart waits for the node (up to 10 minutes) instead of ending.

### Fixed: a Linux node whose Docker is away says so
- With `runtime.container.enabled = "auto"`, a Linux node that has used its container runtime (it built or ran a runner image) and cannot reach Docker lists the runtime as unavailable with the reason instead of leaving it out, so status, doctor and wait reasons name it and the node is read again every 30 s until Docker answers. Before, a Docker that came up a second after kran's daemon kept the node from container jobs for ten minutes, unseen.

### Linux nodes with rootless Docker run container jobs
- On a rootless Docker daemon on Linux, container slots live in kran's slots volume and the sync helper writes them, as on macOS: the daemon's user namespace maps the job's uid to another uid on the host, so a host directory of the node's account was not the job's to write, and every job failed in its first step that wrote into its workspace. The job gets that daemon's own socket (its `DOCKER_HOST`), never the `/var/run/docker.sock` of another daemon on the host.
- Before the first container job, and in each runtime refresh once the runner image is built, kran runs a short container exactly as a job gets its workspace and Docker socket. When the job's user cannot write there or open the socket, the container runtime is unavailable with that reason (no job is placed there; `kran status` and `kran doctor` say it), and a failed check runs again every 5 minutes. Before, such a node reported its runtime as fine.

### Fixed: a job started again on the same machine no longer collides with its earlier attempt
- When the origin starts a job again on a machine where an earlier attempt of it has ended (its setup failed there, say), that machine removes the earlier attempt's record, job directory and containers by the job's exact ID and starts it; one that may still run is never replaced. Before, the second start failed with "job … already exists".

### Fixed: `kran link` advertises the sshd port a drop-in sets
- The port a machine tells its peers to reach it on is read as sshd reads it: an `Include` (Ubuntu and Debian include `/etc/ssh/sshd_config.d/*.conf` at the top of `sshd_config`) is followed where it stands, its files in sorted order, and the first `Port` wins; nothing after the first `Match` counts. Before, only the main file was read, and a port set in a drop-in was advertised as 22.

### A machine can let in only allow-listed forwarded variables
- `accept.env_allow = ["GOFLAGS", "LK_*"]`: other machines' jobs get only the forwarded variables that list names (names, or prefixes ending in `*`), plus kran's own (`KRAN_*`) and the always-forwarded ones (`TERM`, `LANG`, `LC_*`, `TZ`, `CI`, …). Every other name is dropped on that machine before the job starts; its log names them, and `kran run` says which ones the job runs without there (names only, at most 12). An older origin gets the same drop, without the line. Absent: unchanged.

### Fixed: a full VM no longer ends the shared test servers first
- A container a job creates through kran's Docker proxy with a restart policy of `always` or `unless-stopped` (a test database server, a service meant to stay for later jobs) gets Docker's oom score 0, the machine's own containers' place, never the job's score. Before, servers created by a `--mem` job got 500 and were what a full Linux VM ended first, beside jobs at 100. Containers created before keep their score until they are recreated.
- In a runtime with memory of its own, the containers kran jobs created and left running (labelled `kran.created_by`) are counted at the most each used since it started (at most its limit): the runtime's room is that much smaller, and what they do not use now comes off its live memory. Their memory was booked by nobody, and lending handed it out. The machine's own containers are counted, as before, by what they use now, so that their peaks never take the room a machine holds for a class. A wait reason names the counted containers.
- A job the machine's (or its VM's) out-of-memory killer ended below its own cap, or whose cap is more than the whole VM, is no longer reported as hitting its cap: its end says the machine ran out, and it is started again like a lending end where its caller allows. Which it was is read from the job cgroup's `memory.events` (`oom` counts its own limit, `oom_kill` every kill); where they cannot be read (a container in a Mac's VM) the end keeps its old wording and exit and is not started again. A native job without a cap is started again at most once, and not at all when it was the largest user of its slice.
- Containers a job creates through kran's Docker proxy are labelled `kran.created_by=<job id>`, and `kran status` (and `--json`) lists the containers that are not kran's a machine counts, with the figure counted and the job that created them. Their peaks stay counted while the Docker stats read is old.
- kran's three kinds of end are kept apart, and apart from a job's own cap: job records carry `evicted_by` and `ended_by` (`lending`, `hold`, `runtime_oom`, `own_cap`), each machine counts `evicted_today` (lending only), `runtime_oom_today` and `own_cap_today`, and `kran status` says "ended for lent memory", "ended as the machine ran out of memory" and "hit their own memory cap" apart.

### Memory is booked by the family's use at the job's age
- Where a machine lends memory, a job whose curve family has a use curve is booked at what the family's runs still used from the job's age on (p90 × 1.25), at least its own peak so far × 1.25, from its admission: no warm-up at the learned need and no margin of × 1.5 or 1 GiB over its peak. A curve family is the command family in the repository, the shape of its arguments (flag names without values: a whole package and tests by name are two) and its CPU class. A curve speaks only for ages at least 20 of the family's last 24 runs lived to; older, a run that shows more than the curve at its age, and every run of a family for 24 hours after kran's lending ended one of them, are booked by their own peak as before. Targets report each run's memory by age; the rule starts by itself once a family has its 20 runs on machines of this version. Measured before: two laptops booked three to four times what their jobs used, and the peak rule's margin explained 82 to 89 % of what was booked and not used.

### Fixed: a sync helper binary cut short no longer stops every container job
- The Linux kran binary is copied into the sync helper under a temporary name, checked by its SHA-256 and only then renamed; an existing one is checked by content (not only `test -x`) at first use and after the helper answered nothing, and copied again when it does not match. Before, a daemon restart during the copy left a third of the binary in place and every container job's sync on that machine failed until the helper was recreated. `kran doctor` names such a binary.

### Fixed: the cache trim never keeps a cut mise install without its marker
- A container job killed during a `mise install` leaves a half install in the tools volume and mise's `incomplete` marker in the cache volume; mise sees the marker and installs the version again at the next job (tested with a real kill). The trim deleted the two as separate entries, so it could remove the marker and keep the half install, after which every job of that tool version on the machine failed. It now removes such a half install together with its marker.

### A home of their own for chosen jobs
- `[runtime.container] fresh_home_for = [terms]` gives the container jobs that match an empty home of their own and a PATH without the shared cache's bin directory: nothing another job left in a home runs before or as their first line. Caches and toolchains stay shared.

### kran answers for its own reading of a tree
- `kran run --print-spec [--dir DIR] -- <cmd>` prints, as stable JSON with a format version and without the daemon, what kran would run for the command in that directory: the matched `.kran.toml` rule, the job's requirements (sizes, os, firm, rerun_evicted, no-docker, toolchains, kept here and why), priority, labels, setup and its source, sync lists, the environment `.kran.toml` sets and the names forwarded or dropped from the caller's. Two trees are compared by their output without `where`.

### Held room lent while its class is away
- `[accept.hold] lend_to_restartable = true` lends the room a machine holds for a class to other machines' jobs that may be started again, estimated to end within `lend_max_run` (10m), once the class has been away `lend_after_quiet` (3m). A job of the class is placed and admitted as if those loans were not there, and the machine ends as many as it needs at once (newest first); their origins start them again in front. A job ended twice for the class waits for other room. `kran status` shows the lent room and the ends per day. Nothing is lent while a linked machine runs an older kran. Off by default.

### Every machine's jobs in one view
- `kran status`, `kran top`, the dashboard and `/api/v1/state` (`mesh_jobs`) show the running and waiting jobs of the machines linked directly, each with its origin, as that origin shows it, marked `of <origin>`. Shown only: nothing here schedules, cancels or changes them. An origin that stops answering has its jobs shown stale with the time of its last answer for a minute, then left out. The dashboard's job lists gain an Origin column and the filter "This machine's only". Both machines need this version (peer method `mesh.jobs`).
- The origin's scan of a working tree may take a minute (it was 10 s and failed under load); a scan running longer than 3 s is named in the job's waiting line.

### Room held for a class (`[accept.hold]`), fixed in live use
- The held room is exact: the 25 % CPU overcommit applies to a job's own CPUs, never to the held part (before, jobs outside the class could book 14 CPUs beside a 12-CPU hold on 22). The machine's own admission uses the same rule.
- While the class's own jobs run, what is held is the hold less what they booked: the hold and the class together keep the larger of the two from other jobs, not the sum. Status gains `hold_in_use`; "free for other jobs" follows it.
- A machine re-reads its runtimes at once when one comes back or the reading inside it reports another memory total (a resized VM was booked at its old size for up to 20 minutes).
- An unmeasured command of family other (a wrapper script) is estimated at 10 minutes instead of 3 seconds, so it is never taken for a short job.
- `kran doctor` points out an `accept.max_jobs` below what a machine's CPUs and memory would take.

### Measure, do not declare

- A caller's `--cpus`/`--mem` (or a rule's) is a ceiling once kran has measured the job (its own runs, else its family in the repository): the job is booked at the measured estimate, capped by the flag (`Estimate.source` says `learned, capped by flag`). The memory cap and a container's `--cpus` still come from the flag. With nothing measured, or on a machine running an older kran, the flag is booked as before.
- Commands kran does not know (family "other", mostly wrapper scripts) learn per wrapper in each repository (`other:bash check.sh`), and an unknown wrapper starts from what the repository's other wrappers needed.
- `kran status` shows per running job what it asked for, what it is booked at and what it uses now.
- The flag is a ceiling only over the job's own history (its runs, its family's runs in the repository, its own wrapper's runs): a wrapper that has never run is booked at its flag, never at the figure of the repository's other wrappers.
- `kran run --firm` (or a rule's `firm = true`) books the flag whatever was measured. `accept.measured_booking = false` turns measured booking off on a machine.

### Workspace slots follow the machine

- A machine runs as many jobs of one repository at once as it has room for, not four: `accept.slots_per_repo` (0 = one slot per two CPUs, at least 4), bounded by the disk (beyond 4, a new slot only while the disk keeps its reserve after it; extra slots idle for a day are deleted). The scheduler counts slots: a machine whose slots of a repository are all in use is not chosen for another job of it, the job waits and says `all N workspace slots of this repository on <machine> are in use`, and the machine's admission refuses it as busy. A job that still loses the race for a slot goes back to the queue instead of failing (before: `no free workspace slot … for 1m0s`, then exit 125 with `--remote`). An older machine keeps its four and does not report slots.

### Lending what running jobs do not use

- A machine lends what its running jobs booked and do not use to other jobs: CPUs by default (`accept.lend = ["cpus"]`; the CPUs jobs ask for there together stay at most `accept.cpu_asks` = 2 × its CPUs), memory only where it is switched on (`lend = ["cpus", "mem"]`): only by jobs with a history of their own, never below it, never by container jobs with the Docker socket, within `accept.mem_asks` = 1.25 × its memory, and a job that starts on lent memory is the first the kernel ends and says so. Nothing is lent by a job of the machine's hold class, by a `--firm` job (`kran run --firm`, a rule's `firm = true`), or while the machine is short of memory. Status gains `booked`, `lends` and `ask_limit`; `allocated` keeps its meaning; a running job gains `booked`. `kran status` shows per machine "asked … · booked … · using …" where it lends. A job that may lend memory ranks after every borrower (1000) and every other kran job, still before the owner's own processes (100); on a machine that lends memory, native kran jobs that neither borrow nor lend get 500, so they too rank above a lender; other container jobs rank 900 without `--mem` (was 1000) and 500 with it. A job in a Linux VM lends nothing while the VM is short of memory.

### Seeing what machines do

- `kran status`, `kran top` and the dashboard show per machine what its kran jobs booked and what they use now (`NodeState.in_use`, new; `allocated` keeps its meaning, the sum of what the jobs were admitted with).
- kran's memory estimate from a command's own runs gets the same headroom as the repo-family estimate (×1.25 on the largest peak, p90 from 10 runs), blended upward with the estimate it replaces while it rests on few runs.
- A VM job's wait reason no longer says the host "is short of memory" when it is not: when what placed jobs have not used yet would take the host below its reserve, it says that.

### Room a machine keeps free

- `kran reserve <machine> --cpus N --mem SIZE` and `kran reserve <machine> --clear` set a machine's reserve from any linked machine (peer methods `node.reserve`, `mesh.reserve`; `accept.pause_from` decides who may), kept across its restarts and shown with who set it in `kran status`, `kran top` and the dashboard, which can change it beside the Drain button. Raising it never stops a running job: kran.slice's limit never falls below what the jobs in it use when the reserve rises, and follows down as they end. A reserve as large as the machine (or larger) is refused with the machine's figures. An older machine is not changed, and the command says so and exits 1.

### Cache trim

- The pause of container jobs for a starved cache trim is bounded at 15 minutes in all (waiting and trimming), ends whenever the trim ends (before, a trim that timed out kept the pause and started again), is not started when the last trim had nothing more it may delete (that judgement lapses after an hour, or as soon as the Docker disk has less free than that trim left), and its reason says since when, what it waits for and until when at most.

### Pausing a machine

- `kran drain <machine>` and `kran resume <machine>` (and `kran top`'s `d`, and the dashboard's Drain/Resume button) take effect on the machine they name, typed on any machine linked with it: the machine drains or resumes ITSELF, so every linked machine sees it draining, with who drained it and when, and none places a job there (before, a drain typed on X for Y stopped only X's own sends, and `kran resume Y` typed on X for a Y that had drained itself printed "accepts jobs again" and changed nothing; the dashboard's button did the same). A resume reports the machine's real state afterwards and exits 1 when it still takes no jobs. When the machine cannot be asked (offline, or it runs an older kran), the drain holds on this machine only, and the command says so and exits 1. `--here` keeps the old meaning on purpose. The drain survives restarts of the drained machine. `accept.start_drained = true` makes a machine join drained until its first resume (from anywhere); after that the last drain or resume holds across restarts. `kran pause` is an alias of `kran drain`. The API answers drain and resume with the machine's state (`proto.DrainResult`, 200) or 409 with the reason; the new peer method is `node.drain`. Mixed versions: an older machine named is drained from the asker only (said so); an older asker keeps its old local meaning.

- The whole mesh in one view: `kran status`, `kran top`, the dashboard and the state API also show the machines a linked machine links (one hop, new peer method `mesh.nodes`, asked every 5 s with a 3 s bound per peer), marked `(through <machine>)` / `via`, with that machine's figures. Nothing is placed there; a machine whose linking peer is offline shows as `not seen`, never free; each machine appears once. A drain or resume of such a machine goes through the peer that links it (`mesh.drain`) and is recorded as `a through c`. An older peer contributes nothing.

### Room held back for a class of jobs

- `[accept.hold]` (`cpus`, `mem`, `for`) keeps room on a machine for one class of jobs (the accept rule's terms): a job of the class may use the whole machine, any other job, the machine's own included, fits only while that room stays free after it. Every scheduler counts it (the need of a job outside the class is its own plus the held room in every fit check; it is booked with its own size), and the machine's own admission refuses such a job as `busy` with the reason, so an older origin places it elsewhere or waits for a pinned one. `kran status` shows `12 CPUs, 10.0 GiB held for class=ci (6 cpus, 30.0 GiB free for other jobs)`, the state API `free_outside_hold`. No running job is ever stopped for it.

### What a machine takes

- A machine can say which jobs of other machines it takes: `accept.pinned_only` (only jobs that name it), `accept.refuse` and `accept.take` (terms over the job's labels, `key` or `key=value`, and its owner, `owner:<kind|id>`). Every scheduler skips a machine that refuses a job (its status carries `accept_rule`; `kran status` shows it in a few words), and the machine's own admission refuses it too (code `refused`, at `admit` and again at `job.start`), so an older origin cannot place it there. A job that may run only on machines that refuse it (`--node`, or `--remote` with every other machine refusing) fails at once with their sentences. An older origin that does not say the job's labels is refused by a machine whose rule needs them, and places the job elsewhere. An older machine has no rule and takes everything.

### Environment

- `kran run` says which variables it kept home as secrets when a job runs on another machine: one stderr line, names only, never a value (`kran: not forwarded to mac, names that look like secrets: SIGNING_KEY_B64 (forward one with --env NAME)`), once per run; `-q` silences it, `--json-events` gives the event `env_dropped`. Before, a dropped name was reported nowhere. A caller that counts a job's output lines leaves out the lines that start with `kran: `, as for every line of kran's own.

### Fixes

- A queued job is no longer started outside the daemon's books by a daemon restart (15.11.2026: a queued heavy job was "lost" at a restart: its `kran run` gave up after 20 s, ran the command itself unbooked, and the new daemon canceled its record). Both sides now wait for each other with one set of bounds (`internal/proto/restart.go`): the restarted daemon keeps a restored job for its `kran run` 20 s, and `kran run` redials for 110 s (a restart of up to 90 s plus those 20 s). The daemon names every job to its `kran run` in its first frame, so even a job that was not yet queued reattaches. `kran service restart` and `kran upgrade` hold new jobs while they wait (a job submitted meanwhile prints `kran: waiting: a restart of kran is pending; this job joins the queue after it (at the latest at …)` and is queued by the new daemon), and wait, up to 10 minutes, only for jobs syncing or in setup and for queued jobs of a `kran run` older than this version; queued jobs of a newer `kran run` carry over. Ordinary restarts need no `--force`; `--force` first says what it puts at risk. A wait that runs out changes nothing and exits 1.
- `kran upgrade --version` accepts builds between releases (`0.1.12-5-gf7c1755`), the versions kran runs between tags. They come only from the binary cache, checked against the `SHA256SUMS` that the new `make cache` writes at build time; they are never downloaded or built. `--version` installs exactly that version, also an older one, so the way back is one command per machine: `kran upgrade --version <old> --local-only` here, `kran upgrade --version <old> -n <machine>` for one linked machine (new `-n`: nothing is fetched, installed or restarted here). A peer taken to another version than this machine runs gets that version from the cache, never this machine's own binary (before, an upgrade back would have pushed the running binary as the peer's linux runtime); a build between releases comes from the verified cache also when this machine runs it. The version is checked first against one grammar (`x.y.z`, `x.y.z-tag`, `x.y.z-N-g<hex>`; no separators, `..`, whitespace, leading dash or `-dirty`). A copy pushed to a peer is checked against its digest on the peer before it replaces the binary. Every way back fails loudly (exit 1) instead of reporting success: `-n` succeeds only when the peer's daemon reports the version asked for, and says what is installed and running there otherwise; `--local-only` checks that the restart can happen before it replaces the binary and succeeds only when the restarted daemon reports the version asked for; otherwise it says `the binary on disk is now kran X while the daemon still runs Y (…). Finish it with: kran service restart`, with Y as the daemon reports it. `SHA256SUMS` guards against mix-ups, not against the user. A Mac peer gets the linux runtime of the version first and its own binary second, both from this machine's (verified) cache and both checked on the Mac: when the runtime cannot be provided or either copy fails, the Mac keeps running what it ran and the command exits 1 (before, the runtime came after the binary, and its failure was a note beside a success). A peer's restarted daemon is read for up to 90 s until it reports the version, so a slow Mac is not reported as a failure.

- The first container job after an upgrade no longer pays for the new runner image (15.11.2026, mac: the first container job after the upgrade to 0.1.12-5 ended with `infra_error`, "the Linux runtime on mac is still being prepared (first use)", and no other node could take it). A node that ran container jobs before builds the image of the new version when its daemon starts, and its container runtime is unavailable until then (`mac: no linux runtime (preparing the Linux runtime for this kran version (since 22:38:45); container jobs run elsewhere or wait for it)`): a container job runs elsewhere or waits. A failed build is named in the reason and retried after 5 minutes. A node that never ran a container job still builds lazily, so it pays nothing.
- A learned estimate no longer caps a job that kran.slice bounds (15.11.2026, server: five times since 13.11. a local job without `--mem` ran in a scope with `MemoryMax` from its estimate, at least 8 GiB, no swap; a long check run that had started running more tests outgrew it, the kernel killed a compiler, systemd stopped the rest with TERM, and the job ended with no reason). Which job gets which cap now: with `--mem` (or a `.kran.toml` rule's `mem`) every job is capped at twice that, at least 2 GiB; without it a Linux local job in its scope under kran.slice, and a remote native job on a Linux target that runs jobs in scopes under that slice, get no cap (the slice bounds all kran jobs together; the estimate places and books the job); every container job, a native job on macOS, and a native or local job on Linux without a systemd user session keep the node's default cap of twice the estimate, at least 8 GiB, as before, since nothing above them bounds their memory (one runaway job in a Mac's Docker VM could otherwise make its kernel kill another job, a test database or the sync helper). The message for a default cap says so and does not name `--mem` as its source. Never `MemoryHigh`: a throttled unit raises memory pressure for the whole user slice and systemd-oomd then kills its largest cgroup. A local job still runs in its own scope (with `TasksMax`), cap or not.
- kran says how a job ended when its own output does not: `kran: the kernel's out-of-memory killer ended a process of the job on server: the machine ran out of memory (the job has no memory cap of its own); journalctl --user -u kran-local-<id>.scope shows more`, `kran: job hit its 40.0 GiB memory cap on server (from --mem 20.0 GiB) — rerun with --mem 80G`, `kran: job ended by signal KILL on server`. A local scope's systemd result is read at every ending, not only after a KILL (an OOM kill shows as TERM for the rest of the scope), and a failed scope is reset. The line is `kran run`'s, `kran jobs --why`'s and is repeated by `kran logs` after the output. Signals kran run passed on (Ctrl-C) and `PIPE` stay quiet; uncommon signals are named (`SEGV`, not `segmentation fault` or `11`).
- Small jobs no longer wait behind a job that has waited longer (15.11.2026: with two long check runs running and a third of 20 GiB holding server, six tests of 1–3 s waited 30–60 minutes with 13 of 20 CPUs idle). A job may pass a held one when, by the estimates, it ends before the held job can start (only when that start is known: with non-kran load, another origin's jobs or a job larger than any node in the way nothing passes by ending first), or fits in the room left beside it once it starts (CPUs counted as the held job's own admission will: at most free − held / 1.25). The held job cannot starve: once only jobs that passed it stand in its way, nothing passes it any more except into room it does not need, so it starts when those end. Waiting reasons are unchanged; the daemon log names the job a placement went ahead of.
- Running local jobs are measured by their systemd scope's cgroup instead of their process group (15.11.2026: two long check runs that used gigabytes read as 160 MiB each, because their tools run in process groups of their own; the scheduler then took their whole 20 GiB reservations off the 58 GiB server had available again, `kran status` showed 8.5 GiB free, and a 14 GiB job waited). Free memory is what the machine has available minus the part of each running job's reservation it has not used yet; the same measurement stops a local job's own CPU load from counting as load beside its CPUs. Without a scope (macOS, no systemd user session) the process group is measured as before. Page cache the kernel can give back (`memory.stat` `active_file` + `inactive_file`) is not counted as use, locally and for remote jobs in their job cgroup: a build that read many files is not booked as using what `MemAvailable` already shows as available.
- Kill order in a full VM or host: kran's job containers are started with `--oom-score-adj` 1000 (no `--mem`) or 500 (with `--mem`), so when a Mac's Docker VM (which also holds the Mac's own appliance containers, at Docker's 0) or a Linux host runs out of memory, the kernel ends a kran job first, a job without `--mem` before one that asked for its memory; kran's sync helper and cache trim stay at 0. A container a job creates through kran's Docker proxy (a test database, a compose service) gets at least the job's score: a higher one asked for is kept, a lower or negative one is raised, `OomKillDisable` is dropped; updates and execs pass unchanged. With a score the proxy sends its own encoding of every create and refuses with 400 one Docker could read otherwise (another spelling of `HostConfig`, `OomScoreAdj` or `OomKillDisable`, one given twice, a body that is not exactly one JSON object), and sends every request with `Connection: close`. The order is a default against accidents, not a fence: Docker's own socket is in every job, a privileged exec can re-score a container, and `docker build` steps run at BuildKit's own score. The score is set only when kran creates a job container, or in a job's own create request. A container killed far below its cap (measured peak under half of it) is reported as "the kernel's out-of-memory killer ended the job on mac: mac's Linux VM ran out of memory and took this job (…)", exit 137, instead of "hit its memory cap".
- `kran doctor` reports `fs.pipe-user-pages-soft` of every kernel kran's jobs run under (a Linux node's own, a Mac's Docker VM's) and warns at the kernel default 16384: all jobs of a node run as one user, and once its pipes hold that many pages every new pipe gets one page and a writer that fills it blocks (a Go test helper hung 45 minutes that way). It says where to raise it to 262144; kran never changes it itself and does not configure the Docker VM.
- Key material and git's configuration in the environment stay home (`kran run` forwarded `RELEASE_SIGNING_KEY_B64`, `BACKUP_KEK_B64`, `CLIENT_CERT`, `OPENROUTER_KEY` and `GIT_CONFIG_VALUE_0` to the job: the filter knew `API_KEY` and `ACCESS_KEY`, not a key named otherwise). A name with KEY, KEK, P12, PEM or CERT as a whole element, between underscores or at an end, is now a secret (`MONKEY` and `KEYBOARD_LAYOUT` still pass), and so are `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_<n>`, `GIT_CONFIG_VALUE_<n>` and `GIT_CONFIG_PARAMETERS`, together, since a count without its pairs makes git fail. `env.forward` or `--env NAME` still forwards one by name. Dropped names are not reported, by name or by value.

### Upgrades

- An upgrade never leaves a node without a runtime it had (19.11.2026: after an upgrade a node's daemon reported the new version, but its container runtime was unavailable: the runner image of the new version could not be built, `failed to export image: failed to set parent sha256:…: unknown parent image ID`, and the node ran no container job until it was taken back). Before `kran upgrade` replaces the binary or restarts the service on a node, the version asked for prepares its Linux runtime there while the old daemon keeps serving: its binary is put beside the installed one (in the node's binary cache) and run as `kran internal prepare-runtime`, which finds or builds the runner image of exactly that version. Only then is the node switched, and its container runtime is available at once. When the image can be neither found nor built, nothing is replaced and nothing restarted, the command exits 1 with the engine's error in one line and says which node was left on which version. A node without a container runtime, or one that never ran a container job, is switched as before. An operator can prepare a node ahead by hand with the new version's binary: `kran internal prepare-runtime --build` builds its runner image also on a node that never ran a container job, and touches no daemon. The same on the way back: an older version that cannot prepare itself is switched to only when its runner image is still on the node (or with `--force`, which says what that risks).
- The reaper no longer removes the previous version's runner image right after an upgrade. At its first pass the new daemon removed it while the new image was still being built from its cached layers; a legacy builder then fails at its first step that is not a cache hit with `unknown parent image ID`. It now removes nothing while this version's image is not built, and afterwards keeps the two runner images of other versions the node used last (the way back, and one prepared for a next version).
- A runner image build that fails on cached layers (every step before the failing one a cache hit) is built once more without the cache, at most once per 5 minutes; that needs the network like a first build. A build that fails in a step whose command ran is not retried. The failure is one bounded line naming both attempts. kran does not choose the engine's builder: BuildKit where the node's Docker CLI has it, the legacy builder elsewhere.

### Placement

- Room for a job is judged in the runtime it runs in. A container runtime that does not run on the node's own kernel (a Linux VM behind the engine: its total memory or its OS differs from the host's) has memory of its own, and a job in it is admitted by the room in that VM. Before, such a job also had to fit the host's available memory in full, on top of the VM's memory that the host had long set aside: a node whose VM was nearly empty refused jobs because another program on the host used memory. Now the node reads the VM's own `/proc/meminfo` every 5 s (in kran's helper container; nothing is started for it) and charges the host only with what the job can newly take from it: the VM's *free* memory, which a lazily backed or ballooned VM may not hold on the host yet, and what the host keeps swapped out or compressed, which may be the VM's pages and comes back when a job touches it. Memory the VM already holds as cache costs the host nothing new. The rule is the same for every hypervisor and never admits more than before where kran cannot be sure. The job must fit the host in full, as before, without a fresh reading from inside (also: a node running an older kran), when the host does not report its memory pressure or (macOS) its compressed memory, and while the host is short of memory: under memory pressure, with less than a tenth of its memory available, or below its owner's reserve (counting what jobs admitted there, natively or into the VM, will still take from it). The wait reason says which (`… is not measured from inside, so the job must fit … too`, `… does not report its compressed memory, …`, `… is short of memory, so the job must fit it too`, `… and its Linux VM would take 6.0 GiB more of it`). A runtime that itself has no room is named as such (`…'s Linux VM has 2.1 GiB free`). The owner's reserve keeps protecting the host for native jobs; inside the VM a derived headroom (5 %, at least 512 MiB) is kept for its own system. Native jobs, and container jobs on a Linux node without a VM, are admitted exactly as before. What it costs: a host that keeps much memory of other programs swapped or compressed is charged with it, and then the result is the old one.
- A macOS node reports the memory it holds compressed (`metrics.mem_compressed`, from `vm_stat` with every sample), and every node whether its memory pressure was measured (`metrics.mem_pressure_measured`). The reading inside the VM keeps its 5 s interval on an overloaded node, so the node does not switch between the two rules; the daemon logs one line when the runtime is measured from inside and one when it no longer is, with why.
- Backfill (a small job passing a held one) counts a held job in such a runtime by the same charges, so a job cannot pass into host memory the held job's start needs.
- A job's memory cap in such a runtime is bounded by the memory available in that runtime, not by the host's (which can be larger than the whole VM, or smaller than its room).
- `kran status`, `kran top` and the dashboard show both figures for such a node: the host's free CPUs and memory (what a native job gets) and the VM's (what a container job gets), e.g. `2.0 GiB of 64.0 GiB mem free · Linux VM: 6 of 8 cpus, 12.0 GiB of 16.0 GiB mem free`; while the machine itself gates such a job, `kran status` adds why (`(bound by the machine: not measured from inside)`). Other nodes read as before. `--json`: `nodes[].free_by_runtime`, `nodes[].runtime_guard` and `nodes[].metrics.runtimes.container.inside` are additions; `free` keeps its meaning, the host pool. A script that reads `kran status --json` to see where a container job fits reads `free_by_runtime.container` for a node that has it.
- Mixed versions: nodes of this and older versions work together in both directions. The rule takes effect for a node once that node and the node that submits run this version; until then jobs wait as before.

## 0.1.12

### Fixes

- `kran upgrade` on a macOS node now also fetches the linux binary of the new release into its own cache (`<cache>/bin/<version>/linux-<arch>/kran`), so a Mac that upgrades itself can still run container jobs afterwards (mac, 10.11.2026). It is the same download, `checksums.txt` check and temp-file, fsync, rename install that fills a peer's cache, and it happens before the native binary is replaced and the daemon restarted: if the linux asset is missing or does not verify, `kran upgrade` stops with a message and changes nothing, so the node is never left worse than before. With `runtime.container.enabled = false` nothing extra is fetched; a Linux node never fetches anything extra. `kran upgrade` prints where each binary went, and running it on a node that already has the target version but lacks the linux binary repairs that too.
- A node whose own Linux binary is missing no longer looks healthy (10.11.2026: mac's daemon was replaced by hand with a `0.1.10-6-gc9403ef` build, only the darwin binary; the container runtime's `…/kran/bin/<version>/linux-arm64/kran` was not there, the daemon came up online, and for over an hour every container job offered to it waited with "mac: no linux runtime" and ran on the other machine, unnoticed). The daemon now checks that file (present, a regular file, executable) at start and whenever it re-probes: it logs one line per change with the exact path and the fix, `kran status` prints `! mac cannot run container jobs: its linux runtime for … is missing at …` (JSON: `info.runtimes[].problem`; the dashboard node card too), and the wait reason of a job says the same instead of only "no linux runtime". The node stays online for native jobs and is simply not eligible for container jobs. It does not refuse to start, because that would also take its native jobs away. The fix names `kran upgrade` only for a release version; a development build has no published asset, so nothing is downloaded and the message gives the path to copy a build to. `kran service restart` and `kran service install` print the line too.

## 0.1.11

### Fixes

- A node that failed to start a job no longer keeps that job for the rest of its life (09.11.2026: a CI gate's docs job was refused once by a mac that was short of memory at that moment, then waited more than 1 h 48 min for a busy server while mac sat idle with 19.7 GiB free). The node sits out for that job only for a backoff: 1 minute, doubling with each failure on that node, capped at 5 minutes. The waiting job is placed again on every scheduler tick by the rules of a new job and takes any node that has room, the failed one once its backoff ended. The wait reason names the backoff and when the node is tried again (`mac: failed to start this job (…); backed off for 1m, tried again in 40s`). The two remote attempts a job gets before it falls back to the origin also end with the last backoff, and a job that may run nowhere else (`--remote`, `--no-fallback`) still fails at once.

- A command that runs something only this machine has stays here with the reason, instead of failing on another node with "No such file": a workspace file git ignores (a locally built `bin/tool`, unless `sync.include` names it), a personal tool from `~/.local/bin`, `~/bin` or `~/go/bin`, or a `cd` out of the workspace. A command that builds the program first (`make tool && bin/tool docs check`) may still go. Before, `bin/tool docs check` failed on the Mac every time, so kran also never learned that the docs check runs about 5× faster there.
- Linux: a local job's command line reaches it exactly as given. Newer systemd-run (Ubuntu 26.04) expands `$VAR` and turns `$$` into `$` in the command it starts unless told not to, so `sh -c 'echo $HOME'` or `kill $$` arrived mangled; kran passes `--expand-environment=no` where systemd-run knows it.
- A kran volume removed or recreated behind kran's back (a disk cleanup ran `docker volume rm`) no longer stops every container job on that node until the daemon restarts: Docker recreates a missing volume empty, without the directories jobs mount from it ("cannot access path …/kran-cache/_data/home"). kran checks the volumes it set up before each container job (one API call each) and sets them up again.

## 0.1.10

### Placement

- A busy origin is relieved: while it is under contention (memory, I/O, CPU pressure) or most of its CPUs are taken, a check of 30 s or more (tests, vet, type checks, lints: commands whose result is their output and exit code) goes to another node where it is expected to take up to 25% longer, scaled by how busy the origin is. Commands that may write files the caller needs (builds with an output, `--fix`, snapshot updates, coverage files, redirections into files) never move for this. A relieving job takes only spare room: the node keeps half of its CPUs and memory free for jobs that must run there, such as a CI gate's pinned runs. The reason says so (`server is busy (I/O pressure 46%): relieving it is worth up to 12% longer`).

## 0.1.9

### Fixes

- A daemon restart (for example `kran upgrade`) no longer makes queued jobs run on their own: `kran run` reattaches to a queued job (its ID comes with the first "waiting" notice) instead of running the command next to the daemon's accounting, so an upgrade on a busy machine does not start every queued job at once.
- Jobs that keep running across a daemon restart are counted again on both sides: the restarted node showed them as free room ("0 running") until they ended and could take more jobs than it has room for.

## 0.1.8

### Fixes

- A peer that rebooted is noticed as soon as it connects again: the connection to its previous run, which a reboot that cut the network first leaves half open, is closed at once instead of after up to a minute of silence (start times in the hello).
- A job that runs here because no other node could take it says why (`mac's Linux VM has 409 MiB free`, `mac: draining`, `mac (Linux container) cannot hold 40.0 GiB`) instead of "no other node has room", which was also shown for nodes that were offline, draining or missing a toolchain.

## 0.1.7

### Fixes

- Linux container runtime: `> /dev/stderr` works too. 0.1.6 fixed `/dev/stdin` and `/dev/stdout` only: kran-init's shell applied a `2>/dev/null` to itself while it changed the mode of stderr, so it changed `/dev/null` instead.

## 0.1.6

### Fixes

- Linux container runtime: `/dev/stdin`, `/dev/stdout` and `/dev/stderr` can be opened by path (`echo x > /dev/stderr`, `bash /dev/stdin`); they failed with "Permission denied", so scripts using them failed only on the Mac.
- A file that changes while it is synced (a log being written) no longer fails the remote start and runs the job locally: kran scans again and sends the difference (at most 3 scans).
- A local job's history whose output was cut because the daemon fell behind now always ends with the truncation mark; when the queue was full at the end, the mark could be left out.
- The disk floor (below which a node takes no remote jobs) is 5% of the disk capped at 20 GiB, still at least 10 GiB: on a 916 GiB disk 5% kept a node out with 42 GiB free.

### Estimates

- `go test -run …` learns apart from whole-package runs once a repo has a few: agents write a new filter each time, so these used the package's full-run duration (half of all local estimates were 2× too long or more).

## 0.1.5

### Disk shortage is reported

- A remote job that fails while a disk it writes to is full (an ENOSPC message in its output, or less than 1 GiB free on its disk when it ends) keeps its exit code but says so: `kran: disk short: … rerun it` on stderr and `"disk_short": true` in the `exit` event and the job record, so a caller can rerun it instead of counting a red test.

## 0.1.4

### Disk space on busy nodes

- A node that always runs a container job never got to trim its caches (they grew to 33 GiB of a 20 GiB budget on a Mac) while kran deleted the slots of the busiest repository every few minutes instead, so its next job synced the whole workspace again. When the trim is 15 minutes overdue and the Docker disk keeps less than its reserve free, new container jobs now pause (they queue or go elsewhere) until the running ones end and the trim ran, at most 15 minutes.
- Slots used within the last 30 minutes are kept while the disk is above its floor.

### Logs

- Placing a job that waited at least 30 seconds logs why it waited.

## 0.1.3

### Linux container runtime

- The runner image has `busybox` (the binary only; its applets do not replace the GNU tools), for tests that run a script under busybox's shell and tools.

### Fixes

- A local job that ended while its daemon restarted was often recorded as `lost` although `kran run` exited with the command's code: a CLI that reattached, reported the exit and quit before the restored daemon checked for it was not counted as back. The daemon now counts it, and `kran run` waits for the daemon to record a local exit (up to 3 s) and reports it again after reconnecting when the connection dies first.

## 0.1.2

### Linux container runtime

- `docker inspect`, `docker ps` and `docker volume inspect` from a job show the paths the job used for bind mounts (its workspace, `/tmp`, home), not where they live on the Docker host, so tests that check what a container has mounted work.
- The runner image has GNU awk as `awk`, plus GNU parallel, uuidgen, hostname, tput and cpio.
- kran keeps free space on the disks it fills: `accept.disk_reserve` (default max(25 GiB, 20%), at most 50 GiB). Below it, kran trims its container caches and then removes idle slots, least recently used first (never one in use), on this machine's disk and on the Docker disk of a Mac. `kran doctor` shows the reserve.
- After an upgrade the old runner image is removed even when the old version's sync helper or a stopped container still held it; while a job of the old version runs, kran retries every 5 minutes.

### Fixes

- The service tests no longer read the real `/Library/LaunchDaemons` on a Mac where kran runs as a system daemon.

## 0.1.1

### Linux container runtime

- A job's `/tmp` (and `TMPDIR`) is a volume of its own on the Docker host's disk, so files and directories under `mktemp -d` can be bind-mounted into nested containers (`docker run -v "$tmp/ssl:/etc/nginx/sslcerts:ro"`, `-v "$tmp/file:/etc/x.conf"`). It is removed with the job; the reaper removes any a crash left behind.
- The runner image has a real `/usr/bin/python3` (with venv) for scripts that use `env -i`, a narrowed `PATH` or `python3 -I -S`; on the job's `PATH` the origin's or the repo's python still comes first.
- `docker` and `docker-compose` are also in `/usr/bin`, for scripts with a fixed `PATH`; the compose and buildx plugins work from there too.
- Container jobs are refused with reason `disk` while the Docker disk is below the node's floor, and kran trims its caches at once.

### Fixes

- Canceling a job while it syncs over a stalled link ends it at once instead of when the link is declared dead (up to 2 minutes on a loaded machine): peer calls, the manifest exchange and uploads no longer wait for writes stuck on the connection.

- A job sized by an estimate may use at least 8 GiB before kran stops it (the cap only kills, it reserves nothing), so the first `go test` of a large package no longer hits a cap sized from its smaller siblings. An explicit `--mem` keeps its exact cap.
- On macOS, where kran enforces a memory cap by measuring, a capped job is measured every 200 ms instead of every second.

- A remote job's first output byte can no longer overtake its "running" notice, which the origin uses to decide between falling back and exit 125.
- The test suites pass on macOS (path symlinks, process lookup, a root-only test path) and tolerate a heavily loaded CI runner.

## 0.1.0 - first release

kran moves heavy dev jobs to whichever of your machines has room, and never makes a job worse than running it locally.

### Run

- `kran run -- <command>` and `kran run --sh '<shell string>'` place a job on the machine with the earliest expected finish, sync only changed files, stream output back and return the command's exit code. Colors and progress bars survive (a pty is used when you have a terminal).
- Falls back to running on this machine when kran fails before the command starts. After the command started, an infrastructure failure ends with exit 125 and a message; nothing is re-run behind your back.
- Placement considers online state, same OS (a Mac offers a Linux container through Docker), GPU, toolchains, disk, and free CPU and memory after each owner's reserve. Memory is never overcommitted. Estimates learn from earlier runs. Short jobs stay local.
- Queue with fair sharing between owners (you, Claude, Codex, CI); a waiting job says why on one stderr line after two seconds.
- Flags: `--local`, `--remote`, `--node`, `--gpu`, `--cpus`, `--mem`, `--any-os`, `--stdin`, `--quiet`, `--json-events`, `--priority`, `--label`, `--no-fallback`, `--env`, `--sh`.
- Exit codes: the command's own; 125 kran failed after start; 126/127 not executable / not found; 128+n signal; 2 usage error.
- Per-repository hints in `.kran.toml` (rules, sync include/exclude, environment, setup command). Secrets, `.env` files and host-specific variables are never sent.
- Jobs on a remote machine run under a supervisor with a lease: a lost network or crashed daemon leaves no orphan processes, and the origin reattaches after a daemon restart.

### Machines

- `kran link <host>` links a machine over plain SSH (your config, agent and jump hosts), installs kran there, creates a dedicated key restricted to one forced command, pins the host key and checks both directions. `kran unlink` removes exactly what link added, on both sides.
- `kran drain` / `kran resume`, `kran upgrade` (this machine and every linked one), `kran doctor [--fix]`.
- Linux (systemd user unit) and macOS (launchd agent, or `kran service install --system` for a Mac without a GUI login; the daemon also starts on demand when a job or a linked machine connects).

### See

- `kran status` (also `--json`), `kran jobs` (`--why` shows the scheduler's reason, `--json`), `kran logs [-f]`, `kran cancel`, `kran top` (terminal view), `kran ui` (web dashboard on `127.0.0.1:7270`).

### Coding agents

- `kran agents install` adds a short Claude Code skill, a managed block in `~/.claude/CLAUDE.md` and `~/.codex/AGENTS.md`, and a Claude Code `PreToolUse` hook that wraps long tests, checks, lints and builds as `kran run --sh`. Servers, watchers, installs, quick commands and anything that writes a file you want locally are left alone; the hook stays silent when no daemon is running. `kran agents uninstall` removes exactly what was added.

### Install

- `install.sh` (anonymous download; `gh` or `GITHUB_TOKEN` are only a fallback when GitHub rate limits you) verifies checksums, installs to `~/.local/bin` and runs `kran setup`; it asks setup's questions on your terminal even when piped into `sh` (`--yes` to accept the defaults).
- Release binaries for linux and darwin on arm64 and amd64; `make install` also fills the binary cache that `kran link` uses to install kran on a machine of another OS.

### Speed and placement

- Syncing an unchanged workspace takes a fraction of a second, also for monorepos with tens of thousands of files: after the first sync only a manifest delta travels, the target scans its copy once, and a Mac's Docker volume is updated with a single helper call.
- Placement counts memory, I/O and CPU pressure and a full swap, not only free CPU: an overloaded machine sends work elsewhere instead of slowing it down.
- Estimates learn per repository and kind of command (go test, vitest, tsc, …) from measured duration, CPU use and peak memory, so a new command in a known repository is sized from its siblings instead of a fixed default. Explicit `--cpus`/`--mem` keep the learned duration.
- `kran jobs --why` and the dashboard keep why a job ran where it ran after it finished.

### Linux containers (on a Mac, or opted in)

- A job sees the origin's user name, home, time zone and locale, and the same toolchain versions as the origin (go, node, pnpm, yarn, python, bun, deno, rust, uv), installed on first use. Pins nearest the job's directory win (`.nvmrc`, `.node-version`, `package.json` `packageManager`/`engines`, `.python-version`, `.tool-versions`, `mise.toml`, `go.mod`).
- `/dev/shm` grows with the job's memory, the open-files limit is 65536, and git trusts the workspace copy.
- Docker from a job works with bind mounts: `docker run -v "$PWD":/src`, relative bind mounts in compose files and BuildKit builds see the job's workspace (and home) instead of an empty directory. The job's Docker socket is a small proxy that maps those paths to where the slot lives on the Docker host; concurrent jobs and repos keep their own mapping.
- The shared caches of container jobs (Go, pnpm, npm, uv, pip, cargo, mise installs, the persistent home's caches) are trimmed hourly to a budget (`runtime.container.cache_budget`, default min(20 GiB, a quarter of the Docker disk)), least recently used first and harder when the Docker disk runs low; never while a job uses them. `kran doctor` shows their size. Dangling runner images and stopped kran containers are removed too.
- The runner image has the everyday tools scripts expect: envsubst, jq, ripgrep, shellcheck, lsof, strace, sfdisk/fdisk, file, zip, zstd, rsync, netcat, dig, ip/ss, sqlite3, bc, patch, xxd and more, plus `docker buildx`.

### Safety

- A remote job runs exactly once across daemon restarts and lost answers: kran runs a command locally only when the target confirmed it never started.
- `kran service restart` waits only while a job is starting; queued and running jobs carry over.
- Jobs are capped in processes as well as memory (systemd `TasksMax`), and never swap beyond their cap. A test binary is never started as kran, and the test suites run in a capped scope.
- The coding-agent hook keeps a leading `cd DIR &&` outside the wrap, so kran syncs the directory the command runs in.

### Robustness

- Links between machines survive an overloaded peer: any data counts as a sign of life, a calm peer may stay silent for 45 s and a heavily loaded one up to 2 minutes; a dead link is still noticed. Sync and setup in flight are no longer thrown away when a machine is starved.
- The daemon runs with priority over the jobs it manages (systemd: CPU/IO weight, best-effort I/O, memory protection; launchd: no low-priority I/O). `kran upgrade` and `kran doctor --fix` rewrite older service definitions.
- Under load the metrics probes fork `nvidia-smi` and `docker` less often and back off after failures; one failed probe no longer makes the container runtime disappear.
- Reconnects back off up to 20 s and start over when the peer connects or the network changes; the log says what changed instead of repeating itself.
- One daemon per machine: a second one started by launchd or systemd waits instead of restarting every few seconds. The daemon log is written once (`daemon.log`); `daemon.out.log` keeps only crash output.
