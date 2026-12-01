# Configuration

Everything is optional. kran works with no files at all.

## `~/.config/kran/config.toml` (this machine)

```toml
name = "server"               # node name; default: short hostname, lowercased
[accept]                      # what this machine offers to others
enabled = true
reserve_cpus = 2              # never scheduled: your own headroom (kran reserve <machine> sets it from anywhere)
reserve_mem = "8GiB"
io_pressure_max = 50          # take no new job while I/O pressure (%) stays above this for io_pressure_window; running jobs are never touched; 0 = off
io_pressure_window = "60s"    # how long it must stay above (a short spike admits)
max_jobs = 0                  # 0 = limited only by resources; kran doctor says when a limit is below what the machine would take
measured_booking = true       # false: book a job's --cpus/--mem flag here, not what kran measured for it (kran run --firm does that per job)
slots_per_repo = 0            # jobs of one repository that may run here at once; 0 = one per two CPUs, at least 4
lend = ["cpus"]               # lent to other jobs what running jobs book and do not use: [] nothing, ["cpus"], ["cpus", "mem"]
real_use_booking = true       # memory booked by real use after a 2-minute warm-up (every job, --firm and gate jobs too), the rest lent; false: memory as lend says
cpu_asks = 3.0                # CPUs jobs here may ask for together, × the CPUs kran may use
cpu_lend_after = "45s"        # a job's CPU booking follows its use once it has been measured this long (10s to 10m). An older kran refuses this key
cpu_lend_window = "90s"       # ... by the most CPUs it used within this window (30s to 30m). An older kran refuses this key
mem_asks = 1.25               # memory jobs here may ask for together, × kran's memory (with "mem")
nice = 10                     # remote jobs run niced
cpu_cap = "ask"               # "ask" (this version's default): each job capped at its ask, as before; "pool": a container job may use every CPU kran may use here (its CPUs less reserve_cpus), shared by weights in proportion to the asks; "share": the pool, with each job's cpu.max its share of the pool by ask beside the container jobs running here (alone: the whole pool), rewritten as jobs start and end, so a job whose threads sleep and wake keeps its share against busy neighbours. Read at daemon start (kran service restart); an older kran refuses this key, so remove it before downgrading
cpu_share_lend = true         # with "share": a job whose use stays well below its share for 15 s of running lends the part above its ask to the others; it gets it back within about 2 s of pressing on its lowered ceiling, and never goes below its ask. An older kran refuses this key
cpu_pool = 0                  # CPUs kran may use here: the CPU reserve in force is at least the machine's CPUs less this (the pool's cpuset, the share's ceilings and the bookings follow); 0 = the machine's CPUs less its reserve. On a Mac: the performance cores the host's own work leaves free. An older kran refuses this key
start_drained = false         # true: join drained, take no job until `kran resume`
pause_from = []               # who may pause, resume or set the reserve of this machine; [] = every linked machine (guards against mistakes, not against a program that holds a link key)
pinned_only = false           # true: take only jobs that name this machine (kran run -n <it>)
refuse = []                   # e.g. ["class=ci"]: never take a job with that label
take = []                     # when set, take only jobs that match one of these
env_allow = []                # when set, other machines' jobs get only these forwarded variables, e.g. ["GOFLAGS", "LK_*"] (kran's own always)
[accept.hold]                 # optional: keep room for one class of jobs
cpus = 12                     # e.g.: every other job leaves 12 CPUs ...
mem = "10GiB"                 # ... and 10 GiB free
for = ["class=ci"]            # the class (same terms as refuse/take)
lend_to_restartable = false   # lend the held room to restartable jobs while the class is away
lend_max_run = "10m"          # ... only to jobs estimated to end within this
lend_after_quiet = "3m"       # ... only this long after the class's last job here
prefer_elsewhere = false      # true: while a job of the class runs here, other jobs go to another machine where they fit as well (here only when they fit nowhere else)
[submit]
prefer = "auto"               # auto | local | remote
rerun_evicted = false         # true, with a repository's opt-in in its .kran.toml: start a job again by itself when kran's memory lending ended it (only such jobs run on lent memory)
[ui]
listen = "127.0.0.1:7270"     # "" disables; "tailscale" binds the tailscale address
[runtime.native]
enabled = "auto"              # auto | true | false: "false" runs other machines' jobs here only in the Linux container, never with your own toolchains, keyring and volume (your own jobs are not affected; kran doctor advises it on a Mac whose volume ignores case)
[runtime]
job_spool_budget = ""         # "" = 5GiB: finished jobs' dirs beyond it lose their output spool, then the dir, oldest first ("0" = no bound)
blob_cap = ""                 # "" = 20GiB (8GiB on a Mac), at most a tenth of the disk
origin_spool_budget = ""      # "" = 10GiB: the output kept of final jobs submitted here, oldest first beyond it; never a job's younger than a day ("0" = no bound)
[runtime.container]
enabled = "auto"              # auto | true | false
fresh_home_for = []           # e.g. ["class=ci"]: these jobs get an empty home of their own (below)
fsync = "on"                  # "off": container jobs' fsync on their own files returns 0 and is not done (below)
cache_trim_margin = ""        # "" = max(5GiB, 5% of the Docker disk): below disk_reserve + this free, kran trims while jobs run (below)
```

`[runtime] job_spool_budget` and `blob_cap` bound what kran keeps of other machines' jobs on this disk. Finished jobs keep their dir for 7 days, and within that the dirs of finished jobs may hold `job_spool_budget` (default 5 GiB per machine): above it the output spool of the oldest finished jobs is removed first (their spec and status stay, so `kran jobs` still lists them; their output reads empty), then whole dirs, oldest first. A running job, or one that ended less than an hour ago, is never touched. `blob_cap` caps the cache of synced files (least recently used go first): by default 20 GiB or a tenth of the disk, and 8 GiB at most on a Mac, where the Linux VM's disk file shares the volume. `kran trim [--node N] [--dry-run]` runs the same pass right now, together with the machine's idle workspaces, here or on a linked machine; it asks that machine over the link and follows `pause_from`. An older kran refuses both keys: write them after the upgrade.

`slots_per_repo` is how many workspace copies (slots) of one repository the machine keeps for jobs of other machines, and so how many such jobs run there at once. The default follows the machine: one per two CPUs, at least 4. Beyond 4, a new slot is made only while the disk keeps `disk_reserve` free after it; slots beyond 4 that nobody used for a day are deleted. A machine whose slots of a repository are all in use is not chosen for another job of it: the job waits elsewhere or in the queue and says so. The disk bound counts a slot as large as the repository's files; what setup installs (`node_modules`, `.venv`) and build caches kept in a slot come on top, so on a machine with little room beside its reserve set `slots_per_repo` lower (about 4 + room / the size of one warm slot). An older kran refuses the key: write it after the upgrade.

`start_drained = true` suits a machine that is not always free (a laptop): it joins drained and takes no job until someone types `kran resume <it>` on any linked machine (or uses the dashboard). From then on the last drain or resume holds across restarts. An older kran does not know the key and refuses the file, so write it only once the machine runs this version.

`pinned_only`, `refuse` and `take` say which jobs of other machines this one takes (its own jobs are never judged). A term is `key` or `key=value` (a label: `kran run --label key=value`) or `owner:<kind|id>` (`owner:ci`, or the owner ID that `KRAN_OWNER` sets). Every scheduler skips a machine whose rule refuses a job, and the machine itself refuses it too, so an older kran elsewhere cannot place it there either. A job pinned to a machine that refuses it fails at once and says why. For example, a laptop that should take every job except those its callers label `class=ci` (say, jobs that must not be cut short when the lid closes): `refuse = ["class=ci"]`, and everything else still goes there automatically. Like `start_drained`, these keys are refused by an older kran: write them after the upgrade.

`reserve_cpus` and `reserve_mem` are the default of what the machine keeps free from kran's jobs. `kran reserve <machine> --cpus N --mem SIZE`, typed on any linked machine (or the dashboard, beside Drain), changes it for every machine until `kran reserve <machine> --clear` returns to these values; it is kept in the machine's state and survives restarts. Running jobs keep running: on Linux, kran.slice's limit never falls below what the jobs in it use when the reserve rises, and follows down as they end; new jobs meet the new reserve at once. One exception: a small job that may run only on this machine (`--local` or origin-only, at most 2 GiB and 2 CPUs) may start under the reserve while at least half of it stays available after the job; on the memory reserve it runs in a scope of its own beside kran.slice, capped at that line and at 4 GiB, first in the kill order (SPEC §6.3). A reserve as large as the machine is refused. `pause_from` names who may do that, as for a drain.

`io_pressure_max` guards a machine whose disk is the bottleneck, which CPU and memory bookings do not see: on 2026-11-23 mariuspc (WSL2, ext4 on a vhdx) was booked with 9 jobs (17.4 CPUs, 47 GiB) at 61-86 % I/O pressure and 7 % CPU, and jobs failed on timeouts of their own (vitest "Timeout waiting for worker to respond", a workspace sync's `slot.commit`). The machine measures its own pressure (PSI "some", 10 s average); once every reading of `io_pressure_window` was above the limit it takes no new job, and jobs elsewhere wait or go to another machine ("mariuspc: I/O pressure 72% above its 50% limit for 60 s"). Jobs already running are never touched, and it takes jobs again after a whole window of readings at least 10 points under the limit. Its own jobs and its `[accept.hold]` class are never refused by it. Machines without PSI (macOS) never close. The daemon reads these keys when it starts; an older kran machine has no limit. `lend` says what this machine lends to other jobs of what its running jobs booked and do not use. CPUs are lent by default: after `cpu_lend_after` (45 s) of measurements a job's CPU booking shrinks to half again the most it used within `cpu_lend_window` (the last 90 s), at least one CPU more than that, and grows back at the next reading; a `--firm` job and one of the hold class keep their CPU ask. A job that wakes into CPUs given away meanwhile shares the cores with the others: the machine runs above its cores for a while, which slows its jobs and ends none (kran never ends, pauses or throttles a job for CPUs). `kran status` and the dashboard then say `oversubscribed: jobs asked for 30, use 4.2 of 22 cores`. The CPUs jobs ask for here together stay at most `cpu_asks` (3) × the CPUs kran may use, so a machine whose jobs all wake at once runs at most that loaded. The two durations are this machine's: it tells every other machine, and their schedulers book their jobs here by them (a machine older than them books by two and five minutes, and so does everyone there). You need not set them; to go back to the old figures on one machine set `cpu_lend_after = "2m"` and `cpu_lend_window = "5m"` (after it runs a kran that knows them) and `kran service restart` there. Memory is booked by real use and lent on every machine by default (`real_use_booking = true`, whatever `lend` says of memory): for two minutes after its first reading a job is booked at what kran learned it needs, or at its ask; then at the most it used in the last five minutes plus the most it grew within 30 s since, never more than its ask, and never less than what it uses now. "Used" leaves page cache out. A `--firm` job (or a rule's `firm = true`) and one of this machine's hold class are booked the same way; they keep their CPU ask, never run on lent memory, and are the last of kran's jobs the kernel ends. The memory jobs ask for together stays at most `mem_asks` × kran's memory: that is the most that sits on lent memory at once. Only a job that may be started again runs on lent memory (see `rerun_evicted` below); every other job waits until its ask fits beside the others' asks and the live memory with every job at its ask, as if nothing were lent. On a machine with `[accept.hold]` no job runs on lent memory (its jobs still lend), and never a native job on a Mac. A job on lent memory is the first the kernel ends when the machine runs short; kran then starts it again by itself, never on lent memory again, at most twice, and its `kran run` says so in one line. Nothing is lent while the machine (or, for a job in its Linux VM, the VM) is short of memory, or by a native job on a Mac. In the kernel's kill order a job on lent memory goes first, then kran's other jobs, then a job that may lend memory, then a `--firm` job or one of the hold class, then the owner's own processes; native kran jobs get their score just after they start. When the machine (or its VM) falls below what its kernel keeps for itself, kran ends its youngest low-priority job that may be started again before the kernel has to. `kran status` counts per machine the jobs kran ended there for memory today. The daemon reads these keys when it starts (`kran service restart` after a change). To stop booking memory by real use on one machine: `real_use_booking = false` under `[accept]` in its config.toml (and `lend` without `"mem"`), then `kran service restart` there; running jobs keep running, and from then on every job's memory counts at its ask.

`rerun_evicted` (under `[submit]`) is this machine's outer bound for the jobs it submits; it covers no command by itself. A job is started again when kran's own memory lending ended it, and is placed on lent memory at all, only if this key is `true` AND its repository's `.kran.toml` opts in: `rerun_evicted = true` at the top for every command of the repository, or a `[[rule]]`'s `rerun_evicted` for the commands it matches (a `false` in any rule that matches the command keeps it out, whatever else matches it). So a machine where people also run deploys or publishes through kran never restarts one because of a machine-wide switch. `kran run --rerun-evicted` is the caller's word for one job, `--no-rerun-evicted` forbids it; a job that forwards its input (`-i`) is never started again. The restart is marked in one line on stderr and, between the attempts, on stdout (`--rerun-mark stderr` keeps stdout clean for a program that reads it); the command reads its attempt from `KRAN_ATTEMPT`; files the first attempt wrote in its workspace may still be there. `kran doctor` says what restarts in the repository it runs in. `kran run` reads the key for every job, so a change applies to the next job without a restart. An older kran refuses the key, here and in `.kran.toml`. In config.toml that concerns one machine. In `.kran.toml` it concerns **every kran that reads that repository's file**: every clone and branch that contains the commit, other people's machines, CI runners, VMs and images with a kran of their own. There an older kran stops every `kran run` with `<repo>/.kran.toml: unknown setting: rerun_evicted …; see the .kran.toml section of the kran docs (fix .kran.toml or run with --local)`. So write the repository opt-in only after every kran that runs in that repository is this version or newer: `kran version` on each machine and in each image that runs kran there.

`[accept.hold]` lets everyone use a machine while room stays ready for one class of jobs that must start at once (say, a build machine that serves CI jobs as they come and anything else in between): a job of the class may use the whole machine, any other job (the machine's own too) only while the held room stays free after it. Running jobs are never stopped for it. The held room is exact (kran's CPU overcommit never applies to it), and the class's own running jobs count against it: the hold and the class together keep the larger of the two from other jobs, not their sum. Size the hold for what the class needs at once. `kran status` shows the hold and what is free for other jobs. Like the other new keys, write it after the upgrade.

`[runtime.container] fsync = "off"` makes the container jobs of this machine skip the disk flushes they ask for. Measured on 2026-11-24 on mariuspc (WSL2, a DRAM-less NVMe) with three precheck jobs: 6,378 fsync-family calls in 60 s caused 3,702 disk flushes, 66 % of them from Go test binaries and `lk`. A seccomp filter, installed as the job's own user, answers `fsync`, `fdatasync`, `sync_file_range`, `msync` and `syncfs` on the job's own files (workspace, `/tmp`) with 0 without doing them, and `sync` with 0; files that outlive the job (`/kran/cache`, `/kran/tools`, a shared home) still sync for real, and pipes and sockets keep their errors. The job's output says once at its start that fsync is off here, so a test that depends on durability (a database crash test) can be read as such; `kran status` shows "fsync off" on the node's line and `kran doctor` lists it. After a crash or reboot of the machine, the workspace slots a job with fsync off used are deleted and synced again (a file torn by the crash never survives; a clean reboot clears them too). Needs Linux 5.5 or newer in the container's kernel (the Docker VM on a Mac); without it the jobs sync as before and say why. The daemon reads it when it starts; an older kran refuses the key.

`[runtime.container] cache_trim_margin` is how far above `accept.disk_reserve` kran keeps the Docker disk while container jobs run without a gap. Below reserve plus margin it trims every 10 minutes beside the running jobs: Go build cache entries that no process now running can still hold (it reads the processes of every container that mounts the cache), and idle workspaces unused for 30 minutes, until reserve plus margin is free. Module versions, package stores, mise installs and other caches wait for a moment with no container job. Without this, a busy node reached its reserve, and new container jobs then waited up to 15 minutes for a full trim (`kran status` says "kran is trimming its caches on the Docker disk").

`[runtime.container] fresh_home_for = ["class=ci"]` gives the container jobs that match one of the terms (a label, a label value, `owner:<kind or id>`, as in `accept.refuse`) an empty home of their own, removed with the job, and a PATH without the shared cache's bin directory. Every other container job shares one lasting home on the machine, so a program, a `mise.toml` or a dotfile one job leaves there is found by the next; for these jobs nothing another job left in a home runs before or as their first line. The build and module caches and the installed toolchains stay shared (a job of the class still uses them later in its own commands); corepack's and Playwright's downloads are kept in the shared cache for such jobs. Native jobs are not affected. The daemon reads it when it starts.

`lend_to_restartable = true` lends the held room while the class is away, and beside a running class job what it leaves: to other machines' jobs that may be started again (`kran run --rerun-evicted` or `[submit] rerun_evicted`, not `--firm`), estimated to end within `lend_max_run`, once no job of the class has run here for `lend_after_quiet`, or beside a running job of the class, of what it leaves less room for one more side, and only when they fit nowhere else. Such a job runs "on loan": it counts inside the held room, first in the kernel's kill order. A job of the class is placed and admitted as if the loans were not there; when it does not fit beside them, this machine ends as many loans as it needs at once (KILL, newest first: they have done the least work), and their machines start them again in front of their queues; a job ended twice for the class waits for room outside any hold from then on. `kran status` shows how much of the held room is lent to how many jobs (or why none), and how many were ended for the class today. Nothing is lent while a connected linked machine runs a kran that does not know loans (its jobs of the class would see the loans as taken room): every machine linked with this one needs this version first, and if an older one connects, the loans end at once. Write the key after that, then `kran service restart` here. To stop: `lend_to_restartable = false` (or delete it), then `kran service restart`; running loans end at the restart's next tick and are started again.

Unknown keys and bad values are reported with file, line and what to change. kran writes only `name` here (during `kran setup --name`); the rest stays yours.

## `~/.config/kran/peers.toml`

Written by `kran link` and `kran unlink`; do not edit by hand. Each `[[peer]]` holds the node name and ID, candidate addresses (the fastest is remembered), user, pinned host key, the remote kran path and the link direction (`both`, `outbound`, `inbound`).

## `.kran.toml` in a repository

```toml
os = "same"                    # same | any ("any" lets Linux jobs run natively on a Mac)
docker = true                  # false: container jobs get no Docker socket (it is root-equivalent with rootful Docker)
[sync]
include = ["vendor-bin/"]      # extra untracked/ignored paths to send
exclude = ["testdata/huge/"]
[env]
forward = ["DATABASE_URL"]     # extra variables to forward (secrets are dropped otherwise)
set = { CI = "1" }
[setup]                        # runs on the target when the key files change
run = "pnpm install --frozen-lockfile"
key = ["pnpm-lock.yaml"]
[[rule]]                       # per-command hints; first match wins; * matches anything
match = "go test*"
cpus = 8
mem = "6GiB"
# firm = true                  # book the cpus flag for the whole run, never borrow, last in the kill order; memory follows real use like every job's
# tmpfs = "512MiB"            # size (or integer bytes, 0 = none) of a container job's own exec tmpfs at $KRAN_TMPFS; default: the lesser of 2 GiB and a quarter of the memory it books; kran run --tmpfs overrides. The setup step has its own; opting in with TMPDIR=$KRAN_TMPFS breaks binds of temp files into nested containers (refused). A kran from before this setting stops on it: write it once every kran that reads the file is newer
# rerun_evicted = true         # matching commands may be started again when kran's memory lending ended one (top-level: every command of the repository); the origin's [submit] rerun_evicted must allow it too
# local = true                 # keep matching commands on this machine
# gpu = true                   # also: os = "any", priority = "low"
```

Flags on `kran run` override rules.

## Environment forwarding

Forwarded: everything except host-specific variables (`PATH`, `HOME`, `USER`, `SHELL`, `PWD`, `TMPDIR`, `XDG_*`, `SSH_*`, `DISPLAY`, `GOPATH`, `GOCACHE`, `NVM_*`, `*_SOCK`, `LD_*`, `DYLD_*`, `KRAN_*` except `KRAN_OWNER`, ...) and secrets (names containing TOKEN, SECRET, PASSWORD, PRIVATE, CREDENTIAL, API_KEY, ACCESS_KEY; names with KEY, KEK, P12, PEM or CERT as a whole word between underscores or at an end, such as `SIGNING_KEY_B64` or `CLIENT_CERT` but not `MONKEY`; git's `GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_<n>`, `GIT_CONFIG_VALUE_<n>`, `GIT_CONFIG_PARAMETERS`; `AWS_*`, `GH_*`, `GITHUB_*`, `ANTHROPIC_*`, `OPENAI_*`; a URL value with a password). When a job runs on another machine, `kran run` names the variables it kept home as secrets in one stderr line, names only (`kran: not forwarded to mac, names that look like secrets: …`; `-q` silences it, `--json-events` gives an `env_dropped` event). kran's own lines on stderr always start with `kran: `, so a script that counts a job's output lines can leave them out. Always forwarded: `TERM`, `COLORTERM`, `NO_COLOR`, `FORCE_COLOR`, `CI`, `LANG`, `LC_*`, `TZ`. Opt in with `env.forward` or `kran run --env NAME`.

A machine can be stricter for the jobs it takes: with `accept.env_allow` set it lets in only the forwarded variables that list names (exact names or prefixes ending in `*`), plus kran's own (`KRAN_*`) and the always-forwarded ones above. It drops every other name before the job starts, logs the names, and `kran run` says on stderr which ones the job runs without there (names only, never values).

## Locations

| What | Linux | macOS |
|---|---|---|
| config | `~/.config/kran` | `~/.config/kran` |
| state (db, logs, slots, blobs) | `~/.local/state/kran` | `~/Library/Application Support/kran` |
| sockets | `$XDG_RUNTIME_DIR/kran` | state dir |
| binary cache | `~/.cache/kran` | `~/Library/Caches/kran` |

`KRAN_CONFIG_DIR`, `KRAN_STATE_DIR`, `KRAN_RUNTIME_DIR` and `KRAN_CACHE_DIR` override them. With any of the first three set, the service gets its own name, so a test setup never touches your real one.
