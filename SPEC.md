# kran — engineering specification

> kran moves heavy dev jobs (tests, builds, type checks, docker builds, GPU runs)
> to whichever of your machines has room, transparently, and never makes a job
> worse than running it locally.

This document is the contract every package is built against. If code and
spec disagree, fix one of them in the same change.

Module: `github.com/hafencity-dev/kran` · Go 1.25 · pure Go (CGO_ENABLED=0) ·
targets linux/darwin × arm64/amd64.

---

## 1. Product principles

1. **Never worse than local.** Any kran failure *before the user's command
   starts* falls back to running the command locally (with the local memory
   guard), as long as kran is certain the command cannot also run
   elsewhere: a job runs exactly once (§6.1 step 8). kran is never on the
   critical path in a way that loses or hangs work.
   The daemon, the UI and the scheduler are optimizations, not dependencies.
2. **Plug and play, KISS.** `curl … | sh` → `kran setup` → `kran link mac`.
   No config files required. No open ports. No new credentials to manage.
   Every default is the right one for 90% of people.
3. **Same result as local.** A job produces the same outcome it would locally:
   same OS (Linux jobs run in a Linux container on a Mac), pinned toolchains,
   same absolute paths where possible, preserved mtimes, same exit code.
4. **Transparent for agents (AX).** Output is passed through byte-for-byte;
   kran speaks only on stderr, one line, prefixed `kran:`. Exit codes are the
   command's own; kran's own failures use documented codes. A Claude Code hook
   can wrap heavy commands automatically, so agents need to know nothing.
5. **Observable.** Every decision has a human-readable reason ("waiting: needs
   6 GiB, mac has 3.1 GiB free"). `kran status`, `kran top`, `kran ui`.
6. **Bulletproof.** Leases, supervisors and reapers guarantee no orphan
   processes, no leaked slots, no stuck queue, after any crash or network cut.
   Chaos tests prove it.

## 2. Glossary

| Term | Meaning |
|---|---|
| node | a machine running `kran daemon` |
| mesh | the set of nodes linked to each other (stored per node in `peers.toml`) |
| origin | the node where `kran run` was invoked (where the code lives) |
| target | the node that executes a job (may equal origin) |
| runtime | how a target executes: `native` (host OS) or `container` (Linux container via the node's Docker) |
| pool | a budget of CPUs and memory jobs are admitted against: every node has its host pool; a runtime with memory of its own (§6.3) has a pool of its own beside it |
| slot | a workspace directory on a target holding a synced copy of a repo |
| owner | who submitted a job (a Claude/Codex session, a human shell, CI) |
| fingerprint | stable key of "the same job" used to learn estimates |

## 3. Architecture

```
 kran run ──unix socket──▶ kran daemon (origin) ──ssh+yamux──▶ kran daemon (target)
   │  (frames)               │ scheduler, store, peers          │ execenv: slots, sync,
   │                         │ local API + UI (127.0.0.1:7270)  │ runtimes, supervisor
   └─ local exec path        └─ metrics                         └─ metrics
```

* One binary `kran`. Long-running role: `kran daemon` (systemd user unit /
  launchd LaunchAgent). Everything else is a short-lived CLI.
* One daemon per node (per set of `KRAN_*_DIR`s): before it restores jobs,
  dials peers or logs, the daemon takes a lock (`daemon.lock` in the
  runtime dir; a daemon already answering on `kran.sock` counts as holding
  it). Started by hand, a second daemon fails at once; under systemd or
  launchd it waits and takes over when the first stops, instead of being
  respawned every few seconds.
* The daemon runs with priority over the jobs it manages: its unit sets
  `CPUWeight=1000`, `IOWeight=1000`, best-effort I/O at level 0 and
  `MemoryLow=256M` (systemd; `Nice` < 0 and a lower `OOMScoreAdjust` need
  privileges a user unit lacks), `ProcessType Interactive` and
  `LowPriorityIO false` (launchd). Units carry a format marker
  (`kran-unit-format: N`); `kran service restart` (and so `kran upgrade`)
  rewrites an older unit keeping its binary path and environment, and
  `kran doctor` reports one (`--fix` rewrites it).
* **CLI ↔ local daemon:** HTTP over unix socket
  `$XDG_RUNTIME_DIR/kran/kran.sock` (fallback `~/.local/state/kran/kran.sock`;
  macOS `~/Library/Application Support/kran/kran.sock`). Same handler also
  served on `127.0.0.1:7270` for the UI (see §9 for auth).
* **daemon ↔ daemon:** one SSH connection per peer (Go `x/crypto/ssh` client),
  authenticated with kran's own key `~/.config/kran/id_ed25519`. On the peer,
  `authorized_keys` pins that key to a forced command:
  `command="<abs path>/kran serve --stdio --peer <name>",restrict ssh-ed25519 … kran@<node>`.
  `--peer` is the name the key was linked as; the bridge passes it to the
  daemon ahead of the yamux bytes and the session is bound to it (the
  peer's own hello cannot claim another linked node's name).
  `kran serve --stdio` connects stdin/stdout to the peer daemon's peer socket
  (`kran-peer.sock`), so all traffic is multiplexed by **yamux** over that one
  stdio stream. The kran key can do nothing except speak kran protocol.
  Host keys are pinned at link time (from the user's `known_hosts`) and stored
  in `peers.toml`.
* Connections are bidirectional when both sides can reach each other; each
  side dials its own outbound connection (no reliance on reverse tunnels).
* **Link liveness** (load-tolerant): every inbound byte counts as a sign
  of life, not only ping replies. A ping goes out every 5 s (it also
  measures the RTT, an EWMA seeded by a warm ping after the handshake). A
  peer silent for 45 s is dead; while it last reported heavy load, or this
  node is overloaded itself (`metrics.Stressed`: load ≥ 1.5 × cores,
  memory PSI ≥ 20 %, I/O PSI ≥ 40 %, CPU PSI ≥ 80 %, swap full; macOS:
  memorystatus ≥ 90), or the link is slow (20 × RTT), up to 2 minutes. A
  keepalive tick that comes late because this process was not scheduled
  counts as one interval at most. Job-level timers stay shorter on
  purpose: heartbeats 2 s < stream silence 40 s < lease 120 s (+ kill and
  reattach grace) > link tolerance; a stalled link costs a running job its lease, but not
  the link itself nor sync and setup in flight (each prestart RPC is
  bounded by its own 2 min timeout). `KRAN_KEEPALIVE=<interval>,<dead
  after>,<max dead after>` overrides the timings.
* **Restarted peer**: every hello carries the daemon's start time. A
  session from a peer whose run started later than the run behind the
  other direction's session closes that older session at once: after a
  reboot that took the network down before the daemon, it would otherwise
  look alive until the keepalive gives up.
* **Direct-LAN priority and live link promotion**: configured peer
  addresses are ranked by locality tier (direct private/point-to-point LAN
  addresses ahead of overlay/VPN such as Tailscale `100.64.0.0/10` /
  `fd7a:115c:a1e0::/48`, public IPs, and hostnames), keeping the last
  remembered winner first within its own tier. While connected on a
  non-direct address to a peer whose existing session hello advertised
  `confirm_promotion` (additive `omitempty`), the dialer probes reachable
  direct-LAN addresses every 2 minutes when idle, validates a candidate
  (`Dial` + `hello`) before swapping `p.out`, and retires the replaced
  session only after a brief quiesce window and once all local borrowers,
  target reservations/jobs, and active non-subscribe server RPCs on that
  session drain to zero (atomically sealing the retiring session against new
  server RPCs before closing, with no hard cutoff). On the receiving peer,
  same-run replacement inbound sessions stay pending until the dialer sends
  its first post-hello stream so a lost or timed-out `hello` reply never
  disturbs the healthy existing session. If a session closes during a local
  workspace scan or mid-admission (transport error without a peer error
  code) while a replacement session is already active, `runRemote` switches
  to or transparently retries `job.admit` once on the replacement session.
  `StreamSilence` closes only the job stream's own backing session, never a
  promoted replacement.
* **Reconnects**: exponential backoff with jitter from 1 s, capped at
  20 s; it starts over when the peer dials in or this machine's
  addresses change. A job waiting for the peer may retry sooner, but never
  more often than every second. The log records changes (first failure,
  a different error, the reconnect with the number of failed attempts)
  and otherwise a summary every 10 minutes ("still unreachable after N
  attempts").
* **Node state changes**: the daemon logs every change of a node's runtime
  availability and of its link as one line, `nodes: <node>: runtime
  <kind>/<os> available true -> false: <reason> (was available for <d>)`,
  `... available false -> true (was unavailable for <d>: <reason>)`, `link
  connected -> not connected, address <a>[: <reason>] (was connected for
  <d>)` and `link not connected -> connected, address <a> (was not
  connected for <d>[: <reason>])`, for linked machines as it reads them and
  for its own runtimes. A state that holds writes nothing however often it
  is read, and a changed reason alone is no change. A first reading is a
  baseline, except a runtime unavailable at the first reading, which says
  so once. A runtime the node stops listing is logged as `no longer
  reported (was available for <d>)` and, when it returns, `reported again`.
  A reason is cut at 300 characters, and a node that is unlinked is
  forgotten. The last change of each kind is in the node's state
  (`runtime_changed`, `link_changed`: `at` and `why`, the line's sentence)
  until the daemon restarts; an older kran has neither field.

### Package layout

| Package | Purpose |
|---|---|
| `cmd/kran` | main |
| `internal/proto` | shared wire + API types (this spec, §7–§8) |
| `internal/paths` | all filesystem locations per OS |
| `internal/version` | build info |
| `internal/transport` | ssh dialer, yamux session, `serve --stdio` bridge, peer listener, in-memory pipe transport for tests |
| `internal/daemon` | daemon process: local API server (unix+tcp), event bus, peer manager, job orchestration (origin + target side), lease heartbeats, reattach |
| `internal/client` | Go client for the local API used by CLI and TUI (state, events, run session, cancel, drain…) |
| `internal/execenv` | target-side execution: slots, manifest apply, blob cache, deps setup, runtimes (native/container), supervisor, pty, process-tree kill, resource caps, reaper |
| `internal/workspace` | origin-side: repo root/ID detection, file scan, manifest with hash cache, toolchain detection, project config `.kran.toml` |
| `internal/scheduler` | queue, fair share, admission, placement scoring, reasons |
| `internal/metrics` | node probe (static info) + live metrics, linux + darwin + docker VM + nvidia |
| `internal/loopback` | how a closed loopback port answers on this machine (§6.14) |
| `internal/estimate` | fingerprints, learned estimates (cpu, mem, duration, per-node speed) |
| `internal/store` | sqlite (modernc.org/sqlite), migrations, job history |
| `internal/ui` + `web/` | embedded web dashboard (Vite + Preact + TS, built to `internal/ui/dist`, committed) |
| `internal/tui` | `kran top` (bubbletea) |
| `internal/cli` | all cobra commands, output style, `run` (spec building, env filter, owner detection, local fallback) |
| `internal/config` | `config.toml`, `peers.toml` load/save (atomic), defaults |
| `internal/link` | `kran link/unlink`: ssh bootstrap, binary push, key exchange, reverse reachability |
| `internal/service` | systemd user unit / launchd agent install, start, stop, status |
| `internal/agents` | `kran agents install`: Claude skill, CLAUDE.md/AGENTS.md block, Claude PreToolUse hook (`kran hook claude`) |
| `internal/doctor` | `kran doctor [--fix]` checks |
| release | goreleaser, `install.sh`, GitHub Actions CI |

Packages talk through the Go interfaces in §10. No package reaches into
another's internals.

## 4. Files and locations (`internal/paths`)

| What | Linux | macOS |
|---|---|
| config dir | `$XDG_CONFIG_HOME/kran` (`~/.config/kran`) | `~/.config/kran` (same, deliberate: one place to look) |
| state dir (db, logs, slots, blobs) | `$XDG_STATE_HOME/kran` (`~/.local/state/kran`) | `~/Library/Application Support/kran` |
| runtime dir (sockets, locks) | `$XDG_RUNTIME_DIR/kran` else state dir | state dir |
| cache dir (binaries for other platforms) | `~/.cache/kran` | `~/Library/Caches/kran` |

Files: `config.toml`, `peers.toml`, `id_ed25519[.pub]`, `kran.db`,
`kran.sock`, `kran-peer.sock`, `daemon.lock`, `daemon.log` (the daemon's
only log, rotated, 10 MB × 3; also mirrored to stderr when that is a
terminal), `daemon.out.log` (stdout/stderr when launchd or the on-demand
start runs the daemon: fatal errors and crash traces only, cut to its
last 64 KiB above 1 MiB; under systemd that goes to the journal),
`jobs/<id>/` (spool, status), `slots/`, `blobs/`, `bin/<os>-<arch>/kran`.

On-demand start: `kran serve --stdio` (the forced command a linked
machine's ssh runs) finds no daemon on the peer socket. Where kran's
service is installed here (the user's, else the system one) it starts that
service through its manager and waits for its socket, so the daemon runs
with the service's settings; if that start fails it says so to the peer
and starts nothing. Only where no service is installed, a per-user launch
agent cannot load (no GUI login on a Mac), or the service manager cannot be
asked, it spawns `kran daemon` itself, as the only way to serve.

## 5. Configuration (all optional)

### `~/.config/kran/config.toml`
```toml
name = "server"               # node name; default: short hostname, lowercased
[accept]                      # what this node offers to others
enabled = true
reserve_cpus = 2              # never scheduled; owner's headroom (`kran reserve` sets it from any linked machine, §6.13)
reserve_mem = "8GiB"
disk_reserve = ""             # free space kran keeps on the disks it fills (caches, idle slots); "" = max(25GiB, 20%), at most 50GiB; never below the disk floor
slots_per_repo = 0            # workspace slots one repository may have here per location; 0 = max(8, CPUs) (§6.7)
lend = ["cpus"]               # what running jobs book and do not use, lent to other jobs: [] nothing, ["cpus"], ["cpus", "mem"] (§6.3)
real_use_booking = true       # book memory by real use after the warm-up and lend the rest, whatever `lend` says of memory; false: memory as `lend` says (§6.3)
cpu_asks = 3.0                # the CPUs jobs here asked for stay at most this × the CPUs kran may use (§6.3)
cpu_lend_after = "25s"        # a job's CPU booking follows its use once measured this long (10s to 10m; §6.3); unknown to older kran
cpu_lend_window = "60s"       # ... by the most CPUs it used within this window (30s to 30m; §6.3); unknown to older kran
mem_asks = 1.5                # the memory jobs here asked for stays at most this × kran's memory (matters with "mem")
max_jobs = 0                  # 0 = unlimited (bounded by resources)
io_pressure_max = 50          # no new job while I/O pressure (PSI some avg10, %) stays above this for the window; 0 = off (§6.3)
io_pressure_window = "60s"    # how long it must stay above
measured_booking = true       # false: book a job's --cpus/--mem flag here, not its measured need (§6.6)
nice = 10                     # remote jobs run niced
cpu_cap = "share"             # "share" (default when unset): elastic CPU pool with per-job ceilings weighted by ask and lending (§6.8); "ask": hard-capped at ask; "pool": uncapped shared pool weighted by ask; read at daemon start, unknown to older kran
cpu_share_lend = true         # with "share": a job using well below its share lends the part above its ask until it needs it (§6.8); unknown to older kran
cpu_pool = 0                  # CPUs kran may use here, as if the CPU reserve were at least the machine's CPUs less this; 0 = CPUs less the reserve (§6.8); unknown to older kran
start_drained = false         # true: join drained until `kran resume` (§6.9)
pause_from = []               # who may drain, resume or set the reserve of this machine; [] = every linked machine (§6.9, §6.13)
pinned_only = false           # true: take only jobs that name this machine (kran run -n <it>) (§6.11)
refuse = []                   # never take a job that matches one of these: "key", "key=value" (labels), "owner:<kind|id>"
take = []                     # when set, take only jobs that match one of these (same terms)
env_allow = []                # when set, other machines' jobs get only these forwarded variables (names or "PREFIX*"), plus kran's own (§6.5)
[accept.hold]                 # room kept back for a class of jobs (§6.12); absent: none
cpus = 0                      # CPUs every other job must leave free
mem = ""                      # memory every other job must leave free, e.g. "10GiB"
for = []                      # the class: the same terms as refuse/take
prefer_elsewhere = false      # true: while a job of the class is booked here, jobs outside it go to another machine where they fit (here only when they fit nowhere else)
# class_at_once = 2           # with lend_to_restartable: 1 = the class runs one job at a time here, so all the held room a running one leaves is lent (a second ends loans); 2 = room for one more is kept from loans (§6.12); setting it pins this machine to this version or newer
[submit]
prefer = "auto"               # auto | local | remote
# scans_at_once = 4           # working trees scanned at once for jobs placed elsewhere (§6.7), read at daemon start; setting it pins this machine to this version or newer (see below), so it stays commented out and kran never writes it
rerun_evicted = false         # outer bound: with the repository's opt-in (.kran.toml rerun_evicted), start a job again when kran's memory lending ended it; only such a job runs on lent memory (§6.1 step 8, §6.3)
[ui]
listen = "127.0.0.1:7270"     # set "" to disable; "tailscale" binds tailscale IP
[runtime.native]
enabled = "auto"              # "false": other machines' jobs never run natively here (only in its Linux container); this machine's own jobs are not affected; the node shows it unavailable to them ("native runs are off on <it>") and refuses a native admission
[runtime]
job_spool_budget = ""         # bytes the dirs of finished jobs may hold (output spools go first, then whole dirs, oldest first; never a running job); "" = 5GiB, "0" = no bound (§6.2)
origin_spool_budget = ""      # bytes the output of final jobs submitted here may hold (oldest first; never a job not final, never one younger than a day); "" = 10GiB, "0" = no bound (the 7 days stay) (§6.2)
blob_cap = ""                 # blob cache cap; "" = 20GiB (8GiB on a Mac, whose VM disk shares the volume), at most 1/10 of the disk (§6.2)
[runtime.container]
enabled = "auto"              # auto = when docker reachable and needed
cache_budget = ""             # container jobs' shared caches; "" = min(20GiB, 1/4 of the Docker disk)
cache_trim_margin = ""        # below disk_reserve + this free on the Docker disk, caches and idle workspaces are trimmed while jobs run; "" = max(5GiB, 5% of the Docker disk) (§6.2)
# build_cache_trim = "on"     # unset = a node whose Docker disk comes within cache_trim_margin of the floor removes the build cache nothing used for a day, once, only where the engine is kran's own (the lima/colima VM whose disk it reads); "on" = also on a host's Docker, Docker Desktop, OrbStack; "off" = never (§6.2)
# others_window = ""          # how far back a container jobs left running is judged by what it held; "" = 10m, 1m to 1h (§6.3)
# others_wakes = 2            # how many of those containers' largest steps back to their peaks stay counted, 0-16 (§6.3)
host_trim_off_until = ""      # RFC 3339: no trim for the host under a Mac's VM disk until then (a measurement window); "" = on; the placement bound holds regardless (§6.2)
```

**`submit.scans_at_once` pins a machine to this version or newer.** Older
builds refuse unknown keys, which no change here can alter: with the key set,
an older daemon does not start and an older `kran run` ignores the whole file,
with a notice. So the key is read only when present (the default is 4), and no
installer, `kran setup` step or `kran doctor` fix line writes or advises it; a
file kran rewrites gains it only if the owner had set it. Remove the line
before going back to an older version.

### `peers.toml` (written by `kran link`, never edited by hand)
```toml
[[peer]]
name = "mac"
id = "…"                      # node ID (random 16-byte hex, generated at setup)
addresses = ["100.64.0.2:22", "192.168.1.20:22"]  # direct LAN addresses tried ahead of overlay/public; last winner remembered and tried first within its tier; overlay links probe reachable direct LAN addresses every 2 min when idle (when peer hello advertises confirm_promotion), validate a direct session before swapping, and retire the old session once its active work finishes
user = "acme"
host_key = "ssh-ed25519 AAAA…"
kran_path = "/Users/dev/.local/bin/kran"
direction = "both"            # both | outbound | inbound
linked_at = 2026-10-22T12:00:00Z
```

### `.kran.toml` in a repo (optional; auto-detection covers the common case)
```toml
os = "same"                   # same | any — "any" lets Linux jobs run natively on macOS
docker = true                 # false: container jobs get no Docker socket (SPEC §9)
[sync]
include = ["vendor-bin/"]      # extra untracked/ignored paths to send
exclude = ["testdata/huge/"]
[env]
forward = ["DATABASE_URL"]    # extra env vars to forward (secrets are dropped otherwise)
set = { CI = "1" }
[setup]                       # runs on the target when the key files change
run = "pnpm install --frozen-lockfile"
key = ["pnpm-lock.yaml"]
[[rule]]                      # per-command hints; first match wins
match = "go test*"
cpus = 8
mem = "6GiB"
# firm = true                 # book the cpus flag for the whole run, never borrow, last in the kill order; memory follows real use like every job's (§6.3)
# rerun_evicted = true        # matching commands may be started again when kran's lending ends one (also top-level, for every command)
```

## 6. Job lifecycle

### 6.1 `kran run [flags] -- <cmd…>` (also `kran run --sh '<shell string>'`)

Flags: `-l/--local`, `-r/--remote`, `-n/--node NAME`, `--gpu`, `--cpus N`,
`--mem SIZE`, `--any-os`, `-i/--stdin` (forward stdin to remote),
`-q/--quiet`, `--json-events` (machine-readable progress on stderr),
`--priority high|normal|low`, `--label k=v`, `--no-fallback`,
`--rerun-evicted` / `--no-rerun-evicted` (override `[submit] rerun_evicted`
for this job, step 8), `--needs NEED` (repeatable; what a machine must offer
to take the job: `loopback-refusal`, §6.3, §6.14; `rootless-engine`, §6.3,
§6.15, which implies `--no-docker` and is a usage error with `--local`).

1. CLI resolves cwd, workspace (git toplevel; else, where no repository is
   claimed, cwd: §6.7), owner (§6.4), env (§6.5), tty info, flags +
   `.kran.toml` rules → `proto.JobSpec`. A repository git cannot read ends
   the run here with 125: nothing is synced and nothing runs.

**What a job runs (`kran run --print-spec [--dir DIR] [flags] -- <cmd…>`).**
Step 1 alone, printed as JSON (`cli.PrintedSpec`, `format` 1) instead of
running anything: no daemon is asked and nothing is placed. It holds the
command, its directory relative to the tree, whether the tree has a
`.kran.toml` and the rule that matched (its place and fields), the job's
requirements (sizes, os policy, prefer, node pin, gpu, firm,
`rerun_evicted`, no-docker, toolchains, needs, kept-here and why), priority,
labels, the setup and where it came from (`.kran.toml` or kran's
detection), the sync includes and excludes, the environment `.kran.toml`
sets (names and values: the tree's own content) and the names forwarded
from the caller's environment or dropped as secrets (names only, never
values), and the notices `kran run` would print. `where` (the tree's root,
repository ID, branch) names the tree and the machine; everything else is
relative to the tree, so two trees are compared by comparing the output
without `where`, run by the same kran with the same flags and environment.
Two parts are this machine's, not the tree's: `requirements` follow this
machine's `config.toml` (`prefer`, `rerun_evicted`) and its local Go
version (a go command's toolchain), so two trees are compared on one
machine; and `priority` is what a run without a terminal gets (a script,
an agent: an interactive `kran run` gets high). The job's owner is not
detected or printed (accept rules', holds' and `fresh_home_for`'s
`owner:` terms judge it). Whether a job runs natively or in a Linux container is decided at placement
by the target (§6.3) from these requirements. A field may be added within a
format; a change of meaning or a removal raises `format`. `--dir` reads
another directory and goes only with `--print-spec`.
2. CLI dials the local daemon. **If the daemon is unreachable** (or answers
   with an incompatible version), the CLI runs the command locally right away
   (`kran: daemon not running — running locally (start it: kran service start)`),
   unless `--remote`/`--no-fallback` → exit 125.
3. CLI opens a run session (`POST /api/v1/run`, upgraded to a framed stream,
   §8.2) and sends `submit`.
4. The scheduler queues the job, then places it. While queued the daemon
   sends `notice` frames with the wait reason (CLI prints at most one line per
   reason change, only when the wait exceeds 2 s, unless `--quiet`).
5. **Local placement:** daemon replies `decision{mode:"local", envelope}`.
   The CLI executes the command itself as a child (on a pty that mirrors
   the terminal, so colors/progress and interactive programs work), inside a transient systemd scope in `kran.slice`
   on Linux (with a memory cap only from an explicit `--mem`, §6.8) or its own process group on macOS,
   reports `started{pid, scope}` and later `exit{code, usage}`, and copies
   the output to the daemon for the history (§8.2). If the CLI
   dies, the socket closes, the daemon kills the scope/process group and
   frees the slot.
6. **Remote placement:** daemon replies `decision{mode:"remote", node,
   runtime}`; the origin daemon then:
   a. scans the workspace (`workspace.Scan`, hash cache) → manifest; the git
      calls that list the tree's files are bound on no progress, not on
      their total time (§6.7, "Listing bounds"; other git calls keep 10 s),
      and from 3 s on the job's waiting line says "scanning the working tree
      (Ns so far)";
      only then is the target asked for room (admission: a reservation it
      lets go after 30 s, `ReservationTTL`, without a step of the job or
      `job.start`), so however long a scan takes it holds nothing there
      (2026-11-27: a scan of over 30 s on a loaded origin outlasted the
      reservation, and a job pinned to its target ended with 125);
   b. asks the target to acquire a slot and diff the manifest → missing blob
      hashes; uploads missing blobs (zstd); target commits the slot
      (writes/deletes files, restores modes + mtimes) — phase `syncing`; a
      file that changed or went since the scan (a log being written, an
      output removed) makes it scan and diff again, at most 3 scans in all.
      What is sent is hashed as it is sent: bytes that do not hash to the
      blob (a file rewritten while it is read) end that attempt as a
      changed file, before the blob's end, never as the target's fault. A
      file a rescan no longer lists is gone only when the next scan agrees
      (absent in two scans in a row): one caught in an unlink-then-create
      replace (an editor's save, `go build -o`) comes back, and a scan
      that dropped files sends nothing, it counts as the tree still
      moving. A job that starts without files gone that way says so on its
      first line: "sent without N files that went while the tree was
      scanned: a, b, c and N more". The origin keeps what the last 8 scans
      of a tree saw, so jobs from one tree scanned one after the other do
      not take each other's blobs within 8 scans (2026-12-02: four jobs
      from one tree, three ended "open blob …: file does not exist"); a
      tree not scanned for a day is forgotten. A tree that still moves at
      the third scan ends this start as the tree's failure, never the
      node's: "the job's working tree kept changing while it was sent to X
      (3 scans; the last: …); nothing ran there and X is fine: run the job
      again once the tree holds still". No node is counted against it or
      advised away from, and it trips no breaker of the tree on that node
      (that breaker benches a tree whose starts fail on one node; a moving
      tree is not about that node, and its other jobs must go there once it
      holds still);
   c. target runs project setup if its key changed — phase `setup`;
   d. target starts the job under a supervisor — phase `running`;
   e. output frames stream target → origin daemon → CLI; stdin/resize/signal
      flow back; origin daemon sends heartbeats every 2 s;
   f. `exit` frame → CLI exits with the same code.
   Any failure in a–c (before `running`) → automatic local fallback (if local
   is eligible), announced on one stderr line. A node that failed to start
   a job sits out for that job only for a backoff (1 min, doubling per
   failure on that node, capped at 5 min); transient capacity refusals
   (`busy`, `max_jobs`, `slots_busy`) are NOT failures: they use a short
   retry cooldown (500 ms doubling up to 2 s), never count toward remote
   attempt limits or node/tree circuit breakers, never mark a local placement
   as `Fallback`, never trigger oversize "runs alone on the largest" onto a
   smaller node while a capable peer sits out its busy cooldown, and clear
   immediately when a newer node state update arrives (fresh metrics, a
   job end, or freed workspace slots). The waiting job is placed again
   on every scheduler tick by the rules of a new job and takes any node with
   room, including that one once its backoff ended. Its wait reason names the
   backoff and when the node is tried again. Failed starts are counted
   against their cause: one the job's own working tree caused (this origin
   could not scan or send the tree; its setup or command failed there before
   the command ran) backs that tree off that node (3 in a row: 30 s, doubling
   at a failure right after, at most 5 min), and the node stays for every
   other tree and origin; only a failure of the node's own (its runtime or
   executor, its slots, the link) counts toward degrading the node for every
   job (the same bounds). A job of the class the node holds room for (§6.12)
   is not held back by its tree's back-off. The first start that works ends
   either back-off. A command that started and exited non-zero is never a
   failed start. `kran status` and the wait reasons name the cause, the tree,
   and the time it is tried again in UTC with how long until then (`trying
   again at 07:54:48Z (in 34s)`). A job that may run nowhere else
   (`--remote`, `--no-fallback`) still fails at once, with one exception:
   a target that answers a step before `job.start` with `no_reservation`
   (it let the reservation go: it expired, or the target restarted; an
   older target says `unknown_job` "holds no reservation for job …" or
   "reservation of job … ended while waiting for a slot") ran nothing of
   it, so the job is placed again like one a busy node turned away, there
   too, never counted as the node's failure, at most 3 times per start. When a job is started
   again on a machine where an earlier attempt of it has ended (its setup
   failed there, say), that machine removes the earlier attempt's record,
   job directory and containers (`<ns>-job-<id>`, `<ns>-job-<id>-setup`),
   by the job's exact ID, and starts it; an attempt that may still run (not
   ended, no status, or a live supervisor) is never replaced, and the start
   fails with `job <id> already exists on <node>`. A supervisor writes the
   status last and lets go of its lock only when its process exits, so a
   start that finds the status beside a held lock waits up to 2 s for it
   before it refuses. After `running` starts, an
   infrastructure failure ends the job with exit 125 and a clear message;
   no automatic re-run (the one exception is kran's own memory lending, step 8).
7. Ctrl-C in the CLI → `signal{INT}` forwarded; a second Ctrl-C within 2 s
   → `signal{KILL}`. Closing the CLI connection = cancel.
8. **Exactly once.** A job runs on its target or here, never both, so a
   fallback after a remote decision needs certainty that the command did
   not and cannot start on the target:
   * Before `job.start` is sent nothing can start there: a failure falls
     back. The origin sends `job.start` only while a `kran run` is attached.
   * After `job.start` was sent (answered or not), only the target can
     tell. On the target, `job.start` atomically validates the reservation,
     prevents concurrent duplicate starts, and installs its in-flight
     `starting` barrier under `targetSide.mu` before any pre-start check or
     `waitVictims` wait, re-checking cancellation (and hold-loan eviction)
     right before `Exec.Start`. The origin sends `job.cancel`; its answer
     `released` (the job never started, and no `job.start` can start it any
     more; a start in flight is waited for) allows the fallback, `started`
     makes the origin follow the job to its exit (`BeforeStart` exits still
     fall back). When the target holds no in-memory reservation, `job.cancel`
     returns `released` ONLY if `Exec.Attach` proves `ErrUnknownJob`
     (`os.ErrNotExist`); unreadable or corrupt `spec.json` or I/O errors fail
     as uncertain (`internal`) and never authorize duplicate execution. A
     `job.start` whose answer was lost is settled this way, and `job.attach`
     waits for a start in flight instead of answering "not started".
     Hold-loan victims whose start is still in flight are awaited by
     `waitVictims`, and a loan evicted before `Exec.Start` returns `busy`
     rather than `unknown_job`.
   * Without an answer (the target unreachable until its lease expired)
     the job ends with 125 ("it may have started there"): the setup may
     have ended and the command started before contact was lost.
   * `kran run` falls back on its own only before any decision. After a
     decision it reattaches when it loses the daemon (a restart or a
     graceful stop), and runs a remote job itself only on the daemon's
     word: a `local` decision or a `FrameError` with `run_locally`. If the
     daemon does not come back it exits 125 (the job may still start there).
     A queued job's `kran run` reattaches too (the restarted daemon keeps
     the job queued for it): the daemon's first frame after a submit is a
     `queued` notice with the job's ID and no message, before any wait
     reason or decision. Both sides wait for each other with one set of
     bounds (`internal/proto/restart.go`): the new daemon keeps a restored
     job, queued or running, for its `kran run` the whole of
     `ClientReconnect` (110 s) after restoring it (a queued job holds
     nothing, a job in setup is covered by the target's lease and its
     hand-over hold, a running one runs anyway), and `kran run` redials a
     lost daemon for `ClientReconnect` = `DaemonStartBound` (90 s, the
     longest a restart may take until the new daemon serves: graceful stop
     5 s, the service manager's respawn, the new start on a loaded
     machine) + `ReattachWait` (20 s). The daemon's window counts from the
     restore and the client's from the drop, so the daemon outwaits the
     client: a client still redialing finds the job. When a wait ends the
     daemon logs whether any run session asked for the job after the
     restore (even one whose request was refused) and after how long, or
     that none did. Only a daemon not
     back after that is gone: then a queued job's `kran run` runs the
     command itself, once (with `--remote`/`--no-fallback` it exits 125),
     and so does one that lost the daemon before its submit was answered.
   * A restarted origin sends no heartbeat to a job still in setup until
     its `kran run` reattached (the supervisor starts the command only
     after a heartbeat newer than the setup); without one it cancels the
     job. A job restored in `syncing` on a remote node is settled with its
     target (as above) before it is placed again.
   * A dropped run session of a placed job whose `kran run` still lives
     gets `CLIDropGrace` to reattach instead of an immediate cancel.
   * A local job's `kran run` sends the command's exit and waits up to 3 s
     for the daemon's `exit` frame back (it records the exit first). If
     the session drops before that, it reconnects and sends it again, so
     a daemon that dies with the frame unread still records the result.
     Its own exit code is the command's either way.
   * **A job kran's own lending ended starts again.** A job on lent memory
     (a borrower, §6.3) that the kernel ended when the jobs that lent it
     grew back did not fail; kran did that. Its exit says `evicted` (the
     supervisor's, or a local job's `kran run`'s: the kernel's OOM killer
     ended a borrower, not at its own cap). Where its caller allows it
     (the origin's `[submit] rerun_evicted = true` as the outer bound AND
     the repository's `.kran.toml` opting in, `rerun_evicted = true` or a
     `[[rule]]`'s `rerun_evicted` for the commands it matches, where a
     `false` in ANY matching rule wins, an earlier general rule's silence
     included; or `kran run
     --rerun-evicted` for one job; `--no-rerun-evicted` forbids it; off by
     default, because a command with side effects must not run twice
     unasked, and a machine-wide switch alone never covers one), the
     origin queues it again in front of every other job, booked firmly at
     its ask (`firm`: it never borrows again and is kept last in the kill
     order, so it cannot be ended twice for this reason; its memory follows
     its real use after its warm-up like every job's, §6.3). Its `kran run` stays attached and
     prints one line, also with `--quiet` (`kran: mac's Linux VM ran short
     of memory other jobs had lent this job, and the kernel ended it there
     (kran's lending, not the command); attempt 2 starts, never on
     borrowed memory`; a `rerun` notice); the restart is marked on stdout too, between
     the attempts (`kran: attempt 1 ended here: …; attempt 2 starts below`;
     `kran run --rerun-mark stderr` keeps a stdout a program reads clean);
     the next attempt's decision follows, its output after the first
     attempt's on the same stream, its command reads `KRAN_ATTEMPT`, and
     kran run's exit is the last attempt's. Files the first attempt wrote
     in its workspace may still be there for the next. On its target an attempt has its own ID
     (`<id>-r2`, `proto.AttemptJobID`), so it never meets the files, scope
     or container of an earlier one there; `Job.attempt`, `evicted` (why
     each earlier attempt ended) and `attempt_output` (the output before
     it, for a reattach inside the attempt) keep this across a restart of
     the origin. At most two restarts (`proto.MaxEvictionRestarts`). A
     job that may not be started again is never placed on lent memory
     (§6.3); one that ends evicted anyway (an older node placed it so) or
     after its last restart ends with exit 125 and the reason `kran ended
     the job, not the command: … ran short of memory other jobs had lent
     it`, never as a failed command. An evicted attempt teaches the
     estimator nothing; the attempt that finishes does.

### 6.2 Leases, supervisor, reaper (bulletproofing)

* Every remote job runs under `kran internal supervise` (a detached child of
  the target daemon, own session): it owns the process group (Linux native:
  inside a transient systemd scope `kran-job-<id>.scope` in `kran.slice`;
  container: `docker run --name kran-job-<id> --label kran.job=<id>`), writes
  output to `jobs/<id>/out` (append-only, framed: stream byte + length +
  data), writes `jobs/<id>/status.json` on exit, and watches
  `jobs/<id>/lease` (mtime). Lease not renewed for **120 s**
  (`execenv.LeaseTTL`; a 15 s lease lost two jobs of 93 and 22 minutes to a
  48 s outage of mariuspc's link on 2026-11-23, and its link flapped 13 to
  48 s several more times that day) → SIGTERM the tree, SIGKILL after 5 s,
  status `lost`. Cancels (`job.cancel`, a gone `kran run`) never wait for
  the lease. A node publishes its lease in its node info
  (`lease_ttl_s`); an origin gives a job up no earlier than the longer of
  its own and the target's.
* **Hand-over.** A daemon that stops on purpose (SIGTERM, service restart,
  upgrade) first marks every job whose supervisor outlives it with a
  `handover` file in the job directory; a supervisor that sees the mark
  after the last renewal waits `execenv.HandoverTTL` (10 minutes, on its
  own monotonic clock from when it saw the mark) instead of the lease, and
  any later renewal returns it to the lease. Then it sends each connected
  peer `node.restarting {hold_ms}` (an older peer answers `bad_request`,
  which is ignored). The peer shows the node offline ("restarting") and
  places nothing there, the origin's reattach deadline for jobs there
  becomes at least the announced hold end plus the kill grace, and a
  target holds the leases of the jobs it runs for the stopping origin
  (same mark; late heartbeats of the old streams do not renew) until a new
  stream for the job opens. Supervisors survive a daemon stop on Linux
  (`KillMode=process`, jobs in their own scopes) and macOS
  (`AbandonProcessGroup`); the restarted daemon re-indexes them and the
  origin's `job.attach` renews the lease. A kill -9 or a crash sends no
  hand-over: the lease applies. Jobs started by a kran older than this
  feature have supervisors that do not know the mark.
* **Lost after start.** `--rerun-evicted` (`rerun_evicted`) now also
  covers a job that is lost after it started, and only after the target
  confirms the loss: its exit frame says `lost` (the supervisor stopped it
  for want of a heartbeat, or was gone after a restart), or it answers
  `unknown_job` for that attempt's ID. Then, where the caller allows (no
  stdin), the job starts again on any node it may run on as a new attempt,
  with the same mark in the output and `ended_by` "lost", at most
  `MaxLostRestarts` (2) times; else it ends `infra_error` with the hint
  `kran run --rerun-evicted lets kran do that by itself`. A target that
  never answers before the origin's give-up point (the last frame seen or
  the last attach sent, plus the longer of both leases or the announced
  hold, plus the kill grace) is not a confirmation: the job ends
  `infra_error`, the origin asks the node to stop it, and kran never runs
  it a second time. An announced hold lasts until an attach to the node
  succeeds.
* **Leases of an older origin.** A target takes a job's lease from its
  origin's published `lease_ttl_s` (seconds, from its hello); an origin that
  publishes none is older: its jobs get the former 15 s and ignore
  hand-over marks, since that origin gives up after 15 s and never says it
  is coming back. `node.restarting` holds are clamped to twice
  `HandoverTTL`.
* A job pinned (`--node`), `--remote` or `--no-fallback` whose start fails
  on the transport before its command ran (EOF, reset, session gone) waits
  for the node, at most `HandoverTTL`, and is placed again; a failure that
  is the job's own keeps ending it.
* The target daemon renews the lease whenever it receives an origin
  heartbeat. If the target daemon restarts, supervisors keep running; the new
  daemon re-indexes `jobs/*/` and the origin reattaches (`reattach{job,
  offset}`) within the lease window and output continues from the offset.
* The origin daemon persists active remote jobs; on restart it reattaches.
  Both daemons count the room of jobs that kept running across a restart
  again (`Scheduler.Restore`, unconditional: they run whether or not they
  still fit), so neither node is overbooked until they end.
  The CLI, if its daemon connection drops after the decision, retries the
  connection for `ClientReconnect` (110 s: a restart plus the time a
  restarted daemon waits for it) and resumes via `reattach`; otherwise it
  exits 125 (§6.1 step 8). `kran service restart` (and so `kran upgrade`)
  first asks the daemon to hold new jobs (`POST /api/v1/daemon/hold`, at
  most 15 minutes; released on any failure, and by the restart itself): a
  job submitted meanwhile is not queued but waits with `kran: waiting: a
  restart of kran is pending; this job joins the queue after it (at the
  latest at HH:MM:SS)` and is submitted by the new daemon after its
  `kran run` reattached. The restart then waits, up to 10 minutes, while
  any job of this node is syncing or in setup, or queued by a `kran run`
  older than 0.1.12-6 (its spec carries no `client_reconnect_s`, so it
  would give up during the restart); a job queued by a newer `kran run`
  carries over and does not hold the restart. In ordinary use the wait
  therefore ends without `--force`. A wait that runs out changes nothing
  and exits 1 naming what it waited for. `--force` first prints what it
  puts at risk (`kran: --force restarts now without waiting: …` or `no
  job is at risk`), then restarts at once.
* Node info (the runtimes and their sizes) is probed again every 10
  minutes, every 30 s while a runtime is unavailable, and at once when a
  runtime becomes available again or the reading inside a runtime (below)
  reports another memory total than the info has: a VM resized while kran
  ran is booked at its new size from the next reading, not 10 to 20
  minutes later.
* Probes that fork a helper (`nvidia-smi`, the docker CLI) back off
  exponentially after a failure and run at most every 30 s while the node
  is overloaded (the last reading stands in; the reading inside a runtime,
  below, is the exception). The container runtime counts
  as unavailable only after 3 consecutive failed probes; engine capacity
  comes from the Engine API when the endpoint is a unix socket.
* Measuring inside a runtime: when the container runtime has memory of
  its own (§6.3), the node reads that runtime's own kernel every 5 s:
  `cat /proc/meminfo` in kran's sync helper container (the one that
  writes slots, §6.7; nothing is started for it, and no container listing
  is needed first), giving `MemTotal`, `MemAvailable` and `MemFree`. The
  reading is published as `RuntimeMetrics.inside` with the time it was
  taken, on the node's clock.

  *What the host holds for it.* On macOS, just before that read, the node
  reads what the host holds for kran's OWN VM: the one behind the container
  runtime it talks to, found through that runtime's own files and never by
  a process name alone. The engine's socket leads to its lima instance (lima
  forwards it into `<instance>/sock/`, colima into
  `<colima home>/<profile>/docker.sock` for the instance
  `<colima home>/_lima/colima` or `colima-<profile>`; an instance is a
  directory with `lima.yaml` and `ha.pid`); the instance's `ha.pid` must
  name a running `limactl`; its VM is the qemu its `qemu.pid` names, if
  qemu's arguments name the instance's directory, or else the
  `krunkit` process (libkrun, `colima --vm-type krunkit`) that lima's
  `<instance>/krunkit.pid` names, if it lives and its arguments name the
  instance's directory (`=<instance>/`: its disk, sockets), or, with no pid
  file, the one `krunkit` process whose arguments do (a wrapper that adds
  flags and execs krunkit keeps the process name; if ps cannot read the
  arguments of one of them, nothing is tied on that read and the next read
  tries again), or
  else the one `com.apple.Virtualization.VirtualMachine` process (which holds a
  Virtualization.framework VM's memory) that has the instance's files open
  (`lsof`). The tie is kept while that process lives, at most 5 minutes.
  The node reads it with `footprint -p <pid> -f bytes --swapped`: the TOTAL
  row's Dirty column, every page the process holds, resident or compressed
  or swapped out, each once, as `inside.vm_touched`, and its Swapped
  column, what of it the host compressed or swapped out, as
  `inside.vm_compressed`. (The process's `ps` RSS is no such figure: on
  Virtualization.framework it was read at up to 1.6 times the VM's size.) A
  VM there never gives memory back, so what it touched it holds until it
  restarts; the figure of a krunkit VM may fall again, since libkrun's
  free page reporting can return pages the guest frees. Whether the tied
  process does is read from its arguments when it is tied (krunkit's
  `--free-page-reporting`, a qemu virtio-balloon's
  `free-page-reporting=on`) and sent as `inside.vm_returns_free`, also when
  its figures are refused below; the reading also carries the guest's file
  page cache (`inside.file_cache`, `Active(file)` + `Inactive(file)`) and
  its swap (`inside.swap_total`), for returning a VM's memory (§6.3). A figure that lags behind such a fall errs high, which is
  safe. Read in that order, a page the VM touches between the two reads
  shows as used inside and not yet as held. No figure is sent, and
  `inside.vm_why` says why, when the runtime is not served by a lima or
  colima instance (Docker Desktop, OrbStack and the like: kran cannot tell
  which VM is theirs), when the instance's host agent or VM process cannot
  be found or more than one process has its files open, when a figure of
  the tool does not parse, when its Dirty and its `phys_footprint` differ
  by more than 2 % (at least 64 MiB), when it holds less than the VM uses
  (`mem_total - mem_free`, less 256 MiB) or more than the VM's memory and a
  tenth of it beside, and on every other OS. The log says each kind of
  refusal once. Calibrated on Macs of 16 and 48 GiB by filling freshly started
  VMs in steps and comparing with what each host lost: the figure grew by
  what each step newly touched, as the host's available memory fell, and
  stood still when a job reused the VM's pages.

  *Age.* The reading is combined with the host's figures of the sample
  that carries it, so its age is counted against that sample
  (`RuntimeInside.Good`; the node and the scheduler apply the same test).
  It counts while it is at most 15 s older than the sample (three reading
  intervals, so one failed read does not switch the rule) and at most 5 s
  newer (a sample is stamped when it begins and may take that long), and
  only with the `MemTotal` the engine reports (a helper that sees another
  kernel's or a filtered `/proc` proves nothing about the engine's). The
  read keeps its 5 s interval when the node is overloaded: paced down to
  30 s like the other probes, a reading that counts for 15 s would count
  half the time and the node would switch between two admission rules;
  letting it count for the whole paced period instead would combine a
  reading up to 45 s old with host figures 2 s old. A read that fails
  backs off like any probe (5 s, doubling to 2 minutes), and the last
  reading stands until it is 15 s old.

  Without a reading that counts §6.3's guard applies: the helper is not
  running (no container job synced a workspace into the runtime since the
  engine started, or the runtime keeps its slots on the host), reads fail,
  or the last reading is too old. The daemon logs one line when a reading
  counts (the first, and again after a gap), one when the last reading
  stops counting (with its age and why reads fail), and, while none counts,
  each new reason once.
* Host figures the rule needs (§6.3). `mem_pressure_measured` says the
  host's memory pressure was read (Linux: the PSI file is there; macOS:
  the sysctl answered), so a pressure of 0 means "none", not "unknown". A
  macOS node reports `mem_compressed`: the memory it holds compressed in
  RAM, as what it costs to hold it uncompressed again, (`Pages stored in
  compressor` − `Pages occupied by compressor`) × page size from `vm_stat`,
  which it runs with every sample (2 s) so the figure is as old as the
  available memory beside it. A Linux node reports none: what Linux
  compresses (zswap, zram) shows as used swap.
* Reaper (every 30 s, and at daemon start): kills scopes/containers/process
  groups labelled kran whose job is not active; deletes job dirs older than
  7 days; trims blob cache (LRU, cap default 20 GiB or 10% of disk) and
  slots unused for 3 days (last use = last acquisition or release; a slot
  whose metadata has none, e.g. written by an older kran, counts from the
  latest change of its metadata or directory, never as unused since
  year one); enforces disk floor (refuse new remote jobs below
  5% free, at least 10 GiB and at most 20 GiB (`proto.DiskFloor`), with reason `disk`). Hourly it also removes
  dangling runner images of its namespace (rebuilds of the same tag),
  stopped kran containers that are not a job's (a sync helper or trim left
  by a crash), runner images of other kran versions, and trims the
  container runtime's shared caches (below). Of the other versions' runner
  images it keeps the one this node used most recently (by kran's own
  record in the state dir, `runner-images.json`: when this node's kran
  last built an image, found it for a version about to run, or ran on it;
  the engine's build times do not say that): the version it ran before,
  which is the way back (§6.8); with the running image that is two. Older
  ones are removed by their exact image id, only when no container, running
  or stopped, uses them (kran's own stopped containers and old sync
  helpers are removed first; anything else that holds one keeps it). It
  removes no runner image, and prunes no dangling one, while this
  version's own image is not built: a build may be reusing the layers of
  the image it would remove (a legacy builder then fails at its first step
  that is not a cache hit, `unknown parent image ID`), and the previous
  version's image is the only prepared runtime the node has; it looks
  again after 5 minutes. An old runner image that a
  container still holds is released first: the old version's sync helper
  is removed (the next sync starts one from the current image) and so are
  stopped containers on it; while a job of the old version still runs on
  it, it stays and the reaper tries again every 5 minutes.
* Disk reserve: kran keeps `accept.disk_reserve` free (default max(25 GiB,
  20%) of the disk, at most 50 GiB; a configured or default reserve is never
  below the floor, so idle slots go as soon as a disk reaches its floor) on the disks it
  fills, deleting its own data only: the cache trim's caches (below), then
  idle slots, least recently used first (by last acquisition or release),
  never one in use or acquired for a job about to start, at most 8 per
  pass, each logged. A slot whose deletion fails does not hold the pass:
  it is marked in memory and skipped for 10 minutes (doubling per failure,
  at most 4 hours; logged once per back-off, not every pass) and the pass
  takes the next least recently used idle slot; the 8 still bound the
  attempts. On the Docker disk (the volume layouts: a Mac's VM, rootless
  Docker) idle slots unused for 30 minutes already go below the reserve
  plus the trim margin (`runtime.container.cache_trim_margin`, default
  max(5 GiB, 5% of the disk)), as the live cache pass does (below), so a
  node that runs container jobs without a gap stays above its reserve
  instead of reaching the starved-trim pause. Only an error of the slot's own content (permission denied,
  operation not permitted, directory not empty, busy) marks a slot; an
  error of the runtime or the disk ends the pass and marks nothing.
  Deletion copes with what jobs leave in a slot (the slot is kran's): a
  volume slot is removed as uid 0 (nested containers of a job write files
  as uid 0, which the helper's own uid cannot remove), in two steps. First
  the slot is renamed, atomically, to `/kran/slots/.trash/<repo>-<idx>-<nonce>`
  (a dot-name cannot be a repo id) by a shell step that refuses a symlinked
  repo directory or slot, a repo directory that does not resolve inside the
  volume, and any mount point in or at the slot (a bind mount on the same
  device would let `rm --one-file-system` empty its source); then the slot
  is forgotten, and only then is the trash entry deleted by relative name (both steps refuse a `.trash` that is a symlink, not a directory or on another device than the slot, so `mv` can never copy and delete; the setup key is deleted before the rename)
  (`rm -rf --one-file-system --preserve-root=all`). A restart or timeout
  mid-delete leaves a trash entry, never a half-deleted slot; the first
  reaper pass of a daemon sweeps `.trash`. A slot whose rename step was cut by a
  context or signal is parked and looked at again on the next pass (gone:
  forgotten, still there: handed back); and any failed removal drops
  the slot's setup key. The step runs in the running sync helper, inspected
  first (labels `kran.ns`, `kran.role=sync`, the slots volume at
  `/kran/slots`) and used by id; where none runs, in a throwaway container
  of the current runner image (else the previous one; its `kran.ns` label
  checked) with `--pull=never`, `--cap-drop ALL` plus DAC_OVERRIDE and
  FOWNER, `no-new-privileges`, `--read-only`, 1 CPU, 512 MiB. A slot that a
  container still mounts (running, or a `kran.job` container with a restart
  policy; `-v kran-slots:/x` counts as the whole volume; a failed or
  unreadable look at the containers refuses the removal, it never assumes
  nobody mounts it)  (a volume mount of its subpath or a bind
  mount in it, found by `docker inspect`) is skipped and marked stuck. Each
  removal logs one line naming the full path, uid 0 and the route. Stale
  (TTL) slots obey the same back-off. A permission error from the Docker
  socket is not the slot's. Host slots are removed through
  descriptors, each component opened with O_NOFOLLOW below the one before,
  making unreadable directories usable first; no link is followed. The sync
  apply makes a directory writable before it removes or replaces a file in
  it and puts the mode back when it ends (a manifest directory keeps the
  manifest's mode). (macbook-main, 2026-11-24: one
  slot of 49.5 GB in all held a directory `os.RemoveAll` could not open;
  the pass failed on it every 5 minutes and never reached the others.) Above the floor a slot used within the last 30
  minutes stays: slots are small next to the caches, and on a busy node
  the next job would sync its whole workspace again. This machine's disk (native slots, and container
  slots on Linux) is checked on every reaper pass; the Docker disk of the
  volume layout (macOS) every 5 minutes through the sync helper (`df`),
  and right after a cache trim that left it short. The 3-day TTL applies
  on top. Others' data on the disk (images of other projects, the
  owner's files) is never touched; when only that is left, the log says
  so.
* Entries of another user in a slot: a job container drops to the node's
  uid, but what the job starts through its Docker socket does not
  (`docker run -v "$PWD":/src image` writes as root), so a slot can hold
  entries of uid 0 that the sync, which runs as the node's uid (in the
  sync helper for a volume slot, in the daemon for a host slot), may not
  open or delete. kran cures it where it shows, never by running every job
  as another user and never by a pass after each job: an apply step of a
  slot that held files (not a slot made and still empty: that failure is
  the node's own) that fails with a permission error gives the slot's
  entries not owned by the sync user back to it, as root, once, and runs
  the step again. The root is a `kran internal apply` exec as uid 0 in the
  running sync helper (op `repair`; it refuses to run as another user) for
  a volume slot, and for a host slot on a Linux node with its own Docker a
  throwaway container of the runner image: uid 0, `--cap-drop ALL` plus
  CHOWN, DAC_OVERRIDE and FOWNER, no network, `--read-only`,
  `no-new-privileges`, 1 CPU, 512 MiB, `--pull=never`, and only that one
  slot bind-mounted. The walk is confined to the slot: its path must be
  `<repo>/<n>` (`slotSubpath`; no `..`, no absolute path) and every
  component is opened with O_NOFOLLOW, the slot directory itself last and
  once: everything below is reached from that descriptor, by descriptors
  only, so no symlink is followed and nothing is looked at or changed by
  name. Each entry the walk may change is opened once, `O_PATH|O_NOFOLLOW`
  below its parent's descriptor; its type, owner, device and link count are
  read from that descriptor (`fstat`) and the change goes through the same
  descriptor (`fchownat` with an empty path and `AT_EMPTY_PATH`, which needs
  no capability beyond the CHOWN, DAC_OVERRIDE and FOWNER the repair has, so
  the `/proc/self/fd` form is not used), so what is changed is the inode
  that was looked at: a symlink is given back itself, never its target, and
  a file swapped for a link to an outside file after the look changes
  nothing outside. Every non-directory of another user with more than one
  link (a regular file, a FIFO, a socket, a device node) is left alone,
  since one of its names may be outside the slot, and the reason counts and
  names those (a slot where such an entry is what blocks the step goes out
  of use like any other). A container engine resolves a symlink in a bind
  mount's source on the host, which the walk inside the container cannot
  see, so for a host slot the daemon first opens the slot, from kran's slots
  directory down, without following (a slot or repo directory that is a
  symlink is refused: the slot is out of use) and passes the slot
  directory's device and inode to the walk, which compares them with the
  fstat of the slot directory it opens, once, before the first change, and
  refuses on a mismatch (a swap after the daemon's look). A directory on
  another device than the slot (a mount point) is neither entered nor
  changed, and neither is any mount point the mount table of the walk's own
  namespace (`/proc/self/mountinfo`) lists below the slot (a bind mount from
  the same file system is not another device; where the table cannot be
  read nothing is changed); a directory swapped between its look and its
  opening (device and inode compared) is not entered and is changed through
  the descriptor that was compared; the owner it
  gives back to is never uid 0. Nothing is deleted by it, and the sync
  deletes only what it deleted before. Where kran has no way to get the
  rights (a native node, a Mac's host slot, no runner image, no Docker, a
  rootless Docker, whose root is the node's own user: a walk there would
  give the slot to a subordinate uid the node cannot remove it as), or
  the step still fails after the repair, the slot is out of use
  (`unusable`): never handed out again, not counted against the repo's slot
  cap, deleted by the next reaper pass at once (as root through the helper
  where there is one). A Diff then gives the job another slot of the same
  repo and worktree hint in the same call (the plan's `slot` is the new
  one, which the target keeps for the job); a Commit cannot (its blobs
  were sent for the first slot's plan) and a slot acquire cannot wait for
  one, so both answer `slots_busy`, the code every origin takes for "place
  the job again": no failed start, no breaker count, no exit 125 for a
  pinned job. A permission failure is told by its errno (the helper's answer carries `EACCES` or
  `EPERM` as a code), never by its words, which hold file names a job chose.
  The node's state counts the slots it took out of use (`slots.taken_out`,
  `slots.unusable`), and `kran status` says so. The log line and the answer name the entry (the permission
  error's own words), how many entries were given back (and the first
  ones), or why they could not be, and that the slot is out of use.
  (Seen 2026-12-02: a nested root container left `.l255-proof/out`
  in a slot; every job given it failed "remove ...: permission denied"
  before it started for about two hours, and three in a row marked the
  node degraded.)
* Host under a VM's disk (§6.3): when the volume holding a Mac's Linux
  VM disk file keeps less than `proto.VMHostDiskFloor` (30 GiB) free, each
  reaper pass trims kran's own state, in this order, towards the floor
  plus 5 GiB (`hostTrimMargin`), and stops a step once that is reached:
  (1) in the guest, idle workspace slots of the kran-slots volume (none in
  use, none used in the last 30 minutes, least recently used first, at most
  8 per pass, through the same removal as the reserve's); (2) on the host,
  and only when kran's state dir is on that same volume, the job dirs of
  finished jobs (their output spool `out` with them) older than 1 hour,
  oldest first, beyond the 7-day retention, never one whose supervisor
  lives; (3) blobs not used in the last hour, least recently used first,
  beyond the blob cap. Passes run at most every 5 minutes while the host
  stays short. What the guest frees is reused by the guest before the file
  grows on the host; it goes back to the Mac through the return below. kran
  never opens a shell into the VM (`limactl shell`, `colima ssh`), which has
  frozen these Macs before (ssh mux, TCC prompts on the virtiofs home
  share); it works only through Docker and its own helper containers. It removes no volume (test
  databases' included), no image and no container for this, never prunes
  Docker, and never stops, restarts or resizes the VM.
  `runtime.container.host_trim_off_until` (RFC 3339) keeps the passes off
  until then, for a measurement window on that Mac; the placement bound
  holds regardless. `kran status` and the container runtime's `host_trim`
  (`proto.VMHostTrim`) say when the last pass ran and what each step
  removed and freed, or until when the passes are off. A sync's diff marks
  the blobs its plan relies on as used, so this trim never deletes one
  between the diff and its commit.
* Returning a VM's disk (`vmdiscard.go`): a Mac's VM disk file grows as the
  guest writes and shrinks only when the guest names the blocks it no longer
  uses. Ubuntu's weekly `fstrim` goes by `/etc/fstab`, which a colima data
  disk is not in, so nothing named them: on 2026-12-22 the files held 109 GiB
  for 42 in use on macbook-main (below the floor: no job for 14 hours), 297
  for 95 and 176 for 64 on two others. When the files hold at least 15 GiB
  more than the guest uses, the reaper runs `fstrim` on the file system of
  kran's slots volume (the Docker disk) in a one-shot container of the runner
  image: `--cap-drop ALL` plus `SYS_ADMIN`, which the kernel asks for, no
  network, read-only root, that volume read-only as its only mount. It frees
  blocks no file holds and nothing else. It waits for a moment without a
  container job (at most 12 hours), runs at most every 6 hours, and at once,
  at most every 30 minutes, while the host is below its floor, **before** the
  trim above, which then deletes nothing if that was enough. A run that gave
  back less than 1 GiB (a hypervisor that does not pass it on) is not
  repeated for a day; one that failed is tried again after 10 minutes.
  `runtime.container.host_trim_off_until` keeps it off
  too. The runtime's `host_trim` carries `returned` and `returned_at`.
* Job spool bound and trim by hand: the 7-day retention bounds the time job
  dirs stay, not the bytes (one output spool has been 5.6 GB; a Mac held 19
  GB of them). The reaper therefore also keeps the dirs of finished jobs
  within `runtime.job_spool_budget` (default 5 GiB per node, `"0"` = no
  bound), at most every 5 minutes: over it, the output spool `out` of the
  oldest finished jobs goes first (spec and status stay, so the job is still
  listed; its output reads empty), and only when that is not enough whole
  dirs, oldest first. A job that runs, has no status, has a live supervisor
  or ended less than an hour ago is never touched. Blobs are capped by
  `runtime.blob_cap`, by default 20 GiB or a tenth of the disk, and 8 GiB at
  most on a host of a VM (macOS). `kran trim [--node N] [--dry-run]` runs
  the pass now, on this machine or, over the link (`node.trim`, who may:
  `accept.pause_from`, as a drain), on a linked one: idle workspaces (none in
  use, none used in the last 30 minutes, at most 64 per location), the job
  spool down to its budget, blobs down to 90% of their cap. It reports what
  went and the bytes freed (`proto.TrimResult`); a dry run counts and
  removes nothing (workspaces are counted, not sized). It never removes a
  volume, an image or a container; `kran trim --left-containers` is a
  request of its own that removes only containers jobs left behind (§6.8).
  A peer older than this answers that it does not know the request.
* The origin's own keep (SPEC §6.2): `spool/<job id>` is the full record
  of a job this machine submitted, wherever it ran, which `kran logs` and
  a reattaching CLI read; `job_spool_budget` above bounds only the dirs of
  jobs other machines ran here. Until now only the 7 days bounded the
  spool, and jobs that stream artifacts through their output (a 5.7 GB
  image build, `docker save` at 1.9 GB) made it 30 GiB on gx10
  (2026-11-30). So the daemon keeps the spools of final jobs within
  `runtime.origin_spool_budget` (default 10 GiB, `"0"` = no bound), every
  hour with its janitor and by `kran trim`: over it, the oldest by their
  job's end go first, never one of a job that is not final or that the
  daemon still holds, never one younger than a day by its file or by its
  job's end (so `kran logs` of the last day always works: a last day that
  alone exceeds the budget keeps it over, and the log says so once; `kran
  doctor` warns and says why, by the daemon's own count, which the node's
  state carries as `origin_spool`). The job's row stays (a rerun needs only
  that). The spool is deleted first, then `<id>.gone` records when, best
  effort: on a disk too full for that small file the spool still goes and
  the log counts the missing notes; a second pass that finds the spool
  gone leaves the first's note. `kran logs` then says "the output of job
  <id> was removed by the origin's spool budget on <date>", or, without a
  note, "no output is kept for job <id> any more"; reading a final job's
  spool never creates it again. The 7 days stay the upper age, for the
  tombstones too. The sync hash cache
  (`cache/hashcache/`, one file per synced tree, never pruned before: 3,235
  files and 10.9 GiB on gx10) loses files unused for 7 days: a load moves
  a file's mtime forward when it is a day old, a changed scan rewrites it,
  and a file a scan has registered (from before its load to after its
  save, under the lock the prune deletes under) is never removed; a missing
  file costs that tree one full rehash. `kran trim` names both ("N origin
  spools", "N hash cache files") and a dry run counts what the pass would
  remove.
* Cache trim (container runtime): the volumes `kran-cache` and
  `kran-tools` only grow as jobs use them, so once an hour (when no
  container job of the node runs or starts) the reaper runs `kran internal
  cache-trim`. A node that always runs a container job would never trim:
  when the trim is 15 minutes overdue, the Docker disk keeps less than its
  reserve free and the last trim left entries it may delete (a trim that
  could delete nothing more cannot help, so it is not waited for; that
  judgement lapses after an hour, or as soon as the Docker disk has less
  free than that trim left), the
  container runtime reports itself unavailable (jobs queue or go
  elsewhere, jobs that already hold a slot still start) until the running
  container jobs ended and the trim ran, at most 5 minutes in all
  (`cachePauseMax`),
  waiting and trimming together; then container jobs start again (one that
  starts stops a trim still running; a trim is safe to interrupt) and the
  next pause comes an hour later at the earliest. Any end of the trim
  (done, failed, timed out, stopped) ends the pause.
  A daemon that has not started a full pass since it came up counts its
  start as the time its trim is overdue from (a node that always runs a
  container job never starts one, and counting from "never" meant the pause
  could not come: 2026-12-02, macbook-main, caches of 24.7 GB against a
  budget of 15 GiB and a Docker disk at its floor).
  The pause also holds the caches to their budget when disk headroom is not
  comfortably abundant (skipped while fresh Docker disk free is at least
  twice its reserve). While jobs run only the
  live pass deletes, and it deletes Go's build cache alone, so a node that
  always runs a container job stays over its budget with every other kind
  of cache. When the last pass measured the caches (both volumes, the home
  and installed binaries included) over the budget by a quarter or more,
  not older than two trim periods; what a full pass may delete would bring
  them to 80% of it (`cache_budget`'s target: the report carries
  `deletable`, the sum of the entries of kinds kran knows, from the scan
  before a live pass drops what it may not delete, so a home that alone
  exceeds the target does not stop jobs for nothing); and no full pass was
  started for six hours (the daemon's start counts), the same pause makes
  room for one: new container jobs wait until the running ones end, at most
  5 minutes, and the full pass takes the exclusive lock, which is how it
  knows no entry is in use: every job container holds the shared lock for
  its lifetime. The reason reads `kran is trimming its caches on the Docker
  disk (they hold 23 GiB, over their budget of 15 GiB): since …`, and the
  hold carries `used` and `budget` besides what it carried.
  Neither pause (this one, nor the one for a starved trim above) ever costs
  the land gate: a job of the class the node holds room for (`[accept.hold]`,
  SPEC §6.12) is never refused by a pause. The scheduler reads a runtime that
  is unavailable only for its cache-trim `hold` as available for such a job
  (on the origin and in the node's own admission), and the node's slot
  request for it skips the pause (`AcquireSlot`; the daemon marks the
  request by the job's labels). No pause starts while a job of the class runs
  or waits on the node, whatever the caches or the disk: a cache over its
  budget costs less than a gate run held back. A full pass running when such
  a job arrives is stopped by the job's start (the trim container removed,
  15 s at most, and awaited, 20 s at most, so 35 s at the very most whatever
  the size of the caches; the stopped pass resumes from its plan), not
  waited for. The pause for the budget has no switch of its own.
  A job outside the class that is already placed and syncing when a pause
  begins is refused at its slot request; that refusal is busy, not a
  failure of the node: the target answers `slots_busy` with the pause's
  words (`acquire slot on b: runtime not available: kran is trimming its
  caches …`), the origin puts the job back in the queue (also one that may
  run only there: `--node`, `--remote`, `--no-fallback`), counts no failure
  and no breaker, and places it again when the pause is over. Every origin
  that knows `slots_busy` (the code is older than every version in the mesh)
  does the same with the answer of a node of this version; an origin also
  takes an older node's slot failure that carries the pause's words for busy,
  so a node of this version's pause no longer ends a pinned job of an older
  node's. `kran doctor`
  warns when the caches stand over the budget, and says whether a trim may
  delete what is over (it pauses jobs for it) or the persistent home and
  installed binaries hold it (raise `cache_budget`). The runtime's reason
  says since when, what it waits for and until when at most: `kran is
  trimming its caches on the Docker disk (21 GiB free, it keeps 25 GiB):
  since 14:42 container jobs wait for 2 running container jobs to end, at
  most until 14:57`, or `… the trim runs since 14:50, at most until 14:57`.
  The same state is data beside `available: false` and that reason (which
  stays as it is: callers grep it): `hold` in the container runtime's
  status, `{"reason": "cache-trim", "since": <RFC 3339 UTC>, "until":
  <RFC 3339 UTC, since + 5 min>, "free": <bytes free on the Docker disk as
  last measured, 0 unknown>, "reserve": <bytes kran keeps there, 0
  unknown>, "trimming": <the trim runs>, "waiting": <running container
  jobs it waits for>}` (`proto.RuntimeHold`); no `hold` when it does not
  pause. `until` is kept: past it the runtime reports no hold and admits
  container jobs again, though the reaper clears the pause only at its
  next tick. A caller (the land gate) waits for such a runtime until
  `until` instead of taking it for gone. A pause that a live pass ends
  leaves the full trim overdue, so while the Docker disk keeps falling
  under the reserve a new pause can come about every 10 minutes: each is
  a new hold with its own `since` and `until` (at most 5 minutes after
  its `since`); a hold's `until` never moves.
  The trim runs in a container of the runner image with both volumes, as the
  node user, without network. It measures them (hard links once) and the
  Docker disk; under the budget (`runtime.container.cache_budget`, default
  min(20 GiB, a quarter of the Docker disk)) with the Docker disk keeping
  its reserve (above) free it does nothing. Otherwise it runs the
  tools' own pruning where it is safe (`uv cache prune` with an installed
  uv; Go trims GOCACHE itself after 5 days; `pnpm store prune` is not used:
  node_modules in a slot are copies of the store, so it would see every
  package as unreferenced), then deletes whole entries, least recently used
  first by the newest atime/mtime of their files (directory times are
  ignored: listing a directory updates them), until the caches are at 80%
  of the budget, or, with less than the reserve free, also what the
  reserve lacks.
  Entries used within the last hour stay unless the disk is below the
  floor; when what it may not delete (the home's other files, installed
  binaries) alone exceeds the target, it deletes nothing and says so. Entries are kinds known to be caches: GOCACHE files, Go module versions of GOMODCACHE (each as one unit: the extracted directory
  and every `cache/download/<module>/@v/<version>.{info,mod,zip,ziphash,lock}`
  file, aged by the newest use of any part, renamed out together; a version
  with a part missing fails offline with "module lookup disabled by
  GOPROXY=off", as the 2026-11-23 trim that removed only rarely read `.info`
  files did on mariuspc, which turned every census wall red there), a pnpm store version, npm's
  cache and npx dir, the uv and pip caches as a whole, mise's download
  cache, cargo's registry and git checkouts (never `cargo/bin`), the
  persistent home's `.cache/*` and `.npm/_cacache` (never anything else in
  the home but jobs' scratch, below), and mise installs per tool version (with the version aliases
  pointing at them). Each is renamed into a trash directory first and
  deleted there, so an interrupted trim never leaves half an entry where a
  tool looks. A job killed while mise installs a tool version leaves a half
  install in `kran-tools` and mise's `incomplete` marker in its cache
  (`mise/<tool>/<version>/incomplete`); with the marker the next job
  installs the version again, while an install directory without it is
  taken for whole and every job of that version fails. So the trim removes
  such a half install before the marker's entry, never the marker alone
  (the trim runs only while no job holds the lock, so every marker it sees
  is from a cut install). Every job container holds a shared lock on
  `kran-cache/.kran-lock` for its lifetime (kran-init, through a process
  outside the job's tree); the trim takes it exclusively or skips, so it
  never runs while any job (of any daemon sharing the Docker) uses the
  caches, and a container job that starts stops a running trim first.
  A stopped trim resumes where it stopped: a pass writes its plan, the
  entries it would delete in least-recently-used order (as many as twice
  what the target needs), to `kran-cache/.kran-trim-plan.json` once, and
  how far it got to `.kran-trim-progress.json` every 16 entries (a stop
  kills the trim, so at most 16 are looked at again). The next pass, when
  the plan is younger than 6 hours, deletes on from there without scanning
  the cache volume again (only the small tools volume, for the cut mise
  installs above): an entry that is gone counts as deleted, one a job used
  since the plan was made stays (unless the disk is below the floor), and
  a completed plan is removed. Why (2026-11-27, mariuspc): a pass stopped
  by a job start began again with a scan of the whole cache volume, the
  longest part of it, and the caches grew from 20 to 60 GB of a 150 GB
  disk until the node was degraded below its disk floor. A pass still
  starts only while no job holds the lock.
  While container jobs run, the reaper runs a *live pass* instead, once an
  hour, or every 10 minutes while the Docker disk (as measured within the
  last 10 minutes) keeps less free than the reserve plus the trim margin
  (above), unless the last live pass deleted nothing (`cache-trim --live`): it takes only the lock shared, as the jobs do,
  and is always a live pass, also when nobody holds the lock (a job
  tracked but not yet at its `flock`; another daemon's full trim, holding
  it exclusively, keeps it out), and
  deletes only GOCACHE files (`go-build/xx/<file>`, and a cached
  executable `go-build/xx/<hash>-d` as one unit by its directory's mtime;
  never `go-build/fuzz`) whose newest
  atime/mtime is more than two hours old, and older than the oldest
  running container job's start less an hour (the daemon passes it as
  `--cutoff`: a go command keeps the paths of its hits for its whole run),
  least recently used first, each looked at again just before it goes,
  towards the same target (on a disk under the reserve plus the margin:
  until that much is free, `--aim`), also when the rest of the caches
  alone is over it, and never what a job used within those two hours,
  however short the disk. The cutoff by the oldest job held the whole
  cache back while one job ran for hours (2026-11-30, devmac: a live pass
  freed 9 MiB, the Docker disk fell under the reserve and the gate's walls
  went to a slower machine for an hour), so the daemon first reads the
  processes that may hold a cache path: every process of every running
  container that mounts the cache volume or a directory in it (a sibling
  with a bind into a job's home), through Docker's process list (`ps -eo
  pid,etimes,comm`), except programs that never read a cache entry by a
  path an earlier command handed them (shells, init, sleep, kran's own
  helpers, timeout, env, nice, setsid, flock, nohup, stdbuf, tee; an
  unknown program counts, and so do make and xargs, which carry paths in
  variables or from stdin to later commands). It passes the oldest one's age
  (`--reader-age`, judged on the trim container's clock); then a file
  goes when it is older than that process's start less an hour and the
  5-minute clock margin, with no two-hour floor: an entry a Go command
  used at t shows a mtime of t less an hour at the oldest, so such a file
  was not used since any process now running started, and a process that
  starts later looks entries up afresh (a vanished one is a miss). The
  ages come from the VM's monotonic clock and the file times from its
  wall clock; under a Mac the monotonic clock stops while the Mac sleeps
  and the wall clock jumps on wake, so every age would read too young by
  the sleep. So each counted container's oldest process (its init, which
  starts with it) is held against the container's `Created`, both on the
  Docker host's clock (`/info` SystemTime): a container older than its
  oldest process by more than 60 seconds (a sleep, or a restarted
  container) fails the read. 60 seconds stays well inside the cutoff's
  5-minute margin, so a slip the read lets pass leaves 4 minutes against
  rounding, and is above a container's create-to-start gap (a longer gap
  only fails the read). The daemon stamps the read before
  it starts and adds the wall-clock time since (never the monotonic one,
  which also stops on a sleeping Mac) to the age it passes. A go
  command's compile and link children end with it, a go/packages tool
  (golangci-lint, staticcheck) is a process of its own and counts. The
  assumptions: a shell script that kept a GOCACHE path from `go list
  -export` and reads it itself much later, and a path kept in a file and
  read later by a new process, are not seen. When any part of
  the read fails (the API, a container's list, an unexpected shape, a ps
  without `etimes`, a slipped clock as above), the pass keeps the cutoff by the oldest job's start
  and the two hours. Go marks an entry it uses by moving its mtime forward when that is
  older than an hour (cmd/go's cache, `mtimeInterval`), so such a file has
  not been used by any Go command for an hour whatever the volume's atime
  option, and a Go command takes an entry that vanished for a miss and
  builds again (Go's own trim deletes these files while other Go commands
  run). Nothing else goes while jobs run: a module version, a mise
  install or a package store may be needed later by a running job that
  cannot fetch it, and Go does not mark a module version it reads, so
  those wait for a full pass; the same holds for the uv and pip caches,
  npm's cache, cargo's and the home's `.cache/*` (no use mark kran can
  trust while their tool runs). Idle workspaces go by the slot rule above
  (never one in use). A live pass runs no
  tool's own pruning, is never stopped by a starting job, ends a pause
  only when it leaves the Docker disk at its reserve or above (then there
  is nothing left to wait for; otherwise the pause waits for a full
  pass), keeps its own plan and progress files
  (`.kran-live-trim-plan.json`, `.kran-live-trim-progress.json`; the
  two kinds never read or overwrite each other's), resumes with the same
  two hours and cutoff, and is never futile. A resumed plan's entries are
  checked against what a scan would make of them (inside their root, a
  unit as a whole), and `.tmp-` files a kill left between writing and
  renaming a plan are removed by their exact name once an hour old. Why (2026-11-27, mariuspc): 50 of its 67 GB of
  caches were Go's build cache, and its container jobs never all ended. The
  daemon logs what it reclaimed; `kran doctor` shows the caches' size,
  budget, the Docker disk and the last reclaim (`proto.Runtime.caches`).
  Native jobs use the node user's own caches, which kran never trims.
* Docker disk near the floor (container runtime): when the Docker disk's
  free space (as the cache trim and the slot check last measured it, at most
  two hours old) comes within the margin of the floor, the floor plus
  `runtime.container.cache_trim_margin` (default max(5 GiB, 5% of the disk)),
  the node runs its trim pass by itself once, from the reaper, without a job
  being refused first (the refusal that did this before comes only when a job
  reaches the node, which the scheduler's own reading of the disk prevents):
  the cache trim and the slot check are made due at once, and, as a step of
  its own, Docker's build cache that nothing used for a day is removed (one
  call, `POST /build/prune` with `all` and `until=24h`, the API form of
  `docker builder prune --all --filter until=24h`: BuildKit's records only,
  never an image, a volume or a container; it is one engine-wide prune of
  build cache unused for a day, which is why it runs on kran's own engine
  by default and only there, see below; `until` counts last use, read on one
  engine version; BuildKit does not remove a record an active build holds,
  which is how kran knows it touches none a build uses; the removed entries
  and the bytes BuildKit says
  they held are the answer).   they held are the answer). Once per episode (the disk back above the line
  ends it), at most once an hour across episodes, and again after a day while
  the disk stays near the floor, since a day's more unused cache may have come
  of age; never in a loop. What it freed is in the runtime's status
  (`build_cache_trim`: `at`, `entries`, `freed`, `free_before`, `free_after`,
  `error` when Docker refused, `off`), in `kran status` and in the log.
  `runtime.container.build_cache_trim` unset runs the step only where the
  engine is kran's own: the lima or colima VM whose disk the node reads (the
  instance found by the engine's socket, §6.3; never a name), not a host's
  Docker (rootful or rootless), Docker Desktop or OrbStack, whose build cache
  is also other people's (gx10's is shared with the developer's builds);
  `"on"` runs it on those too, `"off"` never. Where it does not run, the
  runtime's status says so (`build_cache_trim.off`, `shared` when the engine is
  the reason), `kran status` and `kran doctor` name the setting. What it
  removes is a rebuild's worth of layers nothing has used for a day, and a
  node otherwise stays at its floor for as long as that cache stays (2026-12-02, macbook-main: 21.3 GB of build cache, 16.3 GB
  of it unused, with the node's VM at 9.7 GiB free and two jobs waiting). It
  removes no image and no volume that jobs created: those are theirs, kran
  labels only the containers a job creates (`kran.created_by`), so it cannot
  tell an image or volume a job made from another, and says what holds the
  disk instead. While the disk is within the margin the node reads what
  holds it (Docker's `/system/df`, at most every ten minutes: Docker sizes
  every volume to answer) and publishes the largest three, by name and size
  and never by content, in the runtime's status (`disk_holders`: kran's own
  volumes such as `kran-cache` and `kran-slots`, each other volume by name,
  the images together, the build cache together). The reason a job waits for
  disk names them: `its Linux VM's disk almost full (9.7 GiB free; the
  largest holders: Docker images 38.4 GiB (10), kran-cache 24.7 GiB, Docker
  build cache 21.3 GiB)`; an older node publishes none and the reason is as
  it was. `kran doctor` warns when the disk is within the margin of the floor
  (`caches.floor`, `caches.margin`).
* Process-tree kill: Linux = scope stop (cgroup kill); macOS native = kill
  process group, then sweep descendants by ppid walk; container =
  `docker kill`. Also: docker containers started *by the job* with label
  `kran.job` are removed (we export `KRAN_JOB_ID` so tools can label).

### 6.3 Placement policy (`internal/scheduler`)

Eligibility filters, each failing filter gives a reason string:
* node online, not draining (§6.9), accept.enabled, its accept rule
  takes the job (§6.11);
* `--local` → origin only; `--node` → that node only (a name that is
  neither this machine nor in `peers.toml` is a usage error, exit 2; a
  linked node that is offline makes the job wait for it, and the CLI says
  so right away);
* OS: `same` → target runtime OS == origin OS (a darwin node offers
  `container` runtime = linux when Docker is reachable); `any` → any;
* GPU: `--gpu` → node has an NVIDIA GPU (or Apple GPU if origin is darwin);
* needs: `--needs loopback-refusal` → the node's `loopback_refusal.state`
  is not `hangs` (§6.14). A node with no reading (not probed yet, an older
  daemon) is eligible, as before. A skipped node is named in the job's
  reason (`pc: closed 127.0.0.1 ports do not refuse there (--needs
  loopback-refusal)`), also after a reason that waits for room elsewhere
  (there, like other nodes out for a passing reason, at most two are named).
  When every machine the job's flags allow reads `hangs`, the origin's daemon
  first reads them once more, on demand (its own probe; a peer through
  `node.loopback`, §8.3), each bounded by `proto.LoopbackRecheck`, so that
  one bad reading cannot refuse such jobs until the next regular probe. If
  one now reads otherwise the job is submitted again; a machine that cannot
  be asked (offline, an older kran, past the bound) keeps its reading. Only
  then does the job fail with that reason; the origin's daemon does not hand it back to
  `kran run` to run here when its own machine reads `hangs` (exit 125). A
  `kran run` that runs the job here on its own (no daemon, an older one)
  reads this machine first (the §6.14 probe, each connect bounded by 2 s) and
  does not run it where 127.0.0.1 hangs (exit 125, nothing ran). A daemon
  places by a need only when `GET /api/v1/version` lists `needs.<need>`
  (`proto.NeedCapability`); `kran run` sends a job with a need to no other
  daemon (an older one would ignore the field) and runs it here under the
  same rule, or exits 125 with `--remote`/`--no-fallback`. An unknown need
  is a usage error (exit 2);
* needs: `--needs rootless-engine` → the node's `rootless_engine.state` is
  `ok` (§6.15), and the job is placed in its container runtime only. Unlike
  loopback-refusal, a node without a reading does not offer it: an older
  daemon (which ignores `needs` and sends no `rootless_engine`), one whose
  owner did not opt in (`accept-rootless-engine` beside its `config.toml`), one that reads `blocked`
  or `unknown`, and the origin's own machine (a job there runs as the
  caller's process, not in kran's container). Each skipped node is named
  (`mariuspc: a rootless container engine cannot start in a job there:
  procfs: … (--needs rootless-engine)`). The job waits while a node its
  flags allow reads `unknown` or has sent no state yet since this daemon
  started; when none may offer it, it fails at once with every node named
  (`no machine the job's flags allow offers --needs rootless-engine (…)`),
  exit 125, and is never handed back to `kran run`: `kran run` runs no job
  of the class here, with or without a daemon, an older daemon or one that
  gives the job back (exit 125, nothing ran). The node itself refuses the
  job at admission and again at its start unless its own reading is `ok`
  and the job is placed in its container runtime (the peer admission
  carries `needs`; the start's spec must say the same), and its executor
  refuses one without the owner's opt-in;
* toolchains required by the workspace exist on the runtime, or the runtime
  can provide them (container runtime installs via mise; native via mise if
  present) — else reason `missing toolchain node@24`;
* the job needs things only the origin has: cwd outside the workspace,
  `--sh` strings mentioning `localhost`/`127.0.0.1` ports, or an explicit
  `--local` rule → origin only. So does a command that runs a workspace
  file git ignores (a locally built `bin/tool`; not in `sync.include`, not
  under a directory the target maintains itself such as `node_modules`,
  `.venv`, `target`), a personal tool from `~/.local/bin`, `~/bin` or
  `~/go/bin` (not one kran provides: go, node, pnpm, python, …), or that
  changes into an existing directory outside the workspace: elsewhere it
  would fail with "No such file". Programs after a build step in the same
  command line (`make tool && bin/tool docs check`) are not checked, since the
  command builds them where it runs.
  A command whose *leading* `cd` names a plain absolute path (unquoted,
  unexpanded, followed by the end, `&&`, `;` or a newline) inside another
  worktree of the same repository (the same repo ID, §6.7, and one git
  common dir: a linked worktree, never a second clone) works in that
  worktree, so that worktree is the job's workspace (root, rel, branch,
  `.kran.toml`, toolchains, the pinned Go version): it is synced and placed
  like any workspace job. The container runtime mounts the slot at the
  worktree's own path, so it finds the `cd` target as written; the native
  runtime rewrites exactly that leading path into the origin's workspace
  to the same directory in its slot (a second clone is left out because on
  a target of the same layout its path would be that target's own
  checkout). The case: a lokalaise agent whose shell sits in the main
  clone (`~/Development/Git/lokalaise`) runs `cd
  <worktrees>/lokalaise/<name>/product/backend && go test ./internal/<pkg>/`;
  read as a cd out of the clone, such a job was kept on gx10 (seen
  2026-11-27: one waited there while devmac had 14 CPUs and 20 GiB free). A relative `cd`, a target outside any worktree,
  in another repository, or a `cd` after another command still keeps the
  job here. The origin's own run starts where the caller is, as before.
* disk floor ok on target; and for a runtime with a disk of its own (a
  Mac's Linux VM, read inside it: `df` of `/kran/slots` in the helper
  container, `inside.disk_free`/`disk_total`, at most every 30 s) that
  disk's floor too. For both slot reports and admission the executor
  uses the newer of its trim or slot check
  and the VM probe of the same workspace disk. The successful df carries
  its own timestamp (`inside.disk_read_at`), unchanged when memory alone
  is refreshed. Only a reading at most three disk intervals old can
  supersede the executor's measurement. Below the floor the runtime takes no job, by placement and
  by the node's own admission (`disk_floor`), while the host's other
  runtimes may (2026-11-26: a job on macbook-temp ended "no space left on
  device" with its VM's 160-GiB disk full and 450 GiB free on the Mac).
  The other way round, a VM whose disk is a growable file on the host
  must not outgrow the host: measured 2026-11-27 on devmac (Colima, VZ),
  `diffdisk` 220 GB apparent and 172 GB allocated, 46 GB free in the guest
  and 28 GB free on the Mac's Data volume, falling 16 GB in 3.5 h. A Mac
  node finds its VM's disk files through the lima instance behind its
  engine socket (`<instance>/diffdisk`, `<instance>/disk` since lima 2, and a colima data disk
  `<lima home>/_disks/<instance>/datadisk`) and reads, at most every 30 s,
  the host volume holding them (statfs) and how much they may still grow
  (apparent size, a qcow2 image's virtual size, less allocated blocks): `RuntimeMetrics.vm_disk`
  (`proto.VMHostDisk`). For a file that can still grow by 1 GiB or more,
  the disk free for jobs in that runtime (shown, and in reasons; placement
  itself goes by the floors, as for the guest's disk) is the smaller of the
  guest's free space and the host's free space less `proto.VMHostDiskFloor` (30 GiB:
  the Mac's own appliance, its measurements and its owner need room the VM
  must never take), and below that host floor the runtime takes no new job,
  by placement and by the node's own admission (`disk_floor`) and slot
  check, while running jobs finish ("its Linux VM's disk is bound by the
  Mac: 25.0 GiB free there, below the 30.0 GiB kran keeps"). `kran status`
  shows the bound while it is the smaller one ("disk bound by the host:
  43 GiB free on the Mac"). Reading the host side needs no helper; a node
  or scheduler without the reading keeps the guest's floor only.

Small origin-only jobs under the reserve: a job that may run only on its
origin (`--local`, or origin-only by the reasons above) and asks for at
most 2 GiB and 2 CPUs (`proto.SmallHereMem`, `proto.SmallHereCPUs`) may
start under the origin's owner reserve: on the reserve's CPUs (the CPUs
are the whole machine's, the load beside kran's jobs not counted, kran's
own bookings still bounded by the overcommit) and, where its memory does
not fit beside the reserve, on half the memory reserve, as long as the
host keeps at least half the reserve available after it and after what
placed jobs have not used yet (its ledger gets half the reserve back
too). Only a `kran run` that says it runs such a job in a scope of its
own (`Requirements.under_reserve_ok`) gets it; an older one's job waits
as before. A job that fits but for room held for another job, and a
short job the short-job rule places, are judged as before. The reserve is headroom for the
people and agents working on the machine, and such a job is exactly what
the agent that sent it would otherwise run in its own shell, without kran
and without any reserve: kept waiting, the reserve only adds waiting.
Seen 2026-11-27: small `--local` jobs (0.6 and 0.8 GiB) waited on gx10 for
good with 27 to 31 GiB available under its 40 GiB reserve; a lokalaise
agent's `kran run --local -- go test ./internal/<pkg>/` is the case.
The status line says so (`here (--local); runs here under the reserve:
small --local job (leaves 30.4 GiB available, above half the 40.0 GiB
reserve)`; `(on the reserve's CPUs)` where only its CPUs needed it). A
job on half the memory reserve runs in a scope of its own beside
kran.slice (whose limit keeps the whole reserve for every other kran job,
§6.8), capped at the available memory less half the reserve at its start
and at `proto.SmallHereCap` (4 GiB, so that a few such jobs that outgrow
their estimates cannot take the other half together), never below its
ask (an explicit `--mem` cap below that stays), and first in the kernel's
kill order, as a job on lent memory: it is the one that went past the
line the others keep. A job that may
leave is never placed under the reserve, and the squeeze and the eviction
rules are unchanged.

Admission (resources): `need = estimate(cpu, mem)` (§6.6). A runtime admits
when `need.mem <= free_mem` and `need.cpu <= free_cpu × 1.25` where
`free_mem = min(capacity_mem - reserve - Σ allocated_mem, live_available - reserve - Σ max(0, allocated_mem - used_mem))`
and `free_cpu = capacity_cpu - reserve_cpus - Σ allocated_cpu` adjusted down
by live non-kran CPU busy (`busy - Σ used_cpu`). `live_available` already
lacks what running jobs use, so of a running job's reservation only the
part it has not used yet is taken off again (a job placed after the last
sample, or without a reading for its first 10 s here, 60 s elsewhere,
counts in full). A job's use is measured where it runs: a local Linux job
by its systemd scope's cgroup (every process it started, in whatever
process group; `cpu.stat`, and `memory.current` without the file page
cache, `memory.stat` `active_file` + `inactive_file`, which the kernel can
give back and `live_available` already counts as available; anonymous
memory, shmem/tmpfs and kernel memory stay counted), a remote native Linux
job by its job cgroup the same way, a container job by Docker's stats the
same way: `memory_stats.usage` less the file LRUs of its `memory.stat`
(`active_file` + `inactive_file`; cgroup v1: `total_active_file` +
`total_inactive_file`), which is its anonymous memory, shmem/tmpfs and
kernel memory. (`docker stats` leaves out only `inactive_file`: a build
that reads its module cache showed gigabytes of active page cache as use;
measured 2026-11-26, a docs check read 3.8 GiB that way and needed 3.1, a
test database 3.7 and needed 0.9.) A local job without a scope (no
systemd user session, macOS) by its process group, which misses children
that left the group. Memory is never overcommitted against bookings
(below). A job larger than
any node's total schedulable memory is admitted alone on the largest node
(reason shown) rather than queued forever.

**Lending what jobs do not use.** A job's *ask* is what it was admitted
with (`Job.alloc`: `--cpus`/`--mem`, a rule, or the estimate); its
*booking* is what it counts now in every check of room. They start
equal. A node may lend what its running jobs booked and do not use to
other jobs, CPUs and memory each by its own setting:
`accept.lend = ["cpus"]` (the default: CPUs only), `["cpus", "mem"]`, or
`[]` (nothing), and memory also by `accept.real_use_booking` (default
on, below), which lends memory whatever `lend` says of it. The node says
what it lends (`NodeState.lends`); a node that does not say (older)
never has a booking lent, by any scheduler.

* *CPUs* (lent by default: an overcommitted CPU slows jobs, it kills
  none; kran never ends, pauses or throttles a job for CPUs). After a job
  has been measured for `accept.cpu_lend_after` (default 25 s), with its
  last reading at most 20 s old, its CPU booking is `min(ask, max(p ×
  1.5, p + 0.25))` (`lendCPUMargin = 0.25`), `p` the most CPUs it used within the last
  `accept.cpu_lend_window` (default 60 s; peaks are kept per 30 s, so one
  counts for 60 to 90 s). It grows back at the next reading (below). A
  firm job and one of the node's hold class keep their CPU ask. The node
  says its two figures (`NodeState.cpu_lend`) and every scheduler books
  its own jobs there by them; a node that does not say (older) books by
  the figures before them, 2 and 5 minutes (`proto.CPULendOld`), and so
  does every scheduler for its jobs there. A figure received is held
  within the bounds the config enforces (10 s to 10 min, 30 s to 30 min),
  and one that is zero, negative or not a number counts as the old one,
  never as no first measurement (`proto.CPULend.Durations`).
  The earlier 45 s and 90 s settings were measured against the original
  two and five minutes. The original settings held a job's whole ask for its first 2
  minutes and, after a compile's peak, for 5 minutes more. On 2026-12-01 a
  node with 22 usable cores had 21 of them booked by five jobs that used
  3.6, one CPU free: a `go test -run` of two tests that asked 8 (its
  family's default, no history) used none after 79 s, a package test that
  asked 8 used 0.8 after 3 minutes, two web jobs that asked 4 used 0 to
  1.8. Readings arrive every few seconds: 45 s are ten or more, enough to
  see a start-up compile, and in a 20-minute sample of every running job
  a compile or vet peak lasted 30 to 60 s, which 90 s covers. In one
  origin's 6,794 finished jobs of 4.5 days (firm jobs aside, use taken as
  flat over each run) the first measurement alone held 172 CPU-hours
  booked and unused at 2 minutes and holds 78 at 45 s; replayed through
  both rules, the 25 sampled jobs seen from their start held 249
  CPU-minutes booked and unused under the figures before and 202 under
  these (most of the rest is the one CPU of margin every job keeps above
  its use), while their use above their last booking, the wakes into
  room given away, stayed the same (54 and 55 CPU-minutes). The replayed mix of
  `TestCPULendSimulatedMix` starts 6 jobs in its first five minutes
  instead of 4, and 7 with the ask bound below. The cost, accepted: a job
  quiet for its first 25 s, or between bursts more than about a minute
  apart, is booked low and may wake into CPUs given to another job; the
  node then runs above its cores until the phases pass, slower, never
  ending a job.
  The bound: the CPUs the jobs there *asked* for stay at most
  `accept.cpu_asks` (default 3) × the CPUs kran may use there. A booking
  never lies below what its job uses now (plus one CPU), so a node never
  admits a job onto CPUs that are busy at that moment; it overloads only
  when jobs wake after others were admitted, and when every lender wakes
  at once it runs at most three times loaded, which slows jobs, instead
  of without limit. Why 3 (it was 2): in the four days before, the ask
  bound held back no job for CPUs (where it was named, memory's was the
  one reached), while 577 jobs of one origin waited for CPUs alone, 80
  hours in all (210 of them, 31 hours, with no machine's held room named
  in the reason); jobs used on average 62 % of the CPUs they asked
  for (48 % on the node above), so asks at the bound want about 1.9 × the
  cores at that average, and 3 × only if every job peaks at once. What
  bounds harm is not the CPUs asked for: memory is never overcommitted
  against bookings (below), the I/O pressure gate stops new jobs on a
  stalled disk, `[accept.hold]` keeps its room, and the owner's reserve
  stays free; none of them changes.
  Beside a running job of the node's hold class the bound stays 2 ×
  (`scheduler.CPUAsksBesideClass`): a class job's CPU ask is booked, not a
  share of the cores, so the jobs beside it that wake at once take from
  it, and the class is the one whose timing matters (the land gate). On a
  node with 13 usable cores holding 10, the others could ask for 29 CPUs
  beside a running gate job under 3 ×, 16 under 2 ×. So while a job of
  the class is booked there, the CPUs all jobs there asked for stay at
  most 2 × the CPUs kran may use (or `cpu_asks` where lower); once it
  ended, `cpu_asks` again. The node says the bound in force in its
  `ask_limit`, so an origin that does not know this rule places by it
  too, and its own admission applies it in any case (a wait reason names
  it: "… they may ask for together (2 × its CPUs while a job of its hold
  class runs there; mem_asks)"). Without a class job the held room
  already bounds the others by asks (§6.12). `TestAsksBesideARunningClassJob`.
* *I/O pressure gate.* Booking by CPUs and memory cannot see a disk that
  is the bottleneck: on 2026-11-23 mariuspc (WSL2, ext4 on a vhdx) was
  booked with 9 jobs (17.4 CPUs, 47 GiB) while its I/O pressure was
  61-86 % and its CPUs 7 % busy (load 50 on 24 threads), and jobs failed
  on timeouts that had nothing to do with their code (vitest "Timeout
  waiting for worker to respond", a workspace sync's `slot.commit`
  deadline). A node takes no *new* job while its I/O pressure (PSI some
  avg10, `NodeMetrics.io_pressure`) has stayed above `accept.io_pressure_max`
  (percent; default 50, 0 = off) for `accept.io_pressure_window` (default
  60 s). The node judges it itself from its own samples (every metrics
  interval; any reading at or below the limit restarts the run, so a short
  spike admits). The gate then reopens only after a whole window of
  readings at or below the limit less 10 points (at least half of it), so
  a pressure that hovers at the limit does not flap it and the backlog does
  not flood the node at once; a sample older than three metrics intervals
  is no reading and opens it. It publishes `NodeState.io_gate` (`max`,
  `window_seconds`, `pressure`, `above`), so every origin sees one answer.
  Schedulers skip a node whose gate is `above` (the wait reason reads
  "mariuspc: I/O pressure 72% above its 50% limit for 60 s"; a start that
  the node refuses is shown as "waiting: ..."). The origin's own machine
  never holds its own jobs back with its gate (they run there anyway), nor
  does a node refuse the jobs of its `[accept.hold]` class (they cause the
  pressure and hold their room regardless); the gate guards a node against
  other origins' jobs. The node's admission refuses a start request with
  `busy`, which an origin treats as "wait", not a failure. Only Linux nodes
  measure `io_pressure` (PSI); a Mac never closes. Jobs already running are never touched: no
  eviction, no slowing. A node that publishes no gate (older, or off) has no
  limit. The scheduler's slowdown estimate from I/O pressure ("slowed ~Nx
  by I/O pressure N%") is unchanged and still orders the nodes that are open.
* *Memory* (on by default since 2026-11-26: `accept.real_use_booking =
  true`, on every machine; `false` leaves memory to `lend`, which lends
  it only with `"mem"`). Every job that is not a native job on macOS (no
  kill order to rank it by, below), a `--firm` job and one of the node's
  hold class too, is booked by what it really uses: from its admission at
  its learned need where it has one and asked for more
  (`Estimate.learned_mem`, from 3 or more runs of the same command, else
  from 10 or more runs of its family in its repository, both by one rule:
  the largest peak, p90 from 10 runs, × 1.25, at least 0.6 × the
  largest), else at its ask, for its *warm-up*. This takes 60 seconds of fresh readings for
  a job without a memory curve that may borrow (retry enabled, no stdin,
  no firm flag). It takes two minutes for other jobs without a curve and
  for restored jobs whose retry permission is unknown. Then it books `min(ask, top + rise)`, `top` the most it used in the
  last 5 minutes and `rise` the most it grew within 30 s there after its
  warm-up (readings kept per 30 s as the CPUs' are: from the least to the
  most of one bucket, or from the most of one to the most of the next;
  its start-up ramp is no growth to expect again): its own recent growth,
  what it may add before the next reading shows it, and nothing else. "Used" is what the
  kernel cannot take back (above: anonymous memory, shmem/tmpfs, kernel
  memory; never page cache). It grows at the next reading that shows
  more and goes back to the ask when its readings stop. There is no fixed
  margin and no floor at the run's earlier peak: a job that holds still
  books what it holds, one that grows books its rise again on top, and one
  whose build phase is over gives that room back. A job that uses more than
  its booking would be (an ask below its need: a walls shard asked
  `--mem 7G` used 11 GiB on 2026-11-26 while ten jobs were placed beside
  it) books what it uses, its most in the last 5 minutes, above its ask
  (it may grow to its cap anyway), also when it is firm, of the hold class
  or the node is short: wherever the node books memory by use, a booking
  never says less than the job holds. The learned need floors
  it only during the warm-up.
  Why (2026-11-26, the owner's direction: "block the real use instead of
  the estimated one, or the estimate only until the job has started and
  then its real use"): the earlier rule booked `min(ask, max(peak × 1.5,
  peak + 1 GiB))` and kept the run's peak, which `docker stats` read with
  active page cache. A docs check that needed 3 GiB was booked at its
  whole 11.4 GiB ask for hours, and the mesh reported "13 jobs wait for
  memory while 56.6 GiB are booked and not used". The margins were made-up
  numbers standing in for safety; the safety is now explicit: bookings
  grow back at once, admission stops while a node is short (*never
  lent*, below), only a job that may be started again borrows, a
  borrower goes first in the kernel's kill order, and in a squeeze the
  node ends its youngest low-priority job before the kernel has to
  (*a memory squeeze*, below). The original two-minute warm-up was chosen by measurement
  (2026-11-26, 08:10 to 10:35 UTC, 10-s samples of 60 finished container jobs
  on four machines): short jobs reach 90 % of their peak within a minute
  (median: go test 0.6, vitest 0.9, pnpm install 1.1 minutes), so two
  minutes cover them; long ones do not settle early at all (median: walls
  9.7, docs check 33 minutes to 90 % of their peak, at two minutes they
  held 35 % and 14 % of it), so no warm-up would cover them without
  booking their ask for most of their run. Over their runs jobs used on
  average 22 to 62 % of their own peak; that is the room booking by use
  gives back, and what they grow later the rise, the guards and the
  squeeze below answer for.
  *By age*, where the job's curve family has a use curve
  (`Estimate.mem_curve`): the history at the job's *age* replaces the
  warm-up and the margin. Every target reports a run's memory by age
  (`Usage.mem_by_age`: the most its live readings showed in each of the
  buckets 0–15 s, –30 s, –1, –2, –4, –8, –16, –32, –64 minutes and
  beyond, `proto.MemAgeEdges`). The origin keeps it with the run's *curve
  family*: its family variant in the repository, the shape of its
  arguments (the names of its flags without their values, so "a whole
  package" and "tests by name" of one wrapper are two families) and its
  CPU class (its CPU allocation rounded up to 2, 4, 8, …: a parallel build
  uses memory by its CPUs). It keeps the family's last 24 runs that ran to
  their end (succeeded or failed; a canceled run stops early, an evicted
  attempt is no finished run). The curve's entry for an age bucket is
  p90, over the runs that lived into it, of the most each used from there
  to its end, × 1.25, and it exists only where at least 10 of those runs
  lived (`MemCurveMinRuns`): the curve ends at the first bucket fewer
  reached, since it says nothing about an age few runs lived to. A
  command whose own runs (3 or more) needed more than the curve's first
  entry gets the curve scaled up to its own need; a wrapper with no runs
  of its own gets none from the repository's other wrappers. The job is
  booked, from its admission, at `min(ask, max(curve at its age, top +
  rise))`, `top` and `rise` its own recent use and growth as above, its
  age counted from its first reading: no warm-up. Older than the curve's
  last entry, or after a reading above the curve at its age (a run unlike
  its family), it is booked by its own recent use as above for the rest
  of its run.
  After kran's lending ended a run for memory (§6.1 step 8), its curve
  family gets no curve for 24 hours, each such end starting the time
  again, also across a restart: its runs are booked by their own peak, so
  a family whose runs grow late is not under-booked again as soon as its
  window has forgotten the careful reruns (a wave of evictions does not
  repeat every two hours).
  Why: on two laptops bound by memory, jobs booked three to four times
  what they used; of what was booked and not used over a day's 1,200
  container jobs on the three machines that lend memory, the peak rule's
  margin (× 1.5, at least 1 GiB) over the
  run's peak was 82 to 89 %, the warm-up at the learned need 9 to 15 %,
  and callers' `--mem` for commands kran had not seen about 3 % (a lower
  bound, with the peak standing in for use); the run's earlier peak kept
  for the rest of the run came on top (a build at 2.7 GiB held a 4 GiB
  booking through tests at 0.8 GiB). Both are gone since 2026-11-26
  (above). The curve is the history taken at the job's age. What protects
  the lent room is unchanged, and the squeeze below is added to it.
  The memory the jobs there *asked* for stays at most
  `accept.mem_asks` (default 1.5) × kran's capacity there, guarded by live
  available memory, remaining-peak `MemCurve`, `lendStop`, and closed-loop
  squeeze. A container
  job with the Docker socket lends too: what it starts beside itself (a
  test database) is not its own reading, but it is in the runtime's
  measured available memory, which bounds every admission, and it ranks
  after every borrower in the kill order (its containers get the job's
  score through kran's proxy, or Docker's 0 through the raw socket). A
  VM's own overhead is the runtime headroom and the hypervisor's share
  (below), outside every booking; what native jobs start outside kran is
  the reserve's business, as before.
  A node says it books memory this way (`NodeState.mem_by_use`); a node
  that lends memory and does not say it (an older rule) gets no memory
  lent by a scheduler of this version: every job's memory counts at its
  ask there.
* *Only a job that may be started again borrows.* A job is placed on lent
  memory when the asks of a pool it is booked in, its own included, would
  exceed what kran may book there, or when its booking fits the pool's
  live memory only by the other jobs' bookings: every pool also keeps its
  live figure with every placed job at its ask, and room that exists
  only because jobs lend is lent room there too. It is placed so only if
  its caller allows a restart (`spec.req.rerun_evicted`, §6.1 step 8), it
  forwards no input (`-i`: its input could not be replayed), it is not
  firm, not of the node's hold class, and not a native job on macOS (no
  kill order there); and never on a machine that holds room for a class
  (§6.12): a borrower outside the class would keep the class out of its
  held room once the class's own jobs, which count against the hold while
  they run, have ended. (A finer rule, later: count only non-borrowers'
  asks in that check, since a borrower yields first.) Every other job
  needs its ask to fit beside the others' asks and the live memory with
  every job at its ask, as without memory lending: it waits, and its
  reason says so (`… by its
  bookings, but that room is lent (…), and only a job that may be started
  again runs on lent memory (kran run --rerun-evicted, [submit]
  rerun_evicted)`). Every scheduler checks it, and the node's own
  admission too: an origin sends `rerun` with the admission of a job that
  may be started again; an older origin sends nothing, so its jobs are
  never borrowers on a node of this version, which refuses such a
  placement as `busy`.
* *A container job's reading includes the containers it created.* What
  a container job uses, for its booking, is its own container's reading
  plus that of every running container it created through kran's Docker
  proxy (labelled `kran.created_by=<job>`; running, paused or
  restarting): memory as the job's own (without page cache the kernel can
  take back), CPUs as their rates. The job's supervisor lists them by that
  label at most every 10 s and reads them at most every 5 s (one-shot
  stats over the Docker API it already reads its own container with, at
  most 2 s each and 5 s a round, each round starting where the last one
  stopped); a container that cannot be read counts what it showed last
  until the next list drops it. So an orchestrator
  whose work runs in what it starts (an e2e stack brought up with
  compose, a test runner in a container, a BuildKit builder) is measured
  by that work and booked by it like every job (`top + rise` above, at
  most its ask unless it uses more), not at its whole ask for its whole
  run. While that job runs on the node and its supervisor knows its
  containers (its live reading, at most 30 s old, says so, `created`: a
  list of them succeeded within the last 30 s and each listed one was read
  within the last minute), the node does not also count those
  containers among the others (*the containers kran jobs left running*,
  below): they are its creator's, booked by their use and rise like its
  own memory, and from the creator's end on (or once its supervisor no
  longer knows them) they are counted at the most they held since they
  started, until they rest (below), from the node's next probe tick
  (5 s; between `docker stats` reads it counts the last read's containers
  again with the jobs that run now). A supervisor of an older kran, still
  running a job started before an upgrade, does not say `created`, so its
  job's containers stay counted at their peaks. What stays the job's own: its peak,
  its learned need, its memory by age (`Usage.peak_mem`, `mem_by_age`)
  and the judgement of its own cap read only its own container, so caps
  and estimates do not change with this (a run whose reading is above its
  curve is booked by its own recent use, *by age* above). A native job, a
  container a job started through a raw Docker socket and a server
  another job created are not in its reading.
  Why (2026-11-28, 13:13 to 23:26 UTC, the 401 remote jobs of 3 minutes
  or more on the five machines that lend memory): 133 of them used less
  than 0.25 CPUs on average and peaked below 0.5 GiB in their own
  container (e2e and gate jobs that ran everything through the Docker
  socket, `docker build`), asked 6 GiB at the median and up to 16, and
  held 133 GiB·h of ask beyond their own peak, about 13 GiB booked
  beyond their own use at any moment of those ten hours (mariuspc 5.2
  GiB, lk-land-01 and macbook-temp 3.0 each), less what their containers
  used, which no reading showed; at 23:25 UTC mariuspc held 22.0 of its 24.1 GiB
  booked at asks so, 14 GiB of it one e2e job that read 0 CPUs and
  0.06 GiB for an hour, while jobs waited for memory. In a runtime with
  memory of its own the same containers were counted twice: at their
  peaks for the node and inside the creator's ask for the job.
* *An idle reading is a measurement* (with one exception, below). A job
  whose readings (with the containers it created, above) show it idle
  after its warm-up, that is under 0.25 CPUs at their most over the last 5
  minutes, is booked by its use and rise like every job, never above its
  ask. What it booked and does not use is lent as every job's is: only to
  a job that may be started again (*borrowers go first*, below), and only
  within what the node measures as free, which a borrower must fit beside
  what every placed job has not used yet (*live memory*, guard (c)); a
  job that may not be started again still needs every job's ask beside it.
  Work a job runs out of its reading (a container started through a raw
  Docker socket, a server another job created) uses memory the node's
  measurement already holds. When that work or the job itself grows, its
  booking follows at the next reading (its use plus what it grew),
  admission stops while the node is short (then every job counts its ask),
  and within one kernel's kill order a borrower goes before a lender:
  kran gives a borrower 1000 on native jobs and on rootful and rootless
  Docker alike (on rootless Docker only the borrower's score is set, a
  raise above the daemon's inherited one, measured 2026-12-01: 200
  inherited, 1000 read back; every other job keeps the inherited score).
  A job inside its warm-up books as before.
  *The exception:* on a Linux node while a native kran job is booked
  there, an idle job keeps its memory ask, as before 2026-12-01 (native or
  container, not one in a runtime with memory of its own). Native jobs run
  in kran.slice, whose `MemoryMax` follows the machine's available memory
  less the reserve (§6.13); container jobs run in Docker's own cgroups,
  outside it. A lender that wakes on room a borrower took pushes the
  machine below its reserve, the slice's limit falls to what the slice
  holds or below it (`memory.current + available − reserve`, at least
  1 GiB), and the kernel ends a native job there, the waking lender itself
  or another, whether or not it may be started again; the borrower, in
  Docker's cgroups, is no candidate. Lending an idle job's room there
  could end a job that was never allowed to be ended, so it is not lent.
  And on a Linux node while a native kran job that may not be started
  again is booked there, no container job borrows (its ask must fit beside
  every job's ask): the same mechanism ends that native job when a
  *working* lender grows back faster than its booking follows; a native
  borrower is inside the slice, first there, and borrows as before.
  The same holds on a node whose container runtime says it gives
  borrowers no kill score (`no_kill_score` in its runtime): an idle job
  there keeps its memory ask, since a lender waking into the machine's
  out-of-memory could be the job the kernel ends. No runtime of this
  version says so (rootless Docker takes the borrower's raise); the field
  stays for a runtime that cannot.
  The scheduler of the node itself knows every job booked there and
  decides admission by this rule; an origin that does not know the node's
  native jobs may see more room there and is refused (`busy`).
  Why (2026-12-01, 13:20 to 13:37 UTC, a node of the mesh): a job whose database
  tests ran in a Postgres container read 0.01 CPUs and 0.4 GiB for 43
  minutes and kept its 13.5 GiB ask, on a node with 0 MiB of live memory
  free, while jobs waited; over five readings of the mesh 14 to 17 GiB
  were booked so and not used. The rule it replaces (from 2026-11-26: a
  job reading under 0.25 CPUs over 5 minutes kept its memory ask) was
  made for a job whose work ran in a container out of its reading. Such
  containers are in the job's reading since (above), and what is still
  out of it is in the node's measured memory, which every borrower must
  fit: the ask it kept covered only that work's growth beyond the
  measurement, which the next reading, the guards and the kill order meet
  for every job alike, except across kran.slice (the exception above).
  No floor at the job's own earlier peak: the work the rule was for is not
  in that peak either.
* *No exception for firm jobs or the hold class* (the owner's decision of
  2026-11-26: "the land gate's walls and every other job are booked the
  same way"). A `--firm` job and a job of the node's `[accept.hold]`
  class there are booked by their real use like every job; what stays
  theirs: their CPUs are booked at their ask (a lent CPU slows, and these
  are the timing-sensitive jobs), they never borrow, they keep the kept
  place in the kill order (below), and a squeeze never ends them. The
  hold itself counts the class's *asks* (§6.12), so a class job that
  lends never makes the held room look larger. What answers a class job
  growing back is what answers every job: its booking follows at the next
  reading, admission stops while the node is short, and the kernel ends
  borrowers and lenders before it.
* *The first reading:* a node takes no job before its daemon has read its
  memory once since it started: before the prober's first host sample no
  job, and before the first reading inside a runtime with memory of its own
  (a Mac's Linux VM) no job in that runtime. Without a reading the node's
  view has no live figure, and a job would be admitted on the ledger alone
  (2026-12-01: macbook-main, right after a restart, booked 14.9 GiB with
  1.3 GiB free; the room it held for a class was kept, the live memory was
  not). It answers **busy**, so an origin places the job elsewhere or asks
  again, as for any busy answer, and origins also skip unread remote
  runtimes directly during eligibility checks (`firstReadingBusy` parity)
  instead of placing there only to bounce off admission. The node's state names what it has not
  read (`unread`: `host`, `inside:<runtime>`; absent: all read, or an older
  node). A reading inside a VM that fails after the first is not *unread*:
  the host stays the gate (guard, below), as before. Past 2 minutes
  (`proto.FirstReadingBound`) without the reading, its status line, its
  problems and `kran doctor` (`metrics.first_reading`, a failure) say so, and
  it still takes nothing: it never admits on memory it has not read.
* *Never lent:* anything
  while the host is short of memory (guard (c) below: pressure, under a
  tenth available, available below the owner's reserve); a job in a VM
  while the VM is short (no good reading from inside it, or under a tenth
  of its memory available there), though the host is fine; a job whose
  readings stopped or that was restored after a restart, until it is
  measured again for its warm-up. A job's firm flag and hold class
  survive a restart of the machine it runs on.
* *Borrowers go first.* A job placed while the memory the node's jobs
  asked for, its own included, exceeds kran's capacity there runs on
  lent memory: it is a *borrower* (`Placement.borrows`). When the machine
  (or its VM) runs out, the kernel ends the process with the highest
  badness: its resident memory plus `oom_score_adj` thousandths of the
  machine's (or VM's) memory. kran gives a borrower the highest score,
  1000, and a container job that may lend memory there (a *lender*:
  the node lends memory, the job is not firm and not of the hold class)
  100, a native one too (raised
  just after its start, as a borrower's is; only ever raised: a process
  that inherited a higher score keeps it). A `--firm` job and a job of the
  node's hold class there get 50 (`kept`: their memory is booked by use
  like every job's, but they borrow nothing and must not be squeezed). The order is borrower, then kran's other jobs,
  then a lender, then a kept job, then the owner's own processes (0): a
  lender gave room away, so it pays before the jobs that asked not to be
  squeezed. Each machine counts the jobs kran's lending ended there today
  (`NodeState.evicted_today`; `kran status`: `· 2 jobs ended for memory
  today`).
  Container jobs that neither borrow nor lend have 900 or 500 (§6.8); on a
  machine that lends memory a native one gets 500 just after its start,
  which it otherwise does not need (without memory lending there are no
  lenders to rank above). A borrower's badness is at
  least the whole memory; a lender's is its size plus a tenth of the
  memory, so the kernel ends a borrower first unless the lender alone
  holds more than 90 % of the machine's memory beyond the borrower's
  size, which the ask bound (`mem_asks`) and the lender's own learned
  need make the exception. Against the owner's own processes a lender
  still goes first, as every kran job did before lending, unless the
  owner's process is larger by more than a tenth of the memory. Other
  container jobs keep 900 without `--mem` and 500 with it (§6.8). Its end
  reason says so: `kran: job ended because mac ran short of memory it
  had borrowed (jobs there grew back into what they had lent); rerun it,
  or run the jobs that must not be squeezed with --firm`. The origin
  passes `borrows` and `lends_mem` with the start; a target decides them
  by its own admission. kran starts it again where its caller allows (§6.1
  step 8: only such a job is ever a borrower), firm (its CPUs at its ask, never on lent memory);
  its exit says `evicted`. What "never worse than local" means here: a
  lender, a job that got its room first, is not the one ended for
  lending (unless it alone fills nearly the whole machine, above); a
  borrower is a job that would otherwise have waited, and the worst it
  meets is to be ended and rerun. The owner's own processes keep the
  place they had before lending: after kran's jobs.
* *A booking grows back* at the next reading when the job uses more,
  never above its ask, and later checks of room read the grown figure.
* *A memory squeeze.* Booked by use, the jobs on a node may together grow
  past what it holds. Admission stops first (*never lent* above: while the
  host is short, or a VM has under a tenth of its memory available, every
  job counts its ask again, so only a job that fits beside every other at
  its full ask still starts, which a short node rarely has room for). If the available memory still
  falls below what the kernel's own system keeps (the runtime headroom:
  5 %, at least 512 MiB, `proto.RuntimeHeadroom`) in a runtime with
  memory of its own, by a good reading from inside it, or on a Linux
  machine as a whole, a node that lends memory does not wait for its
  kernel's OOM killer: it ends the *youngest* (last started) of the jobs
  other origins run in that pool that is of *low priority* (`--priority
  low`, as it was admitted there: a priority changed later applies to
  waiting jobs only), may be started again (`rerun`: `--rerun-evicted`), and is neither
  firm nor of the node's hold class. One at a time: the next only after
  3 s (`squeezeSettle`), after the previous victim has exited, and after a
  fresh reading taken since its exit. A job of normal or high
  priority, a firm one, one of the hold class, one that may not be
  started again, and the machine's own local jobs are never ended so;
  with none to end the node logs it once a minute and the kernel's kill
  order above stays the last resort. A Mac's own memory is not judged
  (kran's jobs there run in its VM). The node sends KILL (again every
  second while the job lives) and the job's exit says
  `pressure_evicted` with `evicted` (exit 125, kran's, never the
  command's): `<node> ended it under memory pressure (its Linux VM had
  0.4 GiB of 15.6 GiB available, below the 0.8 GiB its own system keeps):
  it was the youngest low-priority job there; kran's doing, not the
  command's`. Its origin starts it again in front, firm (never on lent
  memory), at most twice as for lending (§6.1 step 8; `evicted_by` /
  `ended_by` `pressure`), and its `kran run` reads `kran: attempt 1 ended
  here: kran ended it under memory pressure on mac's Linux VM (the
  youngest low-priority job there) (kran's doing, not the command's);
  attempt 2 starts below`. An older origin reads such an exit as an end
  for lending and starts it again the same way; an older origin sends no
  priority, so its jobs are never ended so. Every such end counts in the
  node's `evicted_today`.

Every check of room reads bookings and the ask bounds: placement, a
pinned job, the wait estimate, the short-job rule, backfill, relieving
the origin, the node's own admission (`Admit`), a job restored after a
restart, the not-yet-reported sums, the VM pool and the host memory a VM
job is charged with. (The backfill shadow and the wait estimate look
ahead to what running jobs give back when they end; each has its own
test of that.) A job outside a node's hold class needs its ask plus
the held room free beside the others' *asks* too, so lent room never
counts into the held room; there too the held CPUs count exactly, the
overcommit applying only to the asks beside them (§6.12). One table-driven test (`TestFitPathsTable`)
holds each of these paths against each dimension (booking or ask, hold,
reserve, slots, firm), and a census in it fails when a fit path appears
in the code without a row.

The cap of a job (§6.8) comes from its ask and the memory measured when
it starts, never from a booking or from `free` (which counts lent room).

A node reports `allocated` (what its kran jobs were admitted with, as
before), `booked` (their bookings now: less where it lends), `in_use`
(what they use, measured), `lends`, `ask_limit` (the ask bounds as
CPUs and bytes) and `cpu_lend` (its CPU figures). `kran status`, `kran top` and the dashboard show
per machine `asked 12 cpus, 48.0 GiB · booked 6 cpus, 12.0 GiB · using
1.2 cpus, 3.4 GiB` (dashboard columns `Asked`, `Booked`, `In use`), and where
the jobs asked for more CPUs than kran may use there, `oversubscribed:
jobs asked for 30, use 4.2 of 22 cores` (`NodeState.OversubscribedWords`;
nothing is ended or slowed for it) (without "asked" where nothing is lent; where memory is lent, also how
much of the booked memory follows use and how much jobs book at their
ask: `booked 6 cpus, 12.0 GiB (memory by use 4.0 GiB, by ask 8.0 GiB)`,
from `booked_by_ask`, the bookings of jobs at their full ask: in a
warm-up without a learned need, without a fresh reading, using its whole
ask, or while the node is short (and a firm or hold-class job's CPUs); reported by the node itself, which
knows every job on it), and per
running job what it asked for, is booked at now and uses (§6.6;
`Job.booked`, in `kran status` as in the jobs list; on 2026-11-29 `kran
status` showed a job's admission there, "booked 6 cpus, 14.0 GiB" for an
e2e job booked at 5.3 GiB, because its state view left `booked` out). While jobs wait for memory, `kran status` says how much
the running jobs booked and do not use, the machines with the most
first: `3 jobs wait for memory while 41.2 GiB are booked and not used
(mac 18.0 GiB, box 12.0 GiB)`, and while jobs wait for CPUs the same
of CPUs: `2 jobs wait for CPUs while 9.5 CPUs are booked and not used
(box 6.5, mac 3)` (every lending job keeps one CPU booked above its use,
so this figure is about one CPU per running job even when none could
give more back). In `kran status --json` every job says
how long it waited (`waited_s`: so far while queued, until it was placed
once it was) and a queued job what it waits for, as a closed word
(`wait_for`: `memory`, `cpus`, `hold`, `slots`, `node`, `turn` (room is
held for a job that goes before it, or it waits for a better machine),
`other`), the bound most machines it waits for name.

The asks the bounds count are the jobs' allocs: under §6.6 that is what
was measured for a job (at most its flag), so `mem_asks` bounds a wave of
jobs growing back to what they were measured to need. A job may grow
beyond that to its cap; that is §6.6's choice, bounded by the cap, the
reserve and the kill order above.

Mixed versions (`TestE2EBookingsAcrossVersions`):

| origin | node | what happens |
|---|---|---|
| new | new | both lend what the node lends; the origin counts the node's bookings (`booked`) and its own jobs there the same way; admission by the same rule |
| new | old | the node says no `lends`: nothing is lent there; as before |
| old | new | the old origin counts the node's `allocated` (asks) and its own jobs there at their asks: it sees less room than there is, never more; the node admits by its own rule (bookings, ask bounds) and refuses `busy` what does not fit |
| old | old | unchanged |

CPU figures (`cpu_lend`, 2026-12-01; `TestCPULendFollowsTheNodesFigures`,
`TestCPULendOldFiguresNeverBookLess`, `TestLendsTravelInStatus`):

| origin | node | what happens |
|---|---|---|
| new | new | the node says its figures (default 25 s, 60 s); the origin books its jobs there by them, as the node does |
| new | older (lends CPUs, says no figures) | both book by 2 and 5 minutes, as before |
| older (lends CPUs) | new | the origin books its jobs there by 2 and 5 minutes, at least as high as the node's defaults at every reading: it sees less room than the node, never more; the node admits by its own figures (a node set to figures longer than those may refuse `busy` what such an origin placed: it waits) |

The gain comes from the node and the origin together: a node of this
version books and admits by its figures (its own jobs, `Admit`, and what
it reports as `booked` to every origin), and an origin of this version
counts its own jobs there by the same figures. An older origin keeps
placing its own jobs by the old figures until it is upgraded; other
origins' jobs on the node count at the node's report.

Memory booked by use (`mem_by_use`) and restarts (`rerun`), between this
version and the one before it (which lends memory only for jobs with a
learned need, never below it; `TestE2EBookByUseAcrossVersions`,
`TestOldRuleNodeLendsNoMemory`, `TestAdmitRefusesBorrowerThatMayNotRestart`):

| origin | node | what happens |
|---|---|---|
| new | new | bookings by use; only jobs that may be started again borrow; an evicted one starts again |
| new | older | the node does not say `mem_by_use`: every job's memory counts at its ask there, so nothing of memory is lent to this origin's jobs; CPUs as before |
| older | new | the older origin sends no `rerun`: the node never places its jobs on lent memory (`busy`, the origin places them elsewhere or they wait); they still lend there, protected by the kill order |
| older | older | unchanged |

**Room is judged in the runtime the job runs in.** A runtime *has memory
of its own* when it does not run on the host's kernel: a container
runtime whose engine reports another OS than the host's, or another total
memory than the host has (a Linux VM behind the engine, whatever the
hypervisor or the host OS). Every other runtime (native; a container
runtime on the host's own kernel) shares the host pool, and nothing below
applies to it. A runtime with memory of its own has a pool of its own:

* *In the runtime* a job needs room like any job in a pool: the
  runtime's memory less a headroom for its own system (5 %, at least
  512 MiB; derived, not configured), less kran's allocations in it, and at
  most its live available memory: its size less what its containers use,
  as before, and, when the node measures inside the runtime (§6.2), also
  `inside.mem_available` less the headroom, whichever is less; each less
  what admitted jobs have not used yet. `accept.reserve_mem` and
  `reserve_cpus` are the owner's headroom on the host and are not taken
  off inside the runtime.
* *The containers kran jobs left running*: a container a job created
  through kran's Docker proxy (it carries `kran.created_by`: a test
  database server left running for later jobs, a compose service) uses
  memory nobody books, and a DB test drives such a server's memory up
  from another container than its own. The node counts what each *holds*,
  the memory its kernel cannot take back (usage less all of the page
  cache on the file LRUs: anonymous memory, shmem/tmpfs and kernel
  memory, as for jobs above), read from the Engine API one container at a
  time beside every `docker stats` (a round takes at most 3 s, one read at
  most 1 s, and a cut round goes on where it stopped). `docker stats`
  itself shows usage less the *inactive* file pages only, so a server that
  once read its files twice counts them for as long as its peak is
  remembered. Where the engine is not reached over a unix socket, or
  reports no file LRUs, `docker stats`' figure stands for what it holds,
  as before. Except while the job that created it runs on the node and
  reads it (`created`, above), such a container is counted among the
  runtime's others: while it is in that job's reading it is booked with it,
  and counting it here too would book it twice. Containers no kran job
  created (the machine's own services, which may be many and large) are not
  counted so: their use is in the runtime's live reading, as it always
  was; their kept peaks, which only rise until they restart, would take
  room from every job there, the room a node holds for a class too.
  A container's *peak* is the most it held since it started (as the node
  read it: Docker reports no peak on cgroup v2; a restart of the
  container, a new `StartedAt`, begins a new life), at most its memory
  limit (the runtime's memory without one). The node reports the sum of the
  peaks, the sum of what the containers hold now and each one
  (`runtime.others_booked`, `others_used`, and `runtime.others`: its name,
  its peak, what it holds now and the job that created it through kran's
  proxy, `kran.created_by`). The runtime's room is smaller by what is
  counted (its ledger: the runtime's memory less the headroom less that),
  and what they do not hold now, the count less what they hold, comes off
  its live memory and the host's like memory admitted jobs have not used
  yet: they may take it again, and a wait reason says so by name (`… that
  containers jobs created, … may take again`), not as placed jobs' room. A
  container with no peak yet, nothing of it read, is left out: no figure is
  known, and 0 would be one. A peak is never lowered within a container's
  life, also not when the node first reads what it holds after `docker
  stats`' figure, which is never below it. Where one container's own reads
  keep failing for more than 3 minutes while `docker stats` lists it,
  `docker stats`' figure still raises its peak. A restart of the daemon (an
  upgrade) keeps the peak, the recent readings and the rest: they are saved
  in the daemon's state directory (`others-peaks.json`, written atomically
  when what a container counts at changes and otherwise once a minute, at
  most 256 containers, the largest peaks) and read at start, so a container
  is not counted at what it holds until it peaks again. An entry serves only
  the container it was written for (same ID, `StartedAt` and creator); the
  others, and those the first `docker stats` read does not list, are
  dropped. A file that cannot be read is ignored and logged. The file stays
  readable by older builds (its version stays 1 and what is new is added
  beside the old fields), so that a node going back to one keeps its peaks
  instead of counting every resting container at what it holds and handing
  out the room it wakes into; a mark in it (`measure`) tells this build's
  file from an older one's. Of a file without that mark only the peaks are
  taken: they counted page cache, so they are never below what the
  containers held, and they stand until the containers start anew; its
  readings and rests, of that other measure, are not read. A peak taken from
  the file counts before anything of its container was read, its use not
  read. On 2026-11-20 five test database servers on a 7.7 GiB VM, peaking at
  about 2.4 GiB together, sat outside every booking while lending handed out
  the jobs' unused caps, and the VM ran out at least nine times.
* *A container at rest is booked by its use.* A container counted at its
  peak (above) is *at rest* once, for the *window*
  (`runtime.container.others_window`, 10 minutes), the job that created it
  has not run on the node (whether or not its reading included it), its
  readings came at most 3 minutes apart in one life (a restart begins a new
  one), and the most it held in that window (its *level*) plus a margin (a
  quarter of the level, at least 256 MiB) stays under its peak. While it
  rests it is booked like any job, by its use: at its level plus the margin.
  The level only falls while it rests (to the most of the last window), so
  the booking never creeps up and never lies below what it held in the
  window. The first reading above its booking ends the rest at that read:
  from it on it counts at its whole known peak again, and its window starts
  again. A server that wakes grows over several readings, so a booking that
  followed it up would give back the rise it has not made yet. Together the
  containers at rest give back what lies between each one's booking and its
  peak, less the largest such parts (`runtime.container.others_wakes`, 2):
  those stay counted, the rise that may come before the next reading shows
  it (a server's wake is a step, which no learned rise of its own foretells,
  and wakes come together: the jobs placed on that room are the ones whose
  tests wake the servers, one job leases a pair of servers at once, and a
  gate starts its lanes at once). With no more of them than that, nothing is
  given back. One wake instead of two gives back the second largest part too
  and leaves nothing for the second server of a pair; none (`0`) counts
  every resting server at its booking. A binary older than this refuses a
  config that carries `others_window` or `others_wakes` (an unknown
  setting), so write those two keys only after every node runs it. What is
  given back counts for every job, a firm one and one of a held class too,
  as booking by use does (*no exception for firm jobs or the hold class*,
  above): the VM's ledger and its live memory, and so the host's live figure
  through the VM's growth, count those containers at their peaks less it.
  Two checks by asks still count their peaks: the room a node holds for a
  class (§6.12) never rests on it (a job outside the class needs its ask and
  the held room beside the asks within the ledger less what is given back),
  and the ask bound (`mem_asks`) counts it as their asks, as a lender's ask
  counts beside its booking, so a wave of jobs growing into their asks while
  the servers wake loses the same share as for lent job room. Nothing is
  given back where the node books by asks (it lends no memory), while the VM
  or its host is short (*never lent*, above), or on a stale reading (below):
  there each counts at its peak.
* *A container at rest on a short host.* One exception to "nothing is given
  back while the host is short": where the host is short by its pressure
  alone (not critical, its available memory above the owner's reserve and a
  tenth of the machine), and the runtime's own reading is good and not
  short, the containers at rest give back as on a host that is not short
  (the two largest parts still kept for a wake), also while kran jobs run or
  are booked there: on a short host nothing is lent, so every job there is
  booked at its ask and what it may still grow into comes off the live
  figure in full; the room the servers give back hides no job's growth. The
  room kept for the wakes there is what the node *measured* the servers
  hold, never a peak an older kran recorded: a peak carried from a state
  file without the `measure` mark (it counted page cache) is kept as the
  container's count and, on a host that is not short, for its wake, as
  before; beside it the node keeps the most this build read the container
  hold since (`others[].measured`, `carried`; saved in the file as
  `held_peak` and `carried` beside the old fields, the version staying 1).
  A peak saved without `held_peak` is carried whatever the file's mark: the
  build before this one took over the older peaks and saved them again
  under its own mark, so on the way 289 → 79133c2 → this build they would
  otherwise pass for measured. The node reports what the resting ones give
  back with only that kept for the wakes (`runtime.others_lent_measured`, never below `others_lent`). On a
  short host the scheduler takes that figure (an older node does not send
  it: `others_lent` stands). A wake this build reads puts its measured part
  back among the kept ones. On 2026-12-02 a Mac took no job for 5.5 hours
  with a kran job running: 13.2 GiB available, a 1.0 GiB reserve, nine
  resting servers holding 2.4 GiB under 19.2 GiB of peaks from an older
  build, a 4 GiB and a 6 GiB job waiting. By this rule the servers count
  their rest bookings (4.65 GiB, 2.25 GiB of it they may take again), the
  live figure is 9.95 GiB and each job is admitted (the second beside the
  first waits, 51 MiB short, until the first job ends or the host's figure
  changes: booked at its ask on a short host, a reading of its use frees
  nothing). The cost,
  named: right after an upgrade, on a short host, a pair of servers that
  wakes before the next reading may take memory that was handed out; the
  next reading (5 s) shows it and stops further admission; kran ends no
  job for it. The first version of this exception asked for nothing of
  kran's on the node, and with a job running gave nothing back. Withheld there, every resting server counted at its
  whole peak and what it might take again came off the host's live figure,
  so the node took no job at all, not even the one that would collect them
  (2026-12-02, a 48 GiB Mac at pressure level warn, 52 % free by macOS,
  12.9 GiB available by kran's reading, ten resting test database servers:
  0 MiB free for over half an hour). The guard stays: every job admitted
  there must fit the host's live memory in full, and is booked at its ask,
  and may not take the host's available memory below a tenth of the
  machine, where kran calls a host short by memory itself (the same line,
  not a new figure: on 2026-12-02's figures it leaves 8.1 GiB above it,
  more than the 3.7 GiB live figure, so the collector still gets in; it
  binds where the containers give back nearly all and the live figure alone
  would let a job take the pressed host down to its reserve).
  No job is admitted beyond that live figure, not even a small one meant
  to collect them: on a host the OS already calls pressed, room kran has
  not measured is not room. When such a node runs nothing while jobs wait
  for memory, `kran status` (its problems) and `kran doctor`
  (`memory.short_host_containers`) name the containers that hold the memory
  and the way out: the tool that created them collects them, or stopping
  them frees it; kran forgets a stopped container within 30 s, without a
  daemon restart. kran itself stops no container a job left running unless
  asked to with `kran trim --left-containers` (§6.8), which never takes one
  kept on purpose, as these test servers are.
* *A stale reading.* A stressed machine reads `docker stats` every 30 s, up
  to 2 minutes after a failed read, and one container's read can fail by
  itself. What a container holds stands for 3 minutes after its last good
  reading, marked with its age (`runtime.others_age_s`, a container's
  `age_s`). What is given back stays at full strength up to 45 s
  (`dockerStatsMaxAge = stressedProbeEvery + dockerStatsFresh`, covering
  normal 30 s stressed pacing without dropping to zero between samples) and
  decays smoothly linearly to zero between 45 s and 90 s
  (`dockerStatsFadeOut = 3 × stressedProbeEvery`), and stays zero for a
  container whose own figure that read did not renew. While the stats
  read is stale the node's `mem_available` for the runtime, which then knows
  nothing of what its containers use, is less what these ones hold: the
  scheduler takes their count less what they hold off that figure and off
  the reading from inside, and what they hold, already off both, is not
  taken twice. A node that has read no stats for more than 3 minutes reports
  no figure of what they hold, so that it may then come off the live memory
  twice (the conservative side); a container whose own read alone fails
  keeps its last reading, past 3 minutes the lower of that and `docker
  stats`' figure, never 0. Before (to 2026-12-01) a read older than 15 s
  reported 0 used, so all of every peak, what the servers held included,
  came off the live memory a second time.
* *What the node reports.* `runtime.others_lent` and each container's part
  in `runtime.others` (`lends`, and `kept` for those that stay counted for
  a wake); `others_booked` stays the peaks, so an older origin counts them
  less `others_lent` as before, or at their peaks, and an older node's
  figures are taken as they come. A node's state carries `others_counted`,
  what its scheduler counts now. `kran status` says for each machine
  `counts N containers jobs created: X held now, Y kept for their
  wake-ups`, with the three it counts the most for, and says when the
  figures are stale or not read; a wait reason names them `containers jobs
  created, counted at their peak`, and where some of them give room back
  `counted at their peak or, where they give room back, at their recent use
  and a margin`. What this leaves open: more servers waking between two
  readings than wakes are kept, or one more waking while those are back at
  their peaks before jobs ending give their room back, takes room jobs were
  booked on, as a job growing back into what it lent does; so does a server
  whose wake begins in the very reading that completes its window, which
  rests at that reading until the next one above its booking. It is answered
  the same way: it counts at that read, admission stops while the VM is
  short, then the squeeze, and last the kernel's kill order, in which a
  server that outlives its job stands at 0 with the owner's processes (§6.8)
  and so goes after kran's jobs, firm and class jobs (kept, 50) among them.
  Why 10 minutes: twice the 5 minutes of readings by which a job's booking
  (`top`) is judged; a server used again within the window never counts
  below that use, and one its tool stops only after
  hours idle is booked by its use for nearly all of them. Too short costs
  more wakes into handed-out room, too long only room held for a while. Why
  the margin: an idle database server drifts by tens of MiB (autovacuum,
  checkpoints) without waking. Why by readings and not by a label: a label a
  tool sets on its servers (say `kran.long-lived`) would not make a wake
  smaller or later, so it would change nothing here, and no tool needs to
  set one. On 2026-11-30 a Mac's VM counted 10.7 GiB of seven test database
  servers at their peaks while they used 4.0 GiB, and on 2026-12-01 another
  counted 11.8 GiB of six that held 1.7 GiB (one of them 2.4 GiB of usage,
  1.9 GiB of it inactive file pages), while jobs waited beside idle CPUs for
  that room.
* *CPU on the host*: the runtime's CPUs are host threads, set aside for
  nobody, so the job's CPUs count in the host pool too, as before.
* *The host's ledger* (`capacity_mem - Σ allocated_mem`): the job's
  memory counts in full, as before. The runtime's memory is host memory,
  so what kran promises on a node never exceeds the node.
* *The host's live memory* is charged only with what the job can newly
  take from the host. Memory the runtime already holds (its caches, which
  its kernel hands to a job by reclaiming them) is on the host's books in
  whatever way the hypervisor backs it; only the runtime's *free* memory
  (`inside.mem_free`) can be memory the host has not handed over yet (a
  lazily backed VM) or has got back (ballooning, free page reporting).
  Where the node reads what the host holds for the VM (§6.2), only two
  kinds of page can be new to the host, in whatever order the guest hands
  pages out: pages the VM never touched, `inside.mem_total -
  inside.vm_touched` plus the runtime's headroom above (the guest kernel's
  own share, which `mem_total` leaves out, and the hypervisor's
  bookkeeping in the figure), at most `inside.mem_free`; and what the host
  compressed or swapped out of the VM, `inside.vm_compressed`. Their sum
  is the most the jobs in the VM can newly take, and replaces
  `inside.mem_free + swap_used + mem_compressed` below. A fully
  grown VM is then charged only that headroom and its compressed pages,
  however much is free inside it. The never-touched pages are charged only
  where jobs take them: the guest takes the free pages it touched before
  first (measured, below), so jobs take never-touched pages only beyond T,
  the free memory the VM touched and holds. With U above (at most
  `inside.mem_free`), F the free memory a job can use (`inside.mem_free`
  less the VM's headroom, the figure the VM's live memory is judged by),
  T = max(0, F - U), c the compressed pages, B half the node's memory
  reserve and x the memory of the jobs in the VM together (those running
  and not yet visible as used, those placed in this pass, and the VM's other
  containers' share), the claim is
  `charge(x) = max(min(old(x), part(x) + c), old(x) - B)` with
  `part(x) = min(U, max(0, x - T))` and `old(x) = min(x, U + c)`, the rule
  before: never-touched pages first, the worst case. A job is charged
  `charge(claimed + m) - charge(claimed)`, `claimed` being the memory of
  the jobs counted before it, so the compressed pages are charged once for
  the VM and a burst whose sum exceeds F claims all of U + c, and no more.
  U is cut to `inside.mem_free`, not to F: a near-fresh VM (U about F, T
  about 0) is charged in full, as before.
  Measured on 2026-11-24 on macbook-main (a Mac, Colima VZ VM of 16 GiB,
  right after a restart): touching 8 GiB moved the VM's footprint on the
  host by +8.80 GB (roughly 1:1 on a fresh VM, and the pages stay held after
  they are released); with U 5.40 GiB, guest MemFree 13.84 GiB and touched
  free pages T about 8.4 GiB, a plain allocation of 4 GiB in the guest moved
  the footprint by +2.7 MB and a transparent-huge-page allocation of 4 GiB,
  fully backed by huge pages, by +0.7 MB. The predictions were 1.56 GiB for
  a uniform spread, about 0 for touched pages first and 4 GiB for
  never-touched first: the guest takes touched pages first.
  What is untested: jobs beyond T (the rule charges x - T, the logical
  minimum, since the guest has no more touched free pages; reclaiming page
  cache could make it lower, so the figure errs high), high-order
  allocations under fragmentation, and guest kernels other than the one
  measured. The cap B bounds them: the charge is never more than B below the
  worst case, so the owner's reserve, the buffer for what kran does not
  measure, takes half of it at the most. After a restart of a 43 GiB VM that
  touched 26 GiB (U 19.15, F 38.35, T 19.2 GiB, 8 GiB reserve so B = 4 GiB)
  a job of 10 GiB is below T and touched-first alone would charge it
  nothing; the cap binds and charges 6.0 GiB (15 GiB: 11.0), and the
  largest job into 8 GiB of room is 11.9 GiB.
  Measured on 2026-11-24 on a Mac Studio (96 GiB, Colima VZ VM of 43 GiB,
  owner's reserve 8 GiB) after two hours: the VM had touched 40.2 GiB;
  inside it `MemFree` was 13.6 GiB, `Cached` 23 GiB, `MemAvailable` 38.7
  GiB; the host had 11.2 GiB available, 3.2 GiB above the reserve (a
  figure that stays as it is). With U 4.95 GiB (2.8 GiB untouched plus the
  2.15 GiB headroom), F 11.45 and T 6.5 GiB the rule charges a job of 10
  GiB 3.5 GiB (3.53 with the hypervisor's share): it does not fit the 3.2
  GiB, as the rule before (about 5 GiB) it did not, and the largest job
  that fits is 9.675 GiB. The cap, 4.95 - 4 = 0.95 GiB, binds only for jobs
  between 4 and 7.45 GiB (charged 0.95 GiB, not 0), not for the largest.
  Every
  page charged so also carries the
  hypervisor's own memory for it, one part in 128 (its page tables). What
  the calibration showed: on the first step into a freshly started VM the
  host lost 0.3 % less than the VM newly touched on a quiet 16 GiB Mac, and
  0.9 % and 2.1 % more on two 48 GiB laptops whose own programs move their
  available memory by tens of MiB either way (17 MiB on steps where the VM
  touched nothing); the share covers the quiet machine, the owner's reserve
  the rest. Without the reading (another OS, an
  older node, a figure that fails its checks), no general measurement
  tells kran whether free memory inside a VM is backed by the host, so all
  of it counts as new. So does what the host
  keeps out of its resident form, swapped out (`swap_used`) or compressed
  in RAM (`mem_compressed`, §6.2): those may be the runtime's pages, they
  stay that way after a shortage has passed, and a job that touches them
  makes the host bring them back. The jobs in the runtime together are
  therefore charged to the host's live memory with `min(Σ their memory
  not yet visible as used, inside.mem_free + the host's swap_used +
  mem_compressed)` instead of all of it, and a new job with what it adds
  to that. A job that the runtime serves out of memory it already holds
  costs the host nothing new: the host's available memory, which moves
  with whatever else runs on the machine, does not gate it, as long as the
  host stays above its owner's reserve (guard, below). The owner's reserve
  keeps protecting the host: against native jobs in full, against the
  charged share, and as the buffer for what kran does not measure.
  *Without the reading, on a host whose OS gives its own pressure verdict*
  (macOS `kern.memorystatus_vm_pressure_level`, `mem_pressure_level`:
  `normal`, `warn`, `critical`): while it says `normal`, the runtime's own
  room decides, read inside it (its available memory less its headroom and
  what placed jobs and the containers jobs left running may still take),
  and the runtime's jobs not read yet are bounded together, in full, by
  what the host has available above its reserve (less what its own jobs
  have not used yet): the most they can take from it before macOS's
  verdict can change; the containers jobs left running count in the
  runtime's pool only; at `warn` or
  `critical` the host is short (guard (c)), so nothing more is lent there
  and a job in the runtime must fit the host in full, which a host under
  pressure rarely has room for. Why (2026-11-26, macbook-temp, a krunkit
  VM): the VM's footprint reading failed ("footprint's dirty memory
  (29510 MiB) and phys_footprint (63443 MiB) disagree"), and the rule
  above charged the VM's 9.3 GB free, the Mac's 3.6 GB of swap and its
  18.3 GB compressed (much of it the VM's own idle pages) to the Mac's
  12.5 GB available: a VM with 35.3 of 37.75 GB available inside offered
  about 2 GB. macOS's verdict already counts what it compressed and
  swapped, and a job that makes it hand the VM pages back raises it; what
  answers that is what answers every job growing on a host: admission
  stops at `warn`, bookings count their asks again (*never lent*), and the
  kill order. A node that does not send the level (older, or Linux) keeps
  the rule above.

**Guard.** A job in such a runtime must fit the host's live memory in
full, exactly like a native job (the rule before this one), whenever kran
cannot stand behind the charge above:

* (a) the runtime is not measured from inside: no reading that counts
  (§6.2), or a node running an older kran;
* (b) a host figure the charge rests on is missing: its memory pressure
  is not measured (unknown is not "not short"), or, on a host OS that
  compresses memory in RAM (macOS), `mem_compressed` is absent;
* (c) the host is short of memory: its memory pressure counts for the
  score (Linux memory PSI ≥ 10 %, macOS memorystatus pressure above 75,
  or macOS's own verdict `warn` or `critical`, `mem_pressure_level`),
  less than a tenth of its memory is available, or its available memory
  is below the owner's reserve; or (c') placed jobs would take it below
  its reserve: its available memory, less what admitted jobs will still
  take from it (jobs on the host itself: all they have not used yet;
  jobs in the runtime: their charge), is below the
  owner's reserve. Under pressure the host takes memory back
  from what is idle, a VM's memory first, and a job that touches it costs
  the host memory although the VM holds it already. The reserve is what
  absorbs everything kran does not measure; below it nothing does, so also
  a job charged with nothing waits.

Every wait reason and refusal that names a pool's free memory says which
bound left it: `<node> has 2.0 GiB free of its live memory (10.0 GiB
available, less the 8.0 GiB reserve and 3.0 GiB placed jobs have not used
yet)`, or `… free of what kran may book there (88.0 GiB, 86.0 GiB of it
booked)` (the ledger). The clauses below follow it; the examples leave it
out. The wait reason says which: `<node> has 600 MiB free (its Linux VM is
not measured from inside, so the job must fit <node> too)`, `… (<node>
does not report its memory pressure, so the job must fit it too)`, `…
(<node> does not report its compressed memory, so the job must fit it
too)`, `… (<node> is short of memory, so the job must fit it too)`, `… (jobs
placed on <node> would take it below its reserve, so the job must fit it
too)`; under
the charge itself, `<node> has 600 MiB free and its Linux VM would take
6.0 GiB more of it`, and, while the node does not read what the host holds
for the VM, `… more of it (what the VM holds is not measured: <why>)`. A
runtime that itself lacks room is named as such:
`<node>'s Linux VM has 2.1 GiB free`.

Sizing a node's VM follows from the charge. With the reading, a fully
grown VM never pushes the host below its reserve when the VM's memory, what
the machine holds besides it and the reserve, plus the VM's headroom, fit
the machine's memory; such a node keeps taking jobs as large as its VM's
room. Without it, a job of J in a fully grown VM needs J of the host's live
memory as well, so the VM, what the machine holds besides it, the reserve
and the largest job must fit together.

What this costs without the reading: free memory inside the runtime is charged to the host
even where the hypervisor keeps it backed (a VM without ballooning whose
job just ended), until the runtime's caches have grown into it; a VM that
just started is charged almost in full; and a host that keeps memory of
other programs swapped out or compressed is charged with that for as long
as it does. When those three together reach what the jobs in the runtime
still have to take, the rule gives the result of the rule before it. That
is the price of one rule for every hypervisor that does not depend on
knowing whose pages the host swapped or compressed. What kran still does
not measure (a hypervisor's own overhead, pages a host shares between
guests and must copy when written) is what the owner's reserve is for,
and why a host below it is guarded. Like every live figure the reading
has an age (§6.2): memory that became free inside the runtime after it
was taken is charged from the next reading on. Admission is decided
once: a job that was admitted keeps running when the host runs short
afterwards (kran stops no job for it); it is slowed like everything on
that host, the score carries the host's contention into the runtime
(below), and new jobs meet the guard.

**Returning a VM's memory.** A guest kernel keeps what it read as page
cache until something inside needs the memory; the host's shortage is not
the guest's, so nothing does. A hypervisor with free page reporting takes
back only what the guest frees, in free blocks of 2 MiB (the guest's
`page_reporting_order` 9), so a guest whose memory is page cache holds the
host's memory as if jobs used it. On a node whose reading says
`vm_returns_free` and whose guest has no swap, the node therefore keeps the
guest's page cache small, every minute, judged by a reading taken after its
last step: beyond a quarter of the VM's memory always, and, while the host
is short of memory by the guard's own test (c), beyond a thirty-second of
it (at least 512 MiB). A step asks the guest's kernel to reclaim what is
beyond (at least 1 GiB, 256 MiB while short, at most 8 GiB a step:
`memory.reclaim` on the guest's cgroup2 root, the kernel's own reclaim,
coldest pages first, which without swap takes page cache and slab only,
never a process's memory) and then compacts the guest's memory
(`vm.compact_memory`), so the freed pages form blocks the hypervisor takes;
while the host is short and nothing is left to reclaim, it compacts at
most every five minutes if 1 GiB or more is free inside. The step is a
one-shot container of the runner image (`kran.role=memreturn`): root of
the guest with no capability, no network, a read-only root, the guest's
`/sys/fs/cgroup` and `/proc/sys/vm` bind-mounted and nothing else; it needs
no `--privileged`, since both files are written through their owner's
permission bits. The log sums the steps up every ten minutes at most.
`[runtime.container] vm_return = "off"` turns it off. A VM that keeps
every page it touched (Virtualization.framework) gets no step: it would
cost the jobs their cache and give the host nothing. The guard does not
change: while the host is short it binds the VM, and it lets go when the
host's own verdict does.
Why (2026-11-27 17:15Z, macbook-temp, Mac of 48 GiB, krunkit VM of 35.2
GiB with free page reporting, one job): inside the VM 4.6 GiB free, 21.8
GiB `Cached` (18.5 GiB of it `Inactive(file)`); the krunkit process held 30
GB (footprint's Dirty), the Mac had 13 GB available, 3.5 of 4 GiB swap
used and 21.5 GB occupied by its compressor (much of it the guest's idle
page cache), at macOS's `warn` since 13:47Z; kran showed the VM as 0 of 11
CPUs and 0 B free, bound by the Mac. The pilot's timer in that guest
(drop the clean page cache, then compact, every ten minutes but only while
no job ran) had last acted at 10:20Z; when it did (05:41Z), the krunkit
footprint fell from 28.8 GB to 11.1 GB in 60 s and the Mac went from
`warn` to `normal` (free 50 % to 70 %, by `memory_pressure`). Waiting for
an idle VM gives nothing back on a node that is never idle; reclaiming
what is beyond a share, coldest first, does, while a job runs.

A node reports its room per pool: `NodeState.free` is the host pool
(what a native job gets), `NodeState.free_by_runtime` what a job of each
runtime with memory of its own gets now (the tightest of the bounds
above; absent for runtimes that share the host pool), and
`NodeState.runtime_guard` why, in a few words, the host gates such a job
just now (`not measured from inside`, `the host is short of memory`,
`placed jobs would take the host below its reserve`, …,
and, while what the VM holds is not measured and the host's live memory
bounds the room, `what its VM holds is not measured: <why>`; absent while
the runtime's own room decides). `kran status`, `kran top`
and the dashboard show both figures for such a node (`2.0 GiB of 64.0 GiB
mem free · Linux VM: 6 of 8 cpus, 12.0 GiB of 16.0 GiB mem free`; `kran
status` adds `(bound by the machine: <why>)` while the guard holds) and
one figure for every other node, as before. Whoever reads `kran status
--json` to decide where a container job fits reads
`free_by_runtime.container` for a node that has it; `free` is the host
pool.

Mixed versions: `inside`, `inside.vm_touched`, `inside.vm_compressed`,
`inside.vm_why`, `mem_compressed`, `mem_pressure_measured`,
`mem_pressure_level`, `free_by_runtime` and `runtime_guard` are additions
(a scheduler that does not know `mem_pressure_level` charges the VM as
without it, the more cautious answer). A scheduler that does
not know `vm_touched` charges all free memory inside as new; a node that
does not send it gets that rule from a newer scheduler; the older answer is
always the more cautious one. A scheduler that
does not know `inside` ignores it and keeps the old rule (both pools in
full); a node that does not send it, or not the host figures beside it,
is not measured, so a newer scheduler applies the guard to it. Placement (origin) and admission
(target, `Scheduler.Admit`) both decide, so the new rule takes effect for
a node when the target runs it (it measures and admits) and the origin
does too (it places); with either side older, jobs in such a runtime
wait for the host as before, never less safely. A newer target can
refuse (`busy`) what an older origin placed, where its reading from
inside shows less room than the older figure; the origin places the job
again, as for any full node (§6.1 step 6).

Scoring among admissible nodes — minimize expected completion:
`wait + sync_bytes/bandwidth + setup_estimate + duration_estimate × speed(node) × max(slowdown(node), loadContention(u))`
where `speed` is learned per (fingerprint, node) and starts from the node's
single-core benchmark ratio; `bandwidth` is measured on blob uploads (EWMA);
and `loadContention(u)` adds a convex real-load spread penalty on effective
CPU utilization `u = (max(measuredBusyCPU, observedKranCPU) + pendingCPU) / totalCPUs`
(flat `1.0` for `u ≤ 0.55`, rising smoothly via `1 + 1.5·(u−0.55)² + 3.0·max(0, u−0.85)²`
capped at `5.0`, with `pendingCPU` damping jobs within their first 20 s ramp
and in-pass placements so concurrent bursts spread proportionally across
heterogeneous peers without saturating one machine before spilling over).
Jobs start immediately whenever a feasible node fits (no speculative
deferral hoping a busy node frees up sooner).
`slowdown` is contention that free CPUs do not show (a node thrashing on
memory runs every job slower with cores idle): `1 / (1 − stall)`, stall
combined from independent sources as `1 − Π(1 − s)` and capped at 0.8 (5×).
Linux: PSI "some" avg10 — memory × 1.0, CPU × 0.1, I/O × 0.5 (with one
busy disk "some task waited" overstates what a new job waits);
swap ≥ 90% used while memory is tight (memory PSI ≥ 10 or < 10% available)
adds 0.2; without PSI, the run queue: `1 + 0.05 × (load1/cpus − 1)²` times
as long. macOS: the run queue the same way, and memory pressure (100 −
memorystatus level) above 75 scaled to at most 0.6; swap is not used (it
grows on demand). A Linux VM's container runtime takes the host's slowdown
plus its own CPU saturation.
CPU contention counts for what it was measured to cost, not for the share of
a core each thread gets: a command's usual time (§6.6) already holds the load
its machine usually has, and macOS counts a VM's threads in its run queue. On
a recorded week (35,000 runs, each against the same command's usual time on
the same machine) jobs on Macs with 1.5 to 2 threads per core ran 1.03 times
as long, 2 to 2.5 1.09, 2.5 to 3 1.16, 3 to 4 1.34; on Linux with a CPU
"some" under 75% 1.03, above it 1.12. (Until 2026-12-22 the run queue counted
as `load1/cpus` times as long and CPU "some" × 0.5: 73 to 86% of the
placements on the MacBooks were scored two to three times too slow.)
Reasons name a slowdown of 1.2× or more: "mac (Linux container): 15.8
CPUs free, est. 1m3s vs 2m32s here (slowed ~2.5x by memory pressure 40%,
full swap)".
Tie-break: between remote peers within 3% expected completion, prefer lower
effective utilization, then lower load, then a deterministic per-(jobID,
node) FNV-64a hash (preventing independent origins from thundering-herding
onto the alphabetically first peer); otherwise origin first, then native
over container, then lowest load. Jobs with estimated duration under
5 s or sync cost greater than estimated savings prefer local when the
origin can start them immediately (using the relaxed `fitsShort` CPU
allowance); if the origin cannot start them (e.g. below reserve or held
room), they spill over to free remote peers instead of stalling locally.
Another node wins over a fitting origin only when it finishes at least 5%
(and 1 s) sooner. Only a measured duration (the command's own runs, or its
repository's family) makes a job that short: a family default never does
(unknown is not short, §6.6). A short job needs only memory on the origin
(its CPUs may be overcommitted twice), except a job the origin holds room
back from (§6.12): it must fit beside the held room by the ordinary rule.

**Relieving a busy origin.** The score asks only which node finishes this
job first, so a busy origin keeps jobs another node runs about as fast, and
everything else on the origin (sessions, servers, commands started without
kran) pays. While the origin is busy, a *check* of at least 30 s (estimated)
may therefore go to a node where it is expected to take up to 25% longer,
scaled by how busy the origin is: busy = max(stall / 0.25, (CPUs in use −
60%) / 30%), clamped to 0–1, from the slowdown above and the origin's CPUs
in use by kran jobs and other load. A check is a command whose result is
its output and exit code (`Estimate.ResultOnly`): `go test`/`vet`,
`go build ./...`, vitest, jest, pytest, `tsc --noEmit`, eslint, cargo
test/check/clippy, test and type-check package scripts, with `cd`, `grep`,
`tail`, `pnpm install --frozen-lockfile` and the like around them. A
redirection into a file, a writing flag (`--fix`, `--write`, `-u`,
`-update`, `-o`, `-c`, coverage and profile outputs) or any other command
makes it not a check: files a remote run writes stay there, so only checks
may move for the origin's sake. The job takes only spare room: after it,
the node keeps half of its CPUs and memory (of its Linux VM for a
container job) free for jobs that must run there, such as a pinned or
`--remote` job. Never for `--local`, `--node`, origin-only or GPU jobs. The
reason says so: "mac (Linux container): 12 CPUs free, est. 5m50s vs 5m
here; server is busy (I/O pressure 46%): relieving it is worth up to 12%
longer".

A job's record keeps the placement rationale in `place_reason`. Its
`reason` is the wait reason while queued, may name the transient phase
while syncing, in setup or reconnecting, and returns to the placement
rationale once the command runs; a finished job's `reason` is why it
failed when kran knows (infra error, memory cap, cancel), else the
placement rationale (`kran jobs --why`).

Queue: per-owner FIFO, owners served round-robin (weighted by priority:
high 4, normal 2, low 1). Interactive (tty) jobs default to `high`. Every
queued job carries a live `reason`. A temporary cache pause is listed
before other temporary exclusions when another machine lacks room.
The dashboard shows cache pauses, low VM disk space and full repository
slots alongside host resources. Its machine details separate the initial
request, current booking and measured use. No job waits behind a job that cannot be
admitted anywhere (no head-of-line blocking). Starvation guard: a job queued
> 2 min goes first and holds its best node: later jobs see the room it
needs as taken ("server is held for a job that goes before it"; its own
reason ends "next in line on server"). Among such jobs the one that waited
longest goes first, and one of high priority counts as having waited ten
minutes longer than it did: its turn comes before the others that came up to
ten minutes before it, and after every one that waited longer. That bounds the
order, not the wait: a job whose turn it is may still find no room while higher
ones that need less do (below). By age alone the weight above ended after two minutes, and on a
full fleet, where every job waits longer than that, high meant nothing.

* *Only where it can start.* A job holds a machine only if it could start
  there with nothing but the jobs running there gone. While no kran job
  runs there this is exact: a job that does not fit then is kept out by
  something no job's end gives back (the owner's programs, the containers
  jobs left running), so it holds nothing; it is
  judged so from 30 s after the last job there ended (or the daemon started
  and first heard of the machine), with a reading at
  least 10 s younger than the last one before that end (a job's memory is
  in the live figure until the next reading). While jobs run there, what they give back is an
  estimate: the live memory plus what the running jobs are booked at (of
  other origins' jobs what the node says they use) and what the containers
  a running job created are counted at. A job that fits by it may hold. One that does not is judged by the
  room the machine had when it was last seen empty (the same 30 s and
  reading; kept per runtime for 20 min, since what else used the machine
  then may be gone): larger than that room
  too, it holds nothing; otherwise, or where the machine was not seen empty
  in that time, it may hold, since the estimate may miss what a running job's own
  programs give back, and the machine running empty for it settles the
  question (at most once in 20 min, for a job that never fits there). In the 30 s after the last job's end the last estimate stands. A
  job that may not run on lent memory counts its ask. A first run booked at its family's typical need counts the cap
  floor it starts with (§6.6). Holding nothing costs a job no place: it is
  still tried first, starts as soon as it fits, and holds again as soon as
  it could start. Its reason says so: `…; not next in line on mac: it
  could not start there with nothing else running (11 CPUs, 7.9 GiB)`.
  A job larger than any node keeps its rule (it starts alone on an empty
  machine, so it can start). Measured on 2026-11-25: three low-priority
  jobs asking 8.0 GiB waited up to 1 h 51 min for a machine whose VM could
  book 7.9 GiB, and every other job waited behind one that could not start,
  with nothing running there.
* *Never against a higher priority.* A hold counts only for jobs of its own
  priority or a lower one: a job of a higher priority is judged as if it
  were not there, may take the room, and, starving itself, takes over the
  hold. So too when another origin's job asks this node (`Admit`): its
  priority decides whether this node's hold counts against it. A job whose
  hold was taken over looks for another machine to hold at once. Among jobs
  of one priority the one that waited longest holds, as before, and a
  starving low-priority job that fits is still tried, and started, before
  a younger job of a higher priority (of high priority: one more than ten
  minutes younger). A job of a lower priority that never
  fits beside the higher ones has no bound on its wait (also normal beside
  high, the default of a terminal's jobs).

**Backfill**: a later job still starts
on a held node when that cannot delay the held job by the estimates: it
fits beside the running jobs with the hold left out, and either ends (sync,
setup and run) before the held job can start, the earliest time enough
running jobs end as estimated (an overdue job counts as ending in 5 s), or
fits in the room left beside the held job once that one starts, so it never
takes what the held job waits for (CPUs: at most `free − held / 1.25`,
compared without the overcommit factor, since the held job gets that factor
when it starts). With no known end that frees enough (non-kran load, jobs
of other origins, a job larger than any node, which holds the whole node)
the held job's start is unknown: then only the second rule applies, and
nothing passes it by ending first, with one exception: a held job whose
memory is more than the machine's runtime could have offered kran in the
last hour (the most it could book: free room plus what kran's own jobs give
back, kept in five-minute slots, trusted after ten minutes of watching) is
not plausibly next, and a job that fits beside it passes it. It keeps its
hold, and binds again as soon as the machine shows the room. Its waiting
reason then says "needs 12.0 GiB; macbook-main has had at most 9.6 GiB free
in the last hour", so the caller can pin it elsewhere. A job pinned to a
machine (`-n`) that asks for more than the machine can ever offer (its VM or
its memory less the reserve) is refused at submit: "needs 100.0 GiB, but
there can never offer more than 56.0 GiB"; an unpinned job larger than any
node still runs alone on the largest. Its placement
reason is its own; the daemon log says it went ahead of which job and why.
**Aging bound**: once the held job would fit if the jobs that passed it by
ending first were gone, no job passes it any more except into room it does
not need; from then on only fewer jobs stand in its way, so it starts at the
latest when those end, however late their estimates were and however many
small jobs keep coming. A queued job is placed again on every
scheduler tick: a failed start excludes the node for that job only for a
bounded backoff (§6.1 step 6), never for the rest of the job's life. Jobs
other origins offer this node (`Admit`) do not pass a hold of their own
priority or a higher one.

### 6.4 Owner detection (CLI)

Walk the process ancestry: first ancestor whose executable/argv matches
`claude`, `codex`, `2code`, `cursor`, `code` → `{kind, id: pid, name}`; use
`$CLAUDE_SESSION_ID` / `$CODEX_SESSION_ID` / `$KRAN_OWNER` when present.
Otherwise `{kind:"human", name:$USER@tty}`. CI when `$CI` set.

### 6.5 Environment forwarding (CLI)

Forward all env vars **except**: host-specific (`PATH`, `HOME`, `USER`,
`LOGNAME`, `SHELL`, `PWD`, `OLDPWD`, `TMPDIR`, `TMP`, `TEMP`, `XDG_*`,
`SSH_*`, `DISPLAY`, `WAYLAND_*`, `DBUS_*`, `TERM_PROGRAM*`, `GOROOT`,
`GOPATH`, `GOCACHE`, `GOMODCACHE`, `GOTOOLCHAIN`, `NVM_*`, `PNPM_HOME`,
`npm_config_cache`, `*_SOCK`, `*_SOCKET`, `LD_*`, `DYLD_*`, `KRAN_*` except
`KRAN_OWNER`) and secrets (name matches `/(TOKEN|SECRET|PASSWORD|PASSWD|
PASSPHRASE|PRIVATE|CREDENTIAL|API_KEY|APIKEY|ACCESS_KEY|(^|_)AUTH(_|$))/i`;
or it names key material, `/(^|_)(KEY|KEK|P12|PEM|CERT)(_|$)/i`: one of
those words as a whole element of the name, between underscores or at an
end (`SIGNING_KEY_B64`, `BACKUP_KEK`, `CLIENT_CERT`; not `MONKEY` or
`KEYBOARD_LAYOUT`); or it is git's configuration in the environment,
`GIT_CONFIG_COUNT`, `GIT_CONFIG_KEY_<n>`, `GIT_CONFIG_VALUE_<n>` and
`GIT_CONFIG_PARAMETERS`, dropped together because a count without its pairs
makes every git command fail; or `AWS_*`, `GH_*`, `GITHUB_*`,
`ANTHROPIC_*`, `OPENAI_*`; or the value is a URL with a password,
`scheme://user:pass@…`) unless listed in `.kran.toml env.forward` or
`--env NAME`. When the job is placed on another machine, `kran run` names
the variables it kept home this way, once, in one line on stderr, names
only, never a value (`kran: not forwarded to mac, names that look like
secrets: AWS_SECRET_ACCESS_KEY, SIGNING_KEY_B64 (forward one with --env
NAME)`; at most 12 names, then "and N more"; `-q` silences it; with
`--json-events` it is the event `{"kran":"env_dropped","names":[…],"node":…}`).
Host-specific names are not listed. Like every line of kran's own it
starts with `kran: ` on stderr, so a caller that counts the job's output
lines leaves out the lines with that prefix (or reads `--json-events`). A
secret forwarded by `.kran.toml` is named (never its value) in one line on
stderr. `TERM`, `COLORTERM`, `NO_COLOR`,
`FORCE_COLOR`, `CI`, `LANG`, `LC_*` (unless the name looks like a secret),
`TZ` are forwarded. The target sets
`PATH` (runtime default + toolchains), `HOME` (native: real; container: the
origin's home path, §6.8), `USER`/`LOGNAME`, `TMPDIR` (per job),
`GOCACHE`/`GOMODCACHE`/`npm_config_store_dir` (node-shared caches),
`KRAN_JOB_ID`, `KRAN_NODE`, `KRAN_ORIGIN`, `KRAN_ORIGIN_ROOT`.
The origin daemon adds `origin_env` to every job it submits: its user name,
home directory, time zone (IANA name) and native toolchain versions.

**The target's allow-list (`accept.env_allow`).** A machine may name the
forwarded variables it lets into other machines' jobs: exact names, or
prefixes ending in `*` (`["GOFLAGS", "LK_*"]`). Every other forwarded name
is dropped on that machine at `job.start`, before anything of the job is
written there, whatever the origin's filter let through (`.kran.toml
env.forward`, `--env` and `env.set` included). Always kept: kran's own
(`KRAN_*`, such as `KRAN_OWNER` and `KRAN_ATTEMPT`) and the names every
client forwards (`TERM`, `COLORTERM`, `NO_COLOR`, `FORCE_COLOR`, `CI`,
`LANG`, `LC_*`, `TZ`); the variables the target sets itself (above) are
not forwarded ones. The machine's log names the dropped names, its answer
to `job.start` carries them (`env_dropped`, names only), and the origin
tells the client on one stderr line: `kran: <node> lets in only the
forwarded variables its accept.env_allow lists; the job runs there without
A, B`. An older origin ignores the field: the names are dropped all the
same, without the line. An empty list (the default) keeps every forwarded
name. `kran status` shows the machine as `… lets in only allow-listed
forwarded variables (accept.env_allow)`. It is not a placement rule: it
refuses no job.

### 6.6 Estimates (`internal/estimate`)

Fingerprint = sha256(repo ID + normalized argv) where normalization drops
values that vary per run (`-count=N` kept, `-run REGEX` kept, temp paths and
numbers > 6 digits replaced). Per fingerprint store EWMA of cpu-seconds,
wall seconds, peak memory (last 20 runs).

**How the machines compare** (`speed.go`). A run's time is modelled as
ln(wall) = what the command needs + how slow the machine is. Every machine
has one offset, learned whenever a command that ran on another machine runs
on it: the error against what the command's runs elsewhere say, clamped to
×4 (a hung run says little about a machine), moves it by 1/(n + 2), at least
0.003, from the CPU benchmark's ratio (worth 2 comparisons; nothing where
there is no benchmark). Any two machines teach. A ratio to the origin alone,
as until 2026-12-22, learned nothing from most jobs: on a recorded week 95%
of the jobs sent elsewhere were commands the origin had never run. A
command's duration is the EWMA of its runs with the machines' offsets taken
out; its own runs on a machine correct what the offsets say there (k runs
count k/(k + 4)). The offsets are kept in the store's KV
(`estimate.node_speed.v2`); a kran that has none yet learns them at its
first start from the runs on record. Replayed over that week, the expected
run on the machine the job went to was off by ×1.32 in the median (×1.47
before) and ×1.44 on the machine worst judged (×2.01), without the load
penalty of §6.3. One offset per machine is enough: offsets per command
family changed nothing.

The fingerprint's memory estimate follows the repo-family
rule below: the largest peak (p90 from 10 runs) × 1.25, at least 0.6 × the
largest, and the estimate it replaces (repo family, else family default)
blended in, raising only, worth 5 runs (the record showed a p90 without
headroom booking a 12.9 GiB peak with 13.4 GiB, and a single 0.1 GiB run
booking a 3.1 GiB job with 0.1 GiB). Booking a little high delays the
next job; booking low starts it beside too much and, where kran caps it,
lowers its cap. Unknown job defaults: by command family (`go test`: cpu = min(8,
cores), mem 4 GiB; `go build`/`go vet`: 4/2 GiB; `next build`: 4/6 GiB;
`vitest`/`jest`: 4/4 GiB; `tsc`: 2/3 GiB; `pytest`: 2/2 GiB; `docker build`:
4/4 GiB; `cargo`: 8/4 GiB; other: 1/1 GiB). A command of family other
with no history at all (a wrapper script, mostly) is estimated to run 10
minutes, not seconds: unknown is not short. Every rule that asks whether
a job is short (the short-job rule, passing a held job first, the wait
estimates) would otherwise treat a 40-minute script as a 3-second one;
its first run teaches its real duration.

Between the two sits a learned **repo-family tier**: agents rarely repeat a
command exactly, but "go test in this repo" has plenty of history. Per (repo
ID, family; `-race` is its own variant of `go test`/`go build`, and so is
`-run` of `go test`, which falls back to the unfiltered group until it has
runs of its own) the last 24 runs are kept (at most 64 groups, least recently
updated dropped, persisted in the store's KV). From 3 runs on, each quantity
replaces the family default, blended with it in log space (the default
counts as 2 runs for duration/CPU; for memory the repo-family tier blends
with weight 2 for 3 ≤ n < 6 and 0 for n ≥ 6, while the per-command tier
uses stepped weights 3 for n < 3, 1.5 for 3 ≤ n < 6, and 0 for n ≥ 6):
* duration: geometric mean of the runs with the outer 10% clamped (median
  below 5): run times of a group spread over orders of magnitude, and their
  plain mean was 1.5 times the median first run;
* cpu: that mean of cpu-seconds/wall × 1.5, at most 1.2 × the most any run
  used, at least 0.5; a container run capped at ≥ 1 CPU that used ≥ 92% of
  its CPU limit and not more than 102% of it (a `--cpus` cap,
  `accept.cpu_cap = "ask"`) counts as 1.35 × its use, so a low allocation
  can grow without ratcheting under elastic sharing; one that used more ran
  without a cap of its own (the CPU pool, §6.8) and counts as its use;
* memory, for a command without runs of its own: what the family's runs
  typically needed, the median peak × 1.5 (the family default blended in
  with weight 2 for 3 ≤ n < 6 and 0 for n ≥ 6, raising only, so lightweight
  commands are not permanently pulled up toward static 4–6 GiB priors). A family is a coarse bucket of different commands; its
  high mark is one outlier (a docs build among wrapped scripts) and booked
  every new command after it. On the record of first runs the median ×
  1.5 booked 1.1 to 1.3 times their mean peak (the high mark: 2.6 to 3.8
  times). Its cap is twice its booking and at least 8 GiB, but never more
  than what the runtime has free at its start (§6.8), so such a job
  (`Estimate.typical`: no runs of its own, no `--mem`) is placed only where
  the runtime's free memory, its measured available memory less the owner's
  reserve (not less what other jobs booked), also holds its calibrated
  admission cap floor
  (`min(max(2 × booking, min(4 GiB, capMem/2)), capMem)`); elsewhere it waits
  with `<node> has 3.0 GiB free (less its reserve), and a first run booked
  at its family's typical 2.0 GiB starts only where its memory cap of 4.0
  GiB is free`. A native job on Linux (no cap of its own in kran.slice) and
  a job with `--mem` (whose cap is at least its flag) are not bound so. The
  origin decides it; a node of any version books the alloc it is sent;
* memory, as the prior a command's own runs are blended with (the family's
  largest peak, p90 from 10 runs, × 1.25, at least 0.6 × the largest peak,
  blended upward with the family default at weight 2 for 3 ≤ n < 6 and 0
  for n ≥ 6; the command's own runs then blend upward with that prior using
  stepped weights 3 for n < 3, 1.5 for 3 ≤ n < 6, and 0 once the command
  reaches 6 runs; §6.3; an estimate never caps a job, §6.8).

Which runs teach what: successful runs everything; failed runs memory, and
duration/cpu only when they ran at least half the expected duration (the
best estimate available: fingerprint, then repo-family, then default) —
and, for the repo-family tier, at most 4 × its usual duration (a hang);
canceled and lost runs only memory, at most.

The learned need a job is booked at from its admission where memory is
lent (§6.3, `Estimate.learned_mem`) follows the same rule for a command's
own runs and for its family's in its repository: the largest peak, p90
from 10 runs, × 1.25, at least 0.6 × the largest. Backtested on the
record, the command tier booked 64 % beyond the peaks and missed 3.9 % of
runs (a lower quantile: 52 % and 8 %); the family's high mark over 24
different commands booked 3.2 times their peaks, p90 2.7 times at the
same 3.9 % of misses. A miss costs nobody anything: the booking grows at
the next reading and the cap comes from the ask. A wrapper without three
runs of its own gets no learned need from the repository's other
wrappers as a whole (below): they are no word about this command. Where
the command's curve family has a use curve by age (§6.3), its first entry
takes the learned need's place at admission, and its entry at the job's
age (at least the run's own peak × 1.25) the place of the peak rule after
it.

Family "other" (a command kran does not know, most often a wrapper:
`bash scripts/check.sh`, `make lint`, `./run.sh`) has repo tiers too: one
per wrapper, keyed by the program and the script it runs (`other:bash
check.sh`; a `--sh` string by its first command), falling back to the
repository's "other" group as a whole until the wrapper has runs of its
own. So "this script in this repo" learns like any family, and an unknown
wrapper starts from what this repository's other wrappers needed, not
from the constant 1 CPU / 1 GiB.

**Measure, do not declare.** A caller's `--cpus`/`--mem` (or a rule's) is
a *ceiling*, not the booking, once kran has measured anything for the
job: its own runs, else its own repo-family tier (3 runs or more: for a
known family the family's runs in the repository, for a wrapper its own
wrapper's, `other:<wrapper>`). The repository's whole `other` group,
which an unknown wrapper starts from, informs only a job without a flag:
for a wrapper that has never run, the caller's flag is the only word about
that command, and it is booked. The job is
then booked at that measured estimate, capped by the flag, CPUs and
memory each on its own; with nothing measured, the flag is booked as
before. In the record, 119 of 126 jobs gave a flag and so were booked
from it without any measurement: 233 GiB and 138 CPUs asked by 39
finished jobs whose peaks were 117 GiB and who used 37 CPUs. The flag
keeps every other meaning: the memory cap (§6.8) and the container's
`--cpus` are derived from it, never lower than before; `--node`,
`--local` and the rest are untouched. `Estimate.Source` says both
(`learned, capped by flag`, `repo:go-test, capped by flag`); `Job.alloc`
is the booking, `spec.req` keeps the flag. Flagged runs teach the
estimator like any other run. A node says it books this way
(`NodeState.measured_booking`); on a node that does not (older), whose
cap would come from the booking, the job is placed and booked at its flag
as before, so its cap there never drops.

A caller who knows a run will need more than its history says (another
package set, a gate run with a new suite) books the flag with
`kran run --firm` (or a rule's `firm = true`): with `--cpus`/`--mem` or a
rule's figures, the flag is booked, whatever was measured (`Estimate.source`
`flag, firm`); without them `--firm` only keeps the job from lending (§6.3). A machine turns
measured booking off with `accept.measured_booking = false` (default on):
it then says `measured_booking: false`, and every scheduler, its own
included, books flagged jobs there at their flags, as before.

Explicit flags and rules set what they give (`--cpus`, `--mem`) as
above; everything else still comes from history and defaults.
`Estimate.Source` says where cpu/mem came from (`learned`, `repo:<family>`,
`family:<family>`, `flag`, `rule`, or a measured source `capped by flag`), `duration_source` where the duration
came from, `repo_samples` how many runs a `repo:` estimate rests on.
Usage is measured per job: Linux cgroup (`memory.peak`, `cpu.stat`),
container (Docker's stats sampling / cgroup), macOS (1 s sampling of the
process tree RSS + CPU time; every 200 ms when the job has a memory cap,
which macOS can only enforce this way: a spike shorter than a sample can
pass, anything that holds the memory is stopped). A job's need
(`Usage.peak_mem`, what estimates and asks are learned from) is the most
its samples showed of memory the kernel cannot take back (§6.3: page
cache left out) where a sample told page cache apart (a container whose
engine reports the file LRUs, a cgroup with file pages); elsewhere (a
macOS process tree) it stays the exact peak as before; the most it held with
page cache (`memory.peak`, the `docker stats` figure) stays beside it in
`peak_mem_cache` as evidence and still judges whether a job ended at its
own cap. A job too short for a sample reports the figure with page
cache, as an older target does.

### 6.7 Workspace sync (`internal/workspace` + `internal/execenv`)

* Repo ID = sha256(first root commit hash + normalized origin remote URL); no
  git → sha256(abs path + hostname). All worktrees of a repo share an ID, so
  targets share blobs and slots across worktrees.
* File set = `git ls-files -z --cached --others --exclude-standard` +
  `sync.include` − `sync.exclude` − hard excludes (`.git/`, `node_modules/`,
  `.env`, `.env.*` except `.example/.sample/.template`, `*.pem`, `*.key`,
  `*.p12`, `*.pfx`, `id_*` keys, `.kran/`). Submodules: their files included.
  Symlinks preserved as symlinks (never followed out of the workspace).
  Without git: walk with the same hard excludes + `.gitignore` parsing
  (the files from the workspace root down; never `.git/info/exclude` or the
  global excludes).
* **When a directory is a plain one.** `git rev-parse` finds the work tree,
  under the listing's bounds below (on no progress, not on total time). When
  it fails, the directory is a plain workspace **only if no repository is
  claimed there**: no `.git` (directory, file or link, valid or not) at or
  above it, and no `GIT_DIR`; a `.git` that cannot be looked at counts as
  there. Otherwise, whatever git said (too slow, "dubious ownership", no
  git binary, "not a git repository" for a `.git` file whose repository is
  gone, an answer that names no work tree), there is no workspace: `kran
  run` ends with 125, naming the directory, the claim and git's message,
  "nothing was synced and nothing ran", also with `--local`. A plain walk
  below a repository's root would ship files git ignores: until 2026-12-01
  every `rev-parse` failure, a 10 s time-out included, made a git
  subdirectory a plain workspace.
* **The origin checks again.** Before it scans a job marked plain (the first
  scan, a rescan during sync, a job stored before an upgrade, whatever `kran
  run` submitted it) the daemon refuses one with a `.git` at or above its
  root (resolved of links; a `.git` it cannot look at counts), before
  anything is listed and in the client's words ("… says this is a git
  repository, but git could not read it: … nothing was synced and nothing
  ran"), adding that an older `kran run` than the daemon should be upgraded
  (a job does not say which kran submitted it). The job ends with 125:
  no other node, and not here either. The daemon does not look at `GIT_DIR`,
  which is the submitter's environment. A local job is never scanned.
* Listing bounds: a scan that is slow is not a failed scan. A listing (`git
  ls-files`, per work tree and submodule), like the `rev-parse` that finds the
  work tree, is
  given up only when git showed **no sign of progress for 5 minutes** or
  **was not done after 20 minutes** (until 2026-12-01 a fixed 60 s: on an
  origin whose disk answered small reads at 18 to 46 ms, jobs that had
  waited up to 51 minutes for room ended with 125). Progress is output, and
  on Linux also CPU time or a context switch of git's process, because `git
  ls-files --others` prints nothing while it walks the tree for untracked
  files; elsewhere output is the only sign, and 5 minutes is all that walk
  has. The ceiling is twice the longest waits a job's start otherwise has
  (10 minutes, `HandoverTTL` and `SyncRetryWait`). The error names the
  workspace (and the submodule), the time waited and the paths listed so
  far; as a job's failed start it adds that this start never asked the node to
  run the command, so it ran nothing: every scan precedes the start's
  `job.start`. It claims nothing about the job as a whole (a node says that
  the job already runs there only at admission, after the scan); a job kran
  starts again (§6.1 step 8) adds that an earlier attempt had been started. **No other node is tried**: it would scan the
  same disk again, for up to these bounds. The job runs here (it waits for
  room like any job), or, where its flags forbid that (`--remote`,
  `--no-fallback`, a pin to another node, a need this machine never meets),
  it ends as after any failed start with no node left: kran's 125 (§11), or
  for a pin alone `kran run` runs it itself. Nothing is counted against the
  node or the tree.
  The CLI's one-path check (is the program this command runs synced at
  all?) has 60 s for each path it checks: it only decides whether a job must
  stay here, and a check given up counts the path as synced. It checks
  each command's program and, for a shell or Python, the script it runs, so
  a `kran run` (a `--sh` string has many commands) may wait that long once
  for each such path in the workspace.
* Scans at a time: every job placed on another machine scans its tree, and
  unbounded those scans read one disk at once (2026-12-01: the daemon was
  the largest reader of an origin's saturated disk). The origin runs **4
  scans at a time** (`submit.scans_at_once`, §5), oldest request first, and
  **one of a tree** (root, repository ID, includes, excludes). A request joins
  only a scan that has **not started**: requests made while a tree is being scanned wait together
  for one scan after it, so a manifest is never older than the request it
  answers, and a file changed before a job asked is in it. A job's rescan
  during sync (§6.1 step 6b) waits for no slot, because the target holds
  room for it. A scan that has run 5 minutes stops counting against both
  bounds, so a stuck one cannot stop every job. A scan nobody waits for any
  more is canceled, or dropped before it starts. The job's waiting line
  ("scanning the working tree") covers the wait for a slot too.
* `kran scan --explain [dir]` (hidden) times the listing, the includes and
  the stats of one scan here and counts their paths; it asks no daemon and
  writes no hash cache.
* No listing is reused between scans: git's index and HEAD do not change
  when a file is edited or created, so without a change feed (a file system
  monitor, which kran does not require) every scan lists the tree and stats
  every file; what an unchanged file saves is its hash.
* Manifest entry: path, mode, size, mtime (ns), sha256 (hash cache keyed by
  dev+inode+size+mtime+ctime in a per-worktree cache file, so a re-scan of an unchanged 30k-file
  repo is < 300 ms).
* Target: `blobs/<sha[:2]>/<sha>` content-addressed store (shared by all
  repos), `slots/<repoID>/<n>/` working dirs. A job takes a free slot of its
  repo (preferring the slot last used by the same worktree, then any free,
  else creates one while the repo has fewer than the node's slots per
  repository, else waits). Slot update
  is in place: write changed files via temp+rename (from blob store: clone
  `clonefile` on APFS / `FICLONE` where supported / copy), delete files not in
  the manifest, except dependency and cache dirs that setup or the tools
  maintain themselves (`keep`, default: `node_modules/`, `.next/cache/`,
  `target/`, `.venv/`, `.turbo/`, `.pnpm-store/`). Then set modes + mtimes.
  A file whose size and mtime (ns) already match is kept, unless the
  slot's last committed manifest has another hash for it (or lacks it): a
  slot that passes from one worktree to another may hold a file of the
  same size and time with other content (trees copied with their times,
  pinned mtimes). That costs two passes over the manifest's entries per
  sync, a few milliseconds for 30k files, and no file read. When that
  manifest is not known (after a restart) and another worktree held the
  slot last, the matching files are hashed once.
* Each acquisition of a slot has its own number (`SlotRef.gen`): a ref of
  an earlier one (its slot released meanwhile, e.g. by the reaper after
  30 minutes unused, and acquired again) acts on nothing, so a late
  commit, start or release never touches the next holder's slot. A ref
  without one (an older node) and a slot re-established after a restart
  are taken as before.
* **Slots per repository follow the machine.** A node may hold
  `accept.slots_per_repo` slots of one repository per location (its own
  disk; the Docker volume on macOS); 0, the default, means `max(8, CPUs)`
  (4 was a constant before, then `max(4, CPUs/2)`: a 28-CPU
  machine ran at most four jobs of one repository at 24 % CPU busy while
  jobs of that repository waited). A slot costs disk: the repository's
  files, cloned from the blob store where the file system can
  (`clonefile`/`FICLONE`, else copied), plus what its setup installs
  (`node_modules`, `.venv`) and the build caches kept in it. So beyond 4
  slots a new one is made only while the disk it lives on keeps its
  reserve (§6.2) free — and on macOS sparse VM disks, also keeps the host
  volume above `proto.VMHostDiskFloor` (30 GiB) — after it and after every
  slot not on the disk's last reading yet: each slot made and not filled
  yet, and, where the disk was read before now (the Docker disk, every few
  minutes), each slot made after that reading. Each counts as large as its
  repository's files (the largest manifest synced into one of its slots,
  persisted in `slot.json` as `last_bytes` across daemon restarts); while
  that is not known (a repository never filled here yet) the repository
  gets no more than 4. This is a
  lower estimate of a slot: what setup installs and the build caches kept
  in it are not counted, which the reserve has to cover; below that the
  repository keeps the slots it has. A new slot is seeded from the blob store,
  which already holds every file of the repository after its first sync
  there: nothing but the manifest crosses the link, and the setup step
  runs once for that slot. (Copying a warm sibling with its installed
  dependencies would also save the setup; not done: a sibling in use may
  be mid-write.) A job reuses the free slot its worktree used last, then
  the free slot used most recently, so a new slot is made only when more
  jobs of the repository run at once than ever before; the reaper deletes
  slots beyond the first 4 that nobody used for a day (the first 4 after
  3 days, as before), and idle slots first whenever the disk keeps less
  than its reserve (§6.2). A slot the reaper deletes stays in the pool,
  never handed out, its index taken, until its files are gone (a
  deletion that fails gives it back). A node reports its slots (`NodeState.slots`:
  slots per repository, per repository and location how many exist and
  how many are in use, and where no new slot can be made now) and each
  runtime where its jobs' slots live (`Runtime.slot_loc`).
* **A slot is a resource the scheduler counts.** A remote candidate whose
  node has no free slot for the job's repository in that runtime's
  location (in use: the node's report, or this scheduler's own
  placements there if more) is not chosen; the job waits elsewhere or in
  the queue with `all 4 workspace slots of this repository on mac are in
  use`, and the node's own admission refuses it (`busy`) the same way.
  A placed job that still finds no free slot within `SlotWait` (60 s; the
  target answers code `slots_busy`, an older target `slot` with "no free
  workspace slot") goes back to the queue like a job refused as busy: it
  is never failed for that alone, also with `--remote` or `--node`.
  A sync step (`slot.acquire`, `slot.diff` with its blobs, `slot.commit`)
  that runs out its own deadline (`PrestartTimeout`; typed where it
  arises, only while the job itself is not canceled) is a busy node too,
  not a broken one: measured 2026-11-24 on mariuspc (WSL disk at about 60 %
  I/O pressure, 12.6 ms per write), three jobs pinned with `-n mariuspc`
  ended 125 on `slot.commit`/`slot.diff` deadlines. A job that may run only
  there (`--node`, `--remote`, `--no-fallback`) waits ("waiting: ...") and
  starts there again after a pause that doubles from 1 s to 20 s, for at
  most 10 minutes in all (`SyncRetryWait`; the steps and the pauses count,
  not the time the job sat queued, and the count starts again when the job
  is started again after an eviction or a lost node); then it ends `infra_error` as
  before, the reason naming the attempts ("gave up after N attempts over
  ..."). Any other job goes to another node; the node never counts a
  deadline as a failure toward its circuit breaker. A step that still runs
  on the node when the origin's deadline closes it (a commit on a slow
  disk) keeps the reservation, canceled, until it ends; an admission
  meanwhile answers `busy` and the job asks again. A refusal, a digest
  mismatch, a full disk or the job's own setup still fail as before.
  Mixed versions: a node that does not report slots (older) keeps its 4
  and the scheduler does not count them; a job that then finds them all
  in use waits in the queue as above (a newer origin) or, from an older
  origin, fails over as before.
* Unchanged syncs are cheap (30k files: well under a second): the target
  scans the slot once per sync (directories listed in parallel, only
  manifest paths stat'ed) and, when its blob store already holds every
  file the slot lacks, updates the slot during `slot.diff` and answers
  `committed` (the origin then skips `slot.commit`). Slots in the Docker
  volume take one sync-helper run for that (`docker exec`, op `sync`).
  The manifest travels in a compact binary encoding (`proto.EncodeManifest`;
  its SHA-256 names it), and once the target holds the manifest this
  origin last synced from the same worktree, only as a delta against it,
  or not at all when unchanged (§8.3).
* Container runtime: the slot is mounted into the job container **at the
  origin's absolute path**, so absolute paths in tests behave identically.
  It lives in Docker volume `kran-slots` (volume subpath mount, written by
  the sync helper) where Docker runs in a VM (macOS) and where the Docker
  daemon is rootless (Linux): a rootless daemon's user namespace maps the
  job's uid to a subordinate uid of the host, so a host directory of the
  node's account is not the job's to write. With a rootful daemon on Linux
  it is a host directory (bind mount). Native
  runtime uses the slot path and exports `KRAN_ORIGIN_ROOT`.
* Setup: key = sha256 of setup key files (default auto-detected:
  `pnpm-lock.yaml` → `pnpm install --frozen-lockfile --prefer-offline`,
  `package-lock.json` → `npm ci`, `yarn.lock` → `yarn install --immutable`,
  `bun.lockb|bun.lock` → `bun install --frozen-lockfile`, `uv.lock` → `uv sync
  --frozen`, `poetry.lock` → `poetry install`, `go.sum` → `go mod download
  && { go list -m all >/dev/null || true; }` only if the command is a go
  command, `Cargo.lock` → none). Runs only when the command needs it
  (heuristic on argv: node tools for JS lockfiles, etc.) and the key changed
  for that slot; the Go step runs before every Go job (`SetupSpec.always`):
  Go's module cache is the node's, shared by its slots and trimmed by whole
  module versions, so a slot's key says nothing about it (2026-11-26: jobs
  found "module cache does not hold the module graph" in a wall that lists
  the module graph offline). `go list -m all` fetches the `.info` and `.mod`
  of every module of the graph that `go mod download` leaves out; its
  failure alone fails no job (a vendored tree cannot compute "all"). With a
  warm cache the step takes about a second, plus the wait for the next
  heartbeat (2 s at most), and in a container runtime the start of its
  setup container (0.5 to 2 s more in a Mac's VM). A target treats a
  `go mod download` sent by an older origin the same way. Output streamed
  as phase `setup`.
* **Go module preflight.** The step above is the auto-detected setup: a
  project's own setup (`.kran.toml` `[setup]`, sent in the spec) replaces
  it, it needs a root `go.sum`, and it fills with the job's `GOPROXY`, which
  is `off` for repos whose scripts run offline. A node's module cache that
  kran trimmed between two such setups was refilled only at the next key
  change (2026-12-06: "module lookup disabled" on a graph a build needed).
  So a Go job also gets a check that runs **inside the job itself**, before
  its command, in the same container or process (no setup container, no wait
  for a heartbeat), also when the origin sent its own setup and after it.
  It is a Go job when argv has a Go tool (`go`, `gotestsum`,
  `golangci-lint`, `staticcheck`, `govulncheck`), or its env has
  `GOPROXY=off`, or its command is any program that is not a JS or Python
  tool nor a trivial command (`make`, a script: a repo's own scripts run `go`
  inside and set `GOPROXY=off` there, not in the job's env), a shell given a
  script file (`bash .lkland-ship/remote-job.sh walls`, the `exec bash
  "$d/job.sh"` that ends a placed job's boot line) included, while a
  shell reading a command line is read as the commands in it, in a tree with a `go.sum` next to a `go.mod`; `go mod download` as
  the command needs none. `KRAN_GO_PREFLIGHT=0` in the job's env opts out,
  `=1` opts in. When the auto-detected Go setup above runs for a job whose
  `GOPROXY` is not `off`, the preflight is left out (the setup filled the
  cache).
  For every such module (each `go.sum` with a `go.mod`, at most 6
  directories deep, not under `vendor`, `testdata`, `node_modules`, `.git`;
  a module with `vendor/modules.txt` is skipped, it needs nothing from the
  cache) it runs offline (`GOPROXY=off`, `GOFLAGS=-mod=readonly`) both `go
  mod download -json`, which fails on a missing `.zip`, `.info` or `.mod` of
  what a build needs, and `go list -m -json all`, which needs the `.info` and
  `.mod` of every module of the graph, also those that provide no package
  and which `go mod download` leaves out (Go 1.27.3). A pass of both is silent.
  Only a module-lookup error ("lookup disabled", `GOPROXY=off`) makes it
  fill: `go mod download`, then `go list -m -json all`, online. The fill keeps
  the job's `GOPROXY` unless it is `off` or empty, then the node's own
  default applies; the job's `GOFLAGS` are dropped. Any other offline error is
  left to the job. `go mod download` runs in `-mod=mod` whatever `GOFLAGS`
  say and may rewrite `go.mod` and `go.sum`: the preflight snapshots both
  and puts them back if they changed. There is no stamp, no key and no slot
  state: the cache is checked before every Go job, so a trim between two jobs
  costs one fill and no red run. Cost per job on a warm cache: two short
  `go` calls per module, about 0.5 s for the 6 modules of a real checkout
  (measured end to end, the script included), and nothing else; a miss adds
  the download. The whole preflight is bounded to 120 s; a timeout names its
  cause in a `kran: go module preflight:` line. A failed fill (no proxy
  reachable) is remembered in `<GOMODCACHE>/.kran-preflight-failed` and not
  tried again for 5 minutes, by any job of the node, so a node without
  network costs one try, not 120 s per job. It never fails the job on its own: the
  command runs whatever the preflight did. Stated limit: it runs in the
  job's own cgroup, so a memory cap the preflight reaches is the job's cap
  (the OOM accounting of the whole job applies); the `go` calls run with
  `GOMEMLIMIT` 512 MiB to keep them small.

### 6.8 Runtimes and toolchains (`internal/execenv`)

* `native`: host OS. PATH = node default login PATH (captured at daemon
  start via `$SHELL -lc 'printf %s "$PATH"'`) + toolchain dirs. Toolchains:
  Go — use `go` on PATH with `GOTOOLCHAIN=go<ver>+auto` so Go fetches the
  exact version from `go.mod`; Node/Python/others — the version on PATH if it
  satisfies the workspace's pin, else `mise exec tool@ver --` if mise exists,
  else ineligible with reason.
* **A Docker that is away.** On Linux with `runtime.container.enabled =
  "auto"`, a node whose Docker cannot be reached lists its container runtime
  as unavailable with the reason (`Docker is not reachable on <node> …`) once
  it has used it (it built or ran a runner image: `runner-images.json` in
  its state dir), so `kran status`, `kran doctor` and the wait reasons name
  it, and its info is read again every 30 s until Docker answers; a node
  that never used it lists nothing. Before, the runtime was left out: the
  node looked healthy, no wait reason named it, and it was read again only
  after 10 minutes (a Docker that came up a second after the daemon kept a
  node from container jobs that long).
* **Docker's socket and the access check.** The socket a job gets (and
  the volume setup reads the group of) is `/var/run/docker.sock` inside the
  Docker host (the VM, or the host of a rootful daemon); a rootless daemon
  on Linux gives its own socket (its `DOCKER_HOST`, usually
  `$XDG_RUNTIME_DIR/docker.sock`), since the `/var/run/docker.sock` it sees
  is another daemon's or none. Before the first container job, and in every
  runtime refresh once the runner image is built, kran runs a short
  container exactly as a job gets its workspace and socket (the job's
  `<uid>:<gid>` plus the socket's group, the workspace's mount, the socket's
  mount, no capabilities, no network) that makes and removes a file where
  the job's workspace lives and opens the socket. When it cannot, the
  container runtime is unavailable with the reason (`container jobs cannot
  write their workspace here: a container running as the job's user (uid N)
  could not create a file in … (…)`, `container jobs cannot use Docker
  here: the job's user cannot open the Docker socket mounted from …`), so no
  job is placed there, a start there fails before the job as "runtime
  unavailable" (and falls back as any failed start), and `kran status` and
  `kran doctor` show it. A passed check holds while the Docker daemon, the
  image, the socket, the slot layout and the uid stay the same; a failed one
  runs again every 5 minutes, so a fixed host takes jobs again by itself. A
  check that could not run (Docker itself failed) gives no verdict.
* **Fsync off (`[runtime.container] fsync = "off"`, default `"on"` = as
  written).** Measured 2026-11-24 on mariuspc (WSL2, a DRAM-less NVMe),
  three precheck walls jobs at once: 6,378 fsync-family calls in 60 s became
  3,702 disk flushes; by process, Go test binaries and `lk` 66 % (lk.test
  1,918, lk 1,215, release.test 986, core.test 97), containerd and dockerd
  23 % (host side, not reached by this), python3 8 %, git 1 %. Go issues
  fsync as raw system calls, so `LD_PRELOAD` (libeatmydata) cannot catch it;
  the filter is in the kernel. With the setting off, the job's process tree
  runs under a seccomp filter:
  * **Where it is installed.** `kran-init` (runner-init.sh) does every root
    step first, then its last exec becomes `setpriv ... -- kran internal
    nofsync --rules <rules> -- <job argv>`: the filter is installed by the
    job's own user (Docker's `no-new-privileges` holds, so no capability is
    needed and the job cannot lift the filter), in the process that execs
    the job, so every thread, child and descendant has it. No TSYNC: the
    filter is installed on one thread and the exec that follows ends the
    others. `kran internal nofsync` stays outside the filter as the job's
    supervisor (it is the job's parent, passes its signals on and returns
    its exit code, 128+n for a signal).
  * **What it does.** `fsync`, `fdatasync`, `sync_file_range`, `msync` and
    `syncfs` are `SECCOMP_RET_USER_NOTIF`; the supervisor reads the
    caller's `/proc/<pid>/fd/<n>` (for `msync` the mapping in
    `/proc/<pid>/maps`) and answers: a file or directory that outlives the
    job runs for real (`SECCOMP_USER_NOTIF_FLAG_CONTINUE`, kernel 5.5); the
    job's own file is answered 0 and not done; anything that is not a
    regular file or directory (pipes, sockets, devices, anonymous mappings)
    or that cannot be read runs for real, so its error paths are the
    kernel's (fsync on a pipe is still EINVAL). Answers are 0, never an
    error, so a test sees no failure it would not see on a real disk.
    `sync()` is answered 0 outright: it would flush every file system, other
    jobs' data included, and a job's own data dies with it.
  * **The path rule** (`KRAN_INIT_NOFSYNC`, from `fsyncRulesFor`):
    `/kran/cache`, `/kran/tools` and the shared home (not a fresh home) are
    real; the job's workspace root is the job's; of the directories that
    contain a file the longest decides, "the job's" wins a tie (a workspace
    that is the home), and a file under none (`/tmp`, the container's layers,
    gone with the container) is the job's. So the Go module and build
    caches and kran's own files in `/kran/cache` still sync for real.
  * **Said once.** The job's stderr gets one line at its start (`kran: fsync
    is off on this node ...`); the setup step's container does not repeat
    it. Where the filter cannot be installed (a kernel before 5.5, no
    seccomp, no kran binary in the image) the job runs with fsync on and one
    line says why.
  * **One listener per process tree.** The kernel allows one seccomp
    notification listener in a task's filter chain for as long as its holder
    keeps the fd open, and answers EBUSY to a second
    (`SECCOMP_FILTER_FLAG_NEW_LISTENER`; closing the fd frees it). A layer
    above kran that holds one takes the feature away from every job below
    it, and kran cannot give its own up or share it: an enclosing kran job's
    supervisor (the inner one then says so once and the job stays under the
    outer filter), or a host whose init holds one. Measured on 2026-11-24 on
    mariuspc (WSL2): `init-systemd`, the parent of systemd, holds one, so
    every process of the distro, containers included (bare `docker run`
    shows one filter more than gx10's, even with `seccomp=unconfined`), got
    EBUSY, and `fsync = "off"` has never taken effect there. Such a job runs
    under whatever the layer above does (fsync on under WSL2's init, still
    answered 0 under an enclosing kran supervisor), and one line says that
    kran adds no filter of its own and what holds the listener; it no longer
    says "device or resource busy", nor "fsync stays on", which is untrue in
    the nested case. A node of this kind needs a mechanism
    without a listener (SECCOMP_RET_TRACE with a ptrace supervisor) before
    the setting does anything; until then `kran status` still shows "fsync
    off" for it, and the container test `TestContainerFsyncOff`
    (`KRAN_TEST_DOCKER=1`) fails there, as it should.
  * **Robustness.** The supervisor's workers never stop while the job
    lives: a receive that fails with ENOENT (a signal ended the waiting
    call, `seccomp_unotify(2)`) or EINTR is retried, and on Linux 5.19 and
    newer the filter is installed with `WAIT_KILLABLE_RECV`. The kernel's
    notification struct sizes are checked before anything is installed
    (a mismatch keeps fsync on). kran-init asks the image's kran
    (`internal nofsync --probe`) first: an image reused under the same
    version string without the command keeps fsync on with one line. The
    job's slot mark is written through a synced file and directory before
    the job starts; if it cannot be written, that job keeps fsync on and
    says so. every signal the supervisor gets is passed to the job, SIGINT
    and SIGQUIT included: for a remote `kran run -t` job the node's
    `docker kill --signal INT` reaches only the container's init, which
    hands it to the supervisor. Known limit: a local `-t` job, whose
    terminal also signals the foreground group, can get one Ctrl-C twice
    (own process group with a terminal handover is left for later).
  * **Design choices.** `sync()` returns 0 also when the process works in a
    durable directory (it cannot be attributed to a file). The boot ID of a
    volume slot's VM is read afresh at each acquisition of a marked slot
    (never cached: a VM that crashed under a running daemon must not look
    like the boot of the mark), up to three tries a second apart; if it
    stays unreadable the slot is cleared, because a wrong "keep" leaves a
    torn file and a wrong "clear" costs one sync.
  * **Not covered:** `O_SYNC` and `O_DSYNC` opens (every write is real),
    `io_uring` (Docker's default profile refuses it), 32-bit callers on
    amd64, and the host's own flushes (containerd, dockerd), which are
    outside the container. A job that needs durability (a database crash
    test) is a job for a node without the setting.
  * **Slots outlive the job; a torn file must not.** When a job with fsync
    off starts in a slot, the slot's metadata records the boot ID of the
    kernel its files live on (`/proc/sys/kernel/random/boot_id`: the
    machine's, or the Docker VM's for volume slots, read through the sync
    helper; an unreadable ID is recorded as unknown). When the slot is
    acquired and its mark differs from the boot ID now (a crash or any
    reboot since), kran deletes the slot's files and setup key (everything
    kept between jobs: `node_modules`, `.next/cache`, build directories) and
    the next sync fills it again, and logs it. A restart of the daemon on
    the same boot touches nothing. A clean reboot clears too: the mark does
    not tell a clean shutdown from a crash. The check runs at acquisition,
    which is the first use after a daemon start, so a slot nobody uses keeps
    its files until then and is never handed out torn.
  * **Shown.** `info.runtimes[].fsync_off` for the container runtime;
    `kran status` appends "fsync off" to the node's line and `kran doctor`
    lists the node.
  * macOS nodes: the job runs in the Linux VM's container, so the same
    filter applies there; the node's setting decides.
* `container`: image `kran-runner:<kran version>` built on the node from an
  embedded Dockerfile, `kran-init` and the node's Linux kran binary (the
  one `kran link` placed for the Docker VM on macOS, the running binary on
  Linux; the image label hashes all three, so a new binary rebuilds the
  last layer). **Node health:** on macOS that binary must sit in the cache
  at `<cache>/bin/<version>/linux-<arch>/kran` for the daemon's *own*
  version, present, a regular file and executable (the cache keeps no
  checksum beside it; a download was verified against `checksums.txt`).
  Replacing only the native binary by hand leaves it out. The daemon checks
  at start and on every runtime refresh (30 s while the runtime is
  unavailable): it logs one line per state change naming the path and the
  fix, sets `Runtime.Problem` (`code`, `version`, `path`, `release`, `fix`)
  and `Reason` on the container runtime (`available: false`), `kran status`
  prints `! <node> cannot run container jobs: …` under the node table
  (`--json`: `info.runtimes[].problem`; the dashboard shows the same on the
  node card), and a job that waits for it reads `<node>: cannot run
  container jobs: its linux runtime for <version> is missing at <path>;
  <fix>`. The node stays online and keeps taking native jobs: refusing to
  start would take those away. The fix names `kran upgrade` only for a
  release version (x.y.z, which has a published asset); a development build
  gets the path to copy a build to, and nothing is downloaded for it.
  **`kran upgrade`** on a non-Linux node (container jobs not switched off)
  fetches the `linux-<arch>` asset of the target release through the same
  path as a peer's (`link.FetchRelease`: `checksums.txt` verified, temp file,
  fsync, rename into the cache), after the native asset is fetched and
  before the native binary is replaced and the daemon restarted. If it
  cannot be fetched or verified the upgrade fails with nothing replaced;
  `runtime.container.enabled = false` skips it, a Linux node never fetches
  it. Run on a node that already has the target version it fills in a
  missing linux binary. The cache of older versions is not pruned.
  **Builds between releases** (`git describe` versions such as
  `0.1.12-5-gf7c1755`) are accepted by `kran upgrade --version` and come
  only from the binary cache, never from a download and never from a
  source build: `make cache` builds the four platforms of a clean commit
  (build date = commit time, so the same commit and Go give the same
  bytes) into `<cache>/bin/<version>/` with a `SHA256SUMS`, and every use
  checks the cached binary against it (here and for a peer), also when
  this machine runs that version (the running file is never pushed for a
  build between releases). The `SHA256SUMS` guards against mix-ups (a
  wrong or half-written file, another build under the same name), not
  against the user, who can write the cache. A version is checked before
  any file operation against one grammar: `x.y.z`, `x.y.z-tag` or
  `x.y.z-N-g<hex>`; separators, `..`, whitespace, a leading dash and
  `-dirty` are refused with the grammar in the message. A copy pushed to a
  peer is checked there against the digest before it replaces the peer's
  binary; a mismatch keeps the old binary. `--version` installs exactly
  that version, also an older one (the way back).
  `kran upgrade --version <v> --local-only` changes this machine only: it
  checks that the restart can happen (the wait above) before it replaces
  the binary, so a refused wait changes nothing; a restart that fails
  after the replacement, or a daemon (of an installed service) that does
  not report `<v>` within 90 s of it, exits 1 with `the binary on disk is
  now kran <v> while the daemon still runs <old> (…). Finish it with: kran
  service restart`; `<old>` is what the daemon reports, not this binary's
  version. A binary put in place by hand is finished the same way (restart
  and confirm); when the daemon already reports `<v>` nothing here is
  touched (`kran <v> is already installed here and its daemon runs it.`). `kran upgrade --version <v> -n <machine>` changes that linked
  machine only (nothing is fetched, installed or restarted here) and
  succeeds only when that machine's daemon reports `<v>` within 90 s of
  the restart (read every 2 s: a slow Mac is waited for)
  (its daemon is restarted if it still runs another version); a failed fetch, verification, copy or
  restart, or another version reported, exits 1 saying what is installed
  and running there now and what was not done. "Already runs `<v>`" is
  said only when its daemon reports exactly `<v>`. Every kran command the
  upgrade runs on that machine (the version and daemon reads, the prepare
  step, `kran service restart`) runs in the environment of the install it
  links to: what the link recorded (`kran link --remote-env`), filled in
  from the forced command that machine keeps for this machine's kran key
  (the install variables `KRAN_CONFIG_DIR`, `KRAN_STATE_DIR`,
  `KRAN_RUNTIME_DIR`, `KRAN_CACHE_DIR`, `KRAN_NAMESPACE` of its `env K='v'
  … <kran> serve --stdio`, read from its `~/.ssh/authorized_keys`; the
  entry of this machine's key, else the only entry that runs the linked
  binary). An install placed so (a development install beside a real
  one) is otherwise read as the default install: on 2026-11-29 an upgrade
  of such a Mac said "its daemon runs nothing (not running) and
  restarting it failed" while its own daemon ran the new version with its
  jobs. Where kran's service is not installed there (the machine's own
  launcher runs its daemon, or it was started on demand), `kran service
  restart` asks the serving daemon to stop and then reports the service
  missing: the upgrade then waits up to the same 90 s for that daemon to
  come back on `<v>`, started by what runs it, and does not restart it a
  second time (only when a daemon served there before the restart: with
  none serving, none was asked to stop and it fails at once, as before);
  it fails only when it does not come back, saying that the
  service is not installed there (on 2026-11-29 two Macs' own LaunchAgents
  started the new version within a second, after the upgrade's read had
  said "not running" and its second restart had failed). Both binaries a Mac
  gets (its own and the linux runtime for its container jobs) come from
  this machine's verified cache, never from the Mac's own cache, and each
  is checked on the Mac before it replaces anything. The linux runtime
  is copied first and the Mac's own binary second, in every upgrade
  (forward or back): a failure of either copy, or a runtime that cannot
  be provided, leaves the Mac running what it ran (exit 1, `nothing was
  installed on <machine>, its binary is still <old>` or `its binary is
  still <old>`; the new version's runtime may stay in its cache, unused).
  **An upgrade never leaves a node without a runtime it had.** Before an
  upgrade replaces the binary or restarts the service on a node, in either
  direction and on every path (`kran upgrade`, `--local-only`, `-n
  <machine>`, a restart that only finishes a binary already in place), the
  version asked for prepares its Linux runtime there while the old daemon
  keeps serving. Its own binary does that: it is in the node's binary
  cache beside the installed one (for a peer it is copied there and
  checked first, `<cache>/bin/<version>/<os>-<arch>/kran`; a Mac's linux
  runtime before it), and is run there as `kran internal prepare-runtime`.
  That command finds or builds the runner image of exactly its version,
  with its own recipe and Linux binary, the way its daemon would at its
  start, without a daemon and without touching the one that runs (it
  shares only the build lock in the state dir), and prints one JSON object:
  `state` is `none` (this node has no container runtime: switched off, no
  engine, or one kran cannot use; nothing to prepare, nothing to lose),
  `lazy` (the engine holds no runner image of any version, so the node
  never ran a container job: the first one builds it, as before; with
  `--build`, which an operator gives to prepare a node ahead by hand, it
  is built there too), `exists`, `built`, or `failed` with the engine's error as one bounded
  line (exit 1). Only after `none`, `lazy`, `exists` or `built` is the
  binary replaced and the service restarted; the new daemon then finds its
  image and its container runtime is available at once. After `failed`
  nothing is replaced and nothing restarted: the node keeps its binary,
  its daemon and the runtime of the version it runs, `kran upgrade` exits
  1 and says which node was left on which version (`the Linux runtime of
  kran <v> could not be prepared on <node>, so <node> was left as it is
  (…): <the engine's line>. …; nothing was installed on <node>, its binary
  is still <old>`; locally `… Nothing was changed: this machine still runs
  kran <old>`), and linked machines are not moved ahead of a local node
  that was refused. The ways out are in the message: fix what the engine
  reports and run the upgrade again, or set `runtime.container.enabled =
  false` on a node that should not run container jobs. A node without a
  container runtime is switched exactly as before.
  A version older than this step cannot prepare itself (its binary prints
  no such answer). It is switched to only when its runner image is already
  on the node (the kran installed there looks: `kran internal
  prepare-runtime --find <version>`; the reaper keeps the previous
  version's image for this, §6.2) or the node has no container runtime;
  otherwise the switch is refused (`kran <v> cannot prepare its Linux
  runtime before the switch (it is older than that step) and its runner
  image … is not on <node> …`) unless `--force` is given, which says what
  it accepts (that version builds its image after the restart, and the
  node runs no container job until then). When neither that version nor
  the kran installed on the node knows the step, the switch goes ahead as
  it did before this rule, and the command says so.
  `kran service restart` and `install` print the same line after the
  restart. Debian stable-slim with git, build-essential, pkg-config,
  ca-certificates, curl, wget, locales with common UTF-8 locales prebuilt,
  tzdata, setpriv, mise, the Docker CLI with the compose and buildx plugins
  (also as `/usr/bin/docker` and `/usr/bin/docker-compose`, for scripts
  with a fixed `PATH`), Debian's python3 with venv as `/usr/bin/python3`
  (for `env -i`, a narrowed `PATH` or `python3 -I -S`; on the job's
  `PATH` the shims still give the origin's or the repo's python first),
  and the everyday tools scripts expect on a Linux box: envsubst, jq,
  ripgrep, shellcheck, lsof, strace, fdisk/sfdisk, file, zip/unzip, xz,
  zstd, bzip2, rsync, procps, psmisc, iproute2, ping, netcat, dig, less,
  patch, diff, bc, time, tree, xxd, openssl, sqlite3, zsh, GNU awk (as
  `awk`), GNU parallel, uuidgen, hostname, tput, cpio, busybox (as `busybox`; the
  applets are not linked over the GNU tools); git trusts every
  directory. Chromium for browser tests (next bullet). One build at a time. On a node that ran container jobs
  before (a runner image of another kran version is there when the daemon
  starts: the first start after an upgrade) the daemon builds it at once,
  and the container runtime reports itself unavailable until the build is
  done (`preparing the Linux runtime for this kran version (since
  HH:MM:SS); container jobs run elsewhere or wait for it`), so container
  jobs wait or run elsewhere instead of failing in setup; a failed build
  is said in the reason and retried after 5 minutes (a job may start one
  sooner). (After an upgrade by this version or a later one the image is
  already there: the upgrade prepared it before the switch, above.) kran
  does not choose the engine's builder: `docker build` uses BuildKit where
  the node's Docker CLI has it (its default with the buildx plugin) and
  the legacy builder elsewhere; forcing either would fail on the nodes
  that have only the other. **A build that fails on cached layers is built
  once more without the cache.** The class is read from the failed build's
  own output, by its step markers only: the failure came at the first step
  that was not a cache hit, after at least one that was, and before that
  step ran a command of its own (a legacy builder's `Step n/m` blocks with
  `Using cache`, and no `Running in` up to and in the failing one; for
  another builder, a step marked `CACHED`). A
  legacy builder fails so when a cached layer's parent image is gone, and
  then every later build finds the same cache and fails the same way; a
  step whose command ran, the failing one included, shows the cache
  could be built on, so the failure is the command's and is not retried. The retry is
  `docker build --no-cache`, once per failed build and at most once per 5
  minutes on a node (jobs start builds at once). It needs the network like
  a first build: the base image if the engine does not hold it, the Debian
  package mirrors, snapshot.debian.org (Chromium), and the downloads of
  mise, the Docker CLI, compose and buildx; on a node without it the retry fails with the engine's plain
  reason. A build's failure is always one bounded line (the engine's last
  two lines, at most 240 characters each side): `building the runner image
  failed on cached layers (…) and also without the build cache (…)`. A node that never ran one builds it lazily, so a node without
  container jobs pays nothing: the first container job builds it (phase
  `setup`, "preparing the Linux runtime (first use, some minutes)"); until then
  the runtime reports `first_use` but counts as available whenever Docker
  is reachable. A job that gives up waiting falls back as any prestart
  failure; the build goes on. The reaper removes `kran-runner` images of other kran versions except the one this node used last (§6.2).
  Before a runner image is built (a job's first use, or the preparation
  after an upgrade) the Docker disk must keep its floor plus the image's
  expected size (the size of the last image built here, `runner-image-size`
  in the state dir; 3 GiB when unknown). If it would not, the cache trim
  (in the newest earlier image) and the slot reclaim run first; if it still
  would not, the build is refused with `disk` and an error naming the disk,
  its free space, the floor and the image size. A node is never pushed under
  its floor by its own image. A disk that cannot be measured (no helper yet on a fresh node, no
  reading younger than twice the cache-trim period) does not hold the build
  back: it is built and a WARNING line says the floor was not checked. The
  room aims at max(reserve, floor + image size), taking recently used
  slots too; slots are removed through the running helper as root, so the
  room does not wait for the image it makes. The trim runs in the newest
  earlier image only when that image exists (never pulled); otherwise it is
  skipped and said so once.
  **Toolchains** via mise into volume `kran-tools`, lazily: the job's mise
  global config lists the origin's native version of every tool kran knows
  (go, node, python — same minor, as distribution pythons are patch
  releases mise cannot verify — pnpm, yarn, bun, deno, rust, uv), overridden
  by the workspace's pins (§6.7 detection: `.tool-versions`, mise config,
  `.nvmrc`/`.node-version`, `.python-version`, `go.mod`, `packageManager`,
  `engines`; a pin the origin's version satisfies keeps that exact version).
  The repo's own mise config, read by mise itself, wins over the global one.
  **A tool of that config the cache trim removed is installed again before
  the job's command runs**: kran-init looks at each tool's install
  directory in `kran-tools` (no mise call; nothing more when all are there:
  measured 2026-12-02 on two nodes, a job naming five installed tools
  starts within the noise of before, at most about 0.03 s later). A tool
  whose `installs/<tool>/` directory exists was installed on this node
  before (the trim removes versions, never that directory); one of those
  whose version is missing (removed by the trim, or a half install with
  mise's `incomplete` marker) is installed in one `mise install` as the
  job's user, under the cache lock the job holds from then on (§6.2: the
  trim never runs beside it). A tool never installed on the node is left
  to its first use, through its shim: a job that needs none of the tools
  never pays a cold install (review of f5cd6a5: measured cold, the origin's
  eight tools took 285 s, 280 s of it rust, and 2.2 GB, also for a job that
  used none). mise's output is passed on line by line (`kran: mise: …`) and
  a line says each minute the install is silent (`kran: still installing …
  (60 s)`), so a placed job is never silent long enough for the land gate's
  cancel of a silent job (10 minutes); the install is bounded to 15
  minutes, TERM then KILL 30 s after to mise's whole process group. Not
  covered: a process of the install that leaves that group (`setsid`) and
  keeps mise's output pipe open keeps kran-init reading until it closes it;
  no mise backend in use does that. Without
  the cache lock (a full trim held it longer than the job waits) nothing
  is installed: the trim may run beside, so every tool installs on first
  use instead. The wait for the lock says itself each minute too. A tool
  that cannot be installed is said on one line (`kran: could not install
  python 3.11 for this job; a command that uses it tries again (<mise's
  line>)`) and the job runs: a job that never uses it must not fail. A job
  whose config names no tool calls nothing. Why (2026-12-02): a shim
  installs only its own tool, and mise gives a tool's children (a `go test`
  started through the go shim) only the installed tools on `PATH`, so a Go
  test on a node where the trim had removed python found python3 only as
  its bare shim. Not covered: a tool never installed on the node is
  installed by the first command that uses it, during that command (mise's
  progress line on its stderr, about 10 s for python), so a timing- or
  output-comparing test can still go red there once.
  `PATH` starts with a shim for each binary of those tools only (`node`,
  `npm`, `go`, `python3`, …); a shim runs the tool from the volume (~10 ms),
  and installs its version first if it is missing all the same (mise locks
  the install, so concurrent jobs share it). A shim is a small wrapper, the
  same as the one in `/usr/local/bin` (below): it gives mise kran's settings
  (`MISE_DATA_DIR`, `MISE_GLOBAL_CONFIG_FILE`, …, written into the wrapper
  for the job) where the caller cleared them, then runs the tool's mise
  link (`/usr/local/lib/kran/mise-links/<binary>`, on no `PATH`). So a child
  started with an environment of its own (`cmd.Env = []string{"X=1"}`, `env
  -i`) still gets the job's tool, also under a go binary started directly
  (whose children find the shims first). Before, the shims were bare links to
  mise, which knows the job's config only from the environment: such a child
  got "No version is set for shim: python3" (2026-12-02, green on every node
  but the one where python was not installed). When mise has no version of a
  tool for the job (a repo's config says `system`, or none is set) it runs
  the next binary of that name on `PATH` that is not mise itself, which is
  the wrapper; the wrapper then goes on along `PATH` past kran's own
  wrappers, as mise did past its links (`system` python is the image's
  `/usr/bin/python3`), and ends 127 with "mise has no <tool> for this job"
  when that program runs the tool by `PATH` again in the same process. The
  same process back in the wrapper is also the real tool, which mise
  started in it, running its own name by `PATH` with the shims ahead of
  its install (review of f5cd6a5, F-1: a python that re-execs `python3`
  got the image's 3.13 instead of the job's 3.12 without a word), so the
  wrapper first asks `mise which <tool>` and runs what it names when that
  is a real program (not kran's wrapper, not mise). `mise which` installs
  nothing: where the tool changed into a tree that pins a version not
  installed on the node, it fails, so the wrapper runs mise once more,
  which installs that version and runs it (or falls back to `system`, and
  so to the wrapper again), as kran 0.1.12-359 did (review of 41e93ec,
  R2-1); only after that does it go on along `PATH`. Kran's wrappers are skipped under any spelling of
  their directory (`kran//shims`, `shims/.`: the same file, F-5). Note
  (F-6): in that case mise reads the job's config once more; a call with a
  cleared environment in a tree whose config says `system`, with no such
  program, fails after mise's read (3-11 s measured) where it failed at
  once before. mise's own shim directory is not on `PATH`, so
  a tool neither the origin nor the repo has is "not found", never "No
  version is set". Pinned tools kran has no shims for run via `mise exec
  tool@ver --`. Caches in volume `kran-cache` (GOCACHE, GOMODCACHE, pnpm
  store, npm cache, uv cache, mise), trimmed to a budget (§6.2). **A
  container job's `$HOME` is shared and persistent:** one folder of
  `kran-cache` per machine, the same for every container job there, kept
  after the job; its dot entries are the tools' caches and state that jobs
  reuse on purpose. A job's scratch belongs in `$TMPDIR` (the job's own,
  removed with it) or under its workspace, never in `$HOME`. A folder a
  job leaves at the top of the shared home whose name is no dot entry (its
  scratch: on 2026-12-03 a review's mutation run that was cut before its
  own cleanup left 1.2 GB) is removed by a full cache pass (only while no
  container job holds the cache lock; never a live pass) when nothing in
  it changed for 24 hours, it is owned by the jobs' user (never root's:
  the folders Docker makes for a workspace mounted under `$HOME`), it is
  not one kran puts on the job's `PATH` (`go`: `~/go/bin`) and it holds no
  `.kran-keep`. The trim's report counts them (`caches.scratch_removed`,
  `scratch_bytes`; `kran doctor` names them). A job's end does not remove
  them: every job writes there as the same user at the same time, so no
  write is any one job's. A job that must hand such a folder to a later
  one across a day keeps it with `.kran-keep`. Job = `docker run --rm --init --network
  host --name kran-job-<id> --label kran.job=<id> [--memory <cap>] <CPU arguments, below>
  --shm-size <cap/2, 2 GiB uncapped> [--tmpfs /kran/tmp:rw,exec,nosuid,nodev,mode=1777,size=<n>] --ulimit nofile=65536:524288 (not on
  rootless Docker) -v <Docker's socket>:/run/kran/docker-host.sock -e …
  -w <origin cwd> --user 0:0
  --entrypoint kran-init --cap-drop ALL --cap-add SETUID,SETGID,KILL
  --security-opt no-new-privileges`. **kran-init** runs as root only to
  describe the job's machine, then `setpriv`s to the node's `<uid>:<gid>`
  (plus the Docker socket's group) for good: it writes a passwd entry for
  the uid named like the origin's user with `HOME` as its home (and a group
  entry for the gid), the mise config and the shims (and, for a tool the image
  lacks, the same wrapper in `/usr/local/bin`, which gives mise kran's settings;
  when the job's `HOME` is no directory it also sets `MISE_GLOBAL_CONFIG_ROOT=/`
  for mise (which otherwise drops its global config, and the wrapper and shim
  call each other for ever), the tool keeps the job's `HOME`; and a guard that
  ends 127 with "mise has no <tool> for this job" when the same process runs
  the same wrapper again, whatever the cause: nested calls have a process of
  their own), `/etc/localtime` for the
  origin's time zone (`TZ` itself is only what the origin forwarded), builds
  a missing UTF-8 locale named in `LANG`/`LC_*` (≈1 s; one that cannot exist,
  like macOS's `LC_CTYPE=UTF-8`, becomes `C.UTF-8`) and unsets CA bundle and
  SDK path variables (`SSL_CERT_FILE`, `NODE_EXTRA_CA_CERTS`, `JAVA_HOME`,
  `VIRTUAL_ENV`, …) that name files missing in the container, starts the
  job's Docker proxy (below), takes the cache lock (§6.2) and makes fds 0-2
  (Docker's root-owned pipes or pty) mode 0666, so the job can reopen them
  by path (`/dev/stdin`, `> /dev/stderr`). Its inputs
  come as `KRAN_INIT_*` variables, validated in kran and again in the script,
  and are unset before the job starts. kran-init calls only the image's own
  programs, with a fixed system PATH of its own (`/usr/local/sbin` …
  `/bin`): the job's PATH starts with directories other jobs can write (the
  shared home's `~/.local/bin` and `~/go/bin`, the shared cache's
  `cargo/bin`), and a program planted there must never run as root at a
  later job's start. The job's PATH is given back for the job alone, when
  kran-init execs it. Nor does any other variable of the job reach a
  program run as root (review of da68837: glibc and the programs kran-init
  runs read locale, loader and tunable variables, and the job's origin
  chooses them): before its first program, with shell builtins only,
  kran-init keeps the job's environment in a root-only file
  (`/run/kran-job.env`, the container's own), removes every exported
  variable but kran's `KRAN_INIT_*` from its shell (the few values its steps
  read stay as shell variables nobody inherits), sets `LANG=C` and leaves
  the synced workspace for `/`. Whatever it starts as the job's user (the
  Docker proxy, the cache lock's holder, a tool install, the job itself)
  gets the job's environment back from that file, through a descriptor it
  inherits, after the drop, and the job's command runs in its own working
  directory, its environment as before less kran-init's own variables
  (`TestRunnerInitRootPhaseHasACleanEnvironment`). The file is opened for
  the job's last exec and removed just before it, so it is gone while the
  job runs. What glibc reads at the start of kran-init's own shell, before
  any of this can run, never reaches a container job at all: besides
  `LD_*`, `GLIBC_TUNABLES`, the `MALLOC_*` variables glibc maps onto its
  tunables (`MALLOC_ARENA_MAX`, `MALLOC_CHECK_`, …) and the paths it loads
  locale, gconv and message-catalog files from (`LOCPATH`, `GCONV_PATH`,
  `NLSPATH`) are dropped from every container job's environment (a native
  job keeps them). `HOME` is the origin's home path, a
  mount of the node's persistent container home (`kran-cache`, subpath
  `home`); `/kran/cache/home` when that path cannot be mounted (Docker < 26,
  a reserved path, or inside the workspace) and the workspace itself when
  it is the home directory. **A home of its own**: jobs whose facts
  (labels, `--node` pin, owner) match a term of the node's
  `[runtime.container] fresh_home_for` (terms as `accept.refuse`; default
  none) get instead an empty anonymous volume at the same path (at
  `/kran/home` where the origin's home is the workspace, lies inside it or
  cannot be mounted), labelled like the job's `/tmp` and removed with the
  container; kran-init gives it, and the folders Docker made in it between
  it and a workspace inside it (a tree under `~/.cache` on the origin), to
  the job's user (`chown`: such a job's container alone gets CAP_CHOWN, for
  kran-init, which drops it with root), the Docker proxy maps it as it maps `/tmp`,
  and the job's PATH leaves out the shared cache's bin directory (shims,
  the fresh `~/.local/bin` and `~/go/bin`, then the system). So nothing an
  earlier job left in the shared home (a program on PATH, a `mise.toml` or
  `.tool-versions` that mise reads from the directories above the
  workspace, dotfiles) runs before or as such a job's first line, also not
  what an earlier job of the same class left. `COREPACK_HOME` and
  `PLAYWRIGHT_BROWSERS_PATH` point into the shared cache for them unless
  the job sets them. What they still share with other jobs is used only by
  their own commands, after their first line: `/kran/cache` (build and
  module caches, package stores, cargo) and `/kran/tools` (toolchains); the
  workspace slot as for every job. Native jobs are not affected (they run
  as the node's user). `USER`/`LOGNAME` match the passwd entry. The
  origin's `DOCKER_HOST` (unix sockets), `DOCKER_CONTEXT`, `DOCKER_CONFIG`
  and `DOCKER_CERT_PATH` are dropped: the job's Docker is the mounted
  socket. The Docker socket is available so
  testcontainers / `docker compose` in tests work (not with `.kran.toml
  docker = false` or `kran run --no-docker`); host networking makes
  `localhost:<published port>` work as on Linux. The slot sync helper lives
  in its own container's file system, never in a volume jobs mount. Its
  binary, `kran-sync-<first 16 hex of its SHA-256>`, is installed whole or
  not at all: copied under a temporary name of its own per attempt (from
  the runner image's own `/usr/local/lib/kran/kran` inside the helper when
  that is the same binary, else from the host), checked by its SHA-256
  inside the helper, then renamed. A check that cannot run (the helper does
  not answer) copies nothing and fails the start with that reason; only a
  real mismatch is copied again. An existing one is checked the same way (not
  only that it is executable) when the daemon first uses the helper and
  again after the helper answered nothing, before the one retry; a binary
  that does not match is copied again (a copy a restart cut short once
  left a third of it in place, and every sync failed until the helper was
  recreated). `kran doctor` names a helper binary whose content does not
  match its name. The other things kran puts in place in several steps
  survive a restart in the middle: the runner image is tagged only by a
  finished `docker build`; the volumes' directories are set up again at
  every daemon start; kran-init's shims and mise config are written per job
  into the job container's own file system; the Linux binary on a Mac is
  checked before it is renamed into the cache (`kran link`, `kran
  upgrade`).
* **Chromium in the runner image.** A browser test needs a browser of one
  known version, whatever machine it lands on. The image has Debian's
  Chromium (BSD-3-Clause; its FFmpeg LGPL), pinned by version, snapshot and
  sha256 for amd64 and arm64, unpacked at `/usr/local/lib/kran/chromium`
  with the libraries it links and `fonts-liberation`. Nothing downloads it
  at run time, and the image is built on each node, never distributed.
  * **Only by name.** `$KRAN_CHROMIUM` is its path in a container job. It is
    on no `PATH`, and the image has none of the desktop packages Debian's
    `chromium` depends on (its wrapper, GTK, `xdg-open`), nor fontconfig's
    `fc-*` programs: many suites skip
    or choose by the browser they find, and no job's result may change
    because the image gained one.
  * **Named to origins.** The container runtime's `toolchains` list
    `"chromium": "<version>"` next to `"mise"`, read from the Dockerfile's
    pin. A node on an older kran names none. The field is older than the
    browser, so an origin on an older kran passes it on in `kran status
    --json` as well: a caller finds the machines that have the version it
    wants there and pins one with `--node`. kran itself places no job by it.
  * **Without Chromium's own sandbox.** A job has neither user namespaces
    (§6.15) nor a setuid helper, so Chromium starts only with
    `--no-sandbox`. The job's container is the boundary around it, as around
    every other program of the job. It keeps its state in the job's
    `$HOME`, which is shared (above), unless given a `--user-data-dir`.
    `/dev/shm` is half the job's memory cap.
  * **Cost.** 621 MB on arm64 (369 MB browser, the rest libraries), about
    170 MB to download. The layer lies below kran's own, so a new kran
    version reuses it; a change of the pin, of a layer below it or of the
    base image builds it again, and so does a trimmed build cache. The build runs the browser
    on one page and fails if it does not load; an upgrade then leaves the
    node on what it runs (above).
* **A network of its own** (`kran run --label kran.network=private`). A
  container job is on the machine's network, and Chromium drops the loads in
  flight, on loopback too (`ERR_NETWORK_CHANGED`), whenever an interface of
  its network comes or goes, as one does each time anyone starts a container.
  Measured on 2026-12-22: a suite green on a quiet network failed at the
  first import with one interface added and removed beside it. With the label
  the job's container, its setup step included, is on Docker's bridge
  (`--network bridge`): loopback, one interface nobody else touches, the way
  out. The bridge is one for all such jobs and for the machine's other
  containers on it, which can reach a port a job opens on all interfaces, as
  they can on the machine's network. `localhost` is then the job's own, so ports of containers it starts
  through the Docker socket are not there. It finds `KRAN_NETWORK=private`;
  a node on an older kran ignores the label and sets nothing, so a job that
  depends on it checks. A label and not a flag, because an origin on an older
  kran passes labels on. Every other job's container is as before.
* **Docker from a job** (bind mounts): the job sees its workspace at the
  origin's path, but Docker resolves a bind mount's source on the Docker
  host (the Docker VM on macOS), where the slot lives elsewhere: in the
  `kran-slots` volume, or under the state dir on Linux. So the job's
  `/var/run/docker.sock` is a proxy (`kran internal docker-proxy`, started
  by kran-init as the job's user, outside the job's process tree, ending
  with the container) in front of Docker's socket at
  `/run/kran/docker-host.sock`. It forwards every request unchanged except
  `POST /containers/create` (`HostConfig.Binds` and bind `Mounts`) and
  `POST /volumes/create` (local volumes with `o=bind`), whose sources
  under the job's own mounts are rewritten to where those live on the
  Docker host (`KRAN_INIT_DOCKER_MAP`, from the volumes' mountpoints): the
  workspace → the slot, the home → `kran-cache`'s `home`, `/kran/cache` and
  `/kran/tools` → their volumes, and `/tmp` → the job's own `/tmp` volume.
  So `docker run -v "$PWD":/src`, `-v "$(mktemp -d)":/certs`, relative
  bind mounts in compose files, `--mount type=bind` and BuildKit builds
  work as on the origin, and see the live slot. The map is per job, so
  concurrent jobs of one worktree (different slots, same path) and of other
  repos never interfere; nothing is mounted in the Docker host, so there is
  nothing to clean up when a slot goes and nothing to restore after a VM
  restart. Each request is parsed on its own connection (the proxy asks
  Docker to close it after the response); upgraded connections (attach,
  exec, BuildKit sessions) are copied raw. Answers that show bind sources
  are mapped back, so a job sees the paths it used: `GET
  /containers/{id}/json` (`Mounts[].Source` of binds, `HostConfig.Binds`,
  `HostConfig.Mounts`), `GET /containers/json` and `GET /volumes`,
  `/volumes/{name}` (`Options.device` of local bind volumes); only Docker
  host paths under the job's own maps change. Such an answer is read whole
  up to 32 MiB (a bigger one streams through unchanged). Limits: only paths under those
  mounts are mapped, so a bind of anything else that exists only in the
  job's container (`/etc`, `/run`, `/dev/shm`, `/var/tmp`, the image's
  files) still gets the Docker host's path; a
  path that leaves the workspace through a symlink is not followed; a
  client that bypasses `/var/run/docker.sock` (`DOCKER_HOST` set by the
  job to another endpoint, or a nested container that mounts the socket
  itself, like testcontainers' Ryuk) talks to Docker directly; files
  written by nested containers belong to the user they run as. Without the
  kran binary in the image (an image of an older kran), the job gets
  Docker's socket directly.
* **The job's `/tmp`** (`TMPDIR`): each job container (and its setup
  container) gets an anonymous volume at `/tmp` (labels `kran.ns`,
  `kran.tmp=1`), 1777 (kran-init), so it lives on the Docker host's disk
  where the proxy can map it: single files and directories in it can be
  bind-mounted by nested containers. Removing the container (`docker rm
  --volumes`, by the supervisor or the reaper's orphan sweep) removes it;
  the reaper also removes any unused volume with both labels (a container
  removed otherwise). It is on the Docker disk as the container's writable
  layer was before, so the Docker disk floor below covers it; the cache
  trim never touches it.
* **The job's own tmpfs** (`KRAN_TMPFS`, `internal/execenv/tmpfs.go`): each
  container job also gets a tmpfs at `/kran/tmp` made by the runtime
  (`--tmpfs`, mode 1777, `exec,nosuid,nodev`), and `KRAN_TMPFS=/kran/tmp` is
  exported. kran never sets `TMPDIR` to it: the repository opts in. `/tmp`
  (disk) and `/dev/shm` (`noexec`) are unchanged. The setup step runs in a
  container of its own and gets its own tmpfs: what it leaves there does not
  carry over to the main step (put what the job needs in the workspace or the
  caches). Size: `kran run --tmpfs SIZE`, else the matching rule's `tmpfs`
  (`.kran.toml`: a size string or an integer of bytes), else the lesser of
  2 GiB and a quarter of the memory the job **books** (not of its memory cap,
  which is twice the estimate where there is no `--mem`; 2 GiB where the
  booking is not known), at least 4 MiB; `0` means none (no mount, no
  `KRAN_TMPFS`). The pages count in the container's cgroup memory, so a job
  that fills it meets ENOSPC at the size, or the OOM kill if memory ran out
  first; a size above the job's cap is logged (the job dies before the tmpfs
  is full) and `kran run` warns about `--tmpfs` above `--mem` or with
  `--local`. A native job ignores it (logged on the node).
  **Opting in breaks binds of temp files.** Docker runs on the Docker host,
  where `/kran/tmp` is not the job's tmpfs but an empty directory: a container
  the job starts (testcontainers, compose) with a bind of a path under it
  would see nothing. The Docker proxy therefore refuses such a bind (and a
  bind-driver volume) with a message; with `TMPDIR=$KRAN_TMPFS` a test that
  binds `t.TempDir()` must keep that directory elsewhere.
  **Counting it.** kran runs one `docker exec` of the image's kran binary
  (`internal tmpfswatch`: statfs in a loop at 40 Hz, no forks; it prints a
  reading when it changes and twice a second otherwise) from before the main
  step starts until it ends; failures back off from 20 ms to 1 s, and after
  20 failures that came 5 s or more after the start it gives up and logs that
  once. `proto.Usage.TmpfsPeak` keeps the high-water mark, and the last time
  the tmpfs was at 95 % or more is kept. A failed job whose output carries an
  ENOSPC mark ends with `tmpfs full: KRAN_TMPFS hit its <size> cap ...` (not
  `DiskShort`: a rerun fails the same way) when a line with the mark names a
  path under the tmpfs (Go, cp and tar print it), or, if no such line names
  another path alone, when the tmpfs was at 95 % within 10 s before the mark:
  a test's cleanup usually empties it again before the job ends, so its last
  reading says nothing. A line naming another path is the disk's. A job ended
  by the OOM killer gets "its tmpfs KRAN_TMPFS held X of Y at the last
  reading" added to its reason. A job that ends within a fraction of a second
  of filling the tmpfs, with no path in the message, may leave no reading
  and then gets the disk-short reason. Native jobs and the daemon machine's
  local jobs (gx10's `kran run --local`) are not containers: they get no
  tmpfs and no `KRAN_TMPFS`. Measured on 2026-11-24 (mariuspc, WSL2 on a
  DRAM-less NVMe): `TMPDIR` on tmpfs instead of the disk cut wall time by
  53-71 % on fsync-heavy Go test selections, fsync wait from 72-275 s to
  under 0.2 s, with `TMPDIR` peaking at 237-256 MiB.
* Docker disk floor: on macOS container jobs write to the Docker VM's disk
  (slots, caches, `/tmp`), not the state dir's. The cache trim and the
  slot check measure it (§6.2); while the last measurement (at most two
  hours old) is below the node's floor (5% of that disk, 10–20 GiB, or
  `DiskFloor`), container slots are refused with reason `disk` and the
  next reaper pass trims caches and idle slots at once; within the margin
  above it the node's own trim pass runs once without waiting for a refusal
  (§6.2, "Docker disk near the floor").
* Resource caps (`proto.MemCap`, `proto.DefaultMemCap`), by job kind:
  * any job with memory asked for explicitly (`--mem`, or a `.kran.toml`
    rule's `mem`): cap = what was asked × 2, at least 2 GiB, at most free
    memory at start, never below what was asked (when the job is booked
    at less, §6.6, the cap still comes from what was asked);
  * without `--mem`, a job that kran.slice bounds together with every other
    kran job gets **no cap**: a Linux local job in its scope while the
    daemon names kran.slice (its `MemoryMax` follows what the machine can
    spare), and a remote native job on a Linux target that runs jobs in
    scopes under the same slice. A learned estimate places and books such a
    job (§6.3), and a command whose needs grew since (a long check run that runs
    more tests than last time) must not be killed for it;
  * a small origin-only job started on half the owner's memory reserve
    (§6.3) runs in a scope of its own beside kran.slice, whose limit keeps
    the whole reserve, first in the kill order, capped at the available
    memory less half the reserve at its start and at `proto.SmallHereCap`,
    never below its ask (an explicit `--mem` cap below that stays);
  * without `--mem`, a job nothing above bounds keeps the node's **default
    cap** from its estimate: twice the estimate, at least 8 GiB, at most free
    memory at start. That is every container job (on macOS its Docker VM
    has no limit per kran job, on Linux Docker's cgroup is outside
    kran.slice), a native job on macOS (watchdog), and a native or local
    job on Linux without a systemd user session. One runaway job could
    otherwise fill the VM or the machine, whose kernel then kills what it
    picks: another job, a test database, kran's sync helper.

  "Free memory at start" is the memory available in the runtime the job
  runs in: for a runtime with memory of its own (§6.3) its available
  memory, never the host's, which can be larger than the whole runtime or
  smaller than its room.

  Never `MemoryHigh`: a throttled unit raises memory pressure for the whole
  user slice, which systemd-oomd answers by killing the slice's largest
  cgroup (a whole agent session, a CI gate). On a cap breach the job is
  OOM-killed and the reason says which cap it was: `kran: job hit its 6 GiB
  memory cap on mac (from --mem) — rerun with --mem 12G`, or `(the
  node's default for a job without --mem: twice its estimate, at least 8
  GiB, as nothing above it bounds its memory; give it more with --mem)`;
  the estimate learns the peak. Linux local jobs: `MemoryMax` (with
  `MemorySwapMax=0`) on their scope, only with a cap; the scope itself
  (with `TasksMax`) exists whenever the daemon names a slice, so the job is
  measured and killed whole. macOS native: watchdog kills the job tree on
  cap breach. kran run without a daemon keeps its guard of 3/4 of physical
  memory. Without a cap, memory the machine really lacks is the kernel's
  (and kran.slice's) business, and kran says when it struck:
* CPUs (`accept.cpu_cap`; `ctrCPUArgs`, `cpupool.go`). An ask (`--cpus`,
  a rule's `cpus`, the estimate) places a job and weighs it against other
  jobs; it is never a cap unless `cpu_cap = "ask"` is configured explicitly.
  When unset (`""`), `accept.cpu_cap` defaults to `"share"` (elastic CPU
  pool with differentiated per-job ceilings weighted by ask and unused-share
  lending, protecting gate/latency jobs while letting jobs burst into idle
  cores; periodic rebalance runs every 2 s plus event-driven kicks on job
  start/exit). Explicit `"ask"` (hard-capped at ask) and `"pool"` (uncapped
  shared pool weighted by ask) remain supported per machine:
  * **Weight in proportion to the ask.** Its cgroup `cpu.weight` is 100
    per CPU of its limit (`Requirements.LimitsFor`: booking or flag,
    whichever is more; at least one CPU), 25 per CPU when niced
    (`accept.nice`; every job a daemon starts is niced alike), at most
    10000 (100 asked CPUs, 400 niced, weigh as much as more). Docker takes
    `--cpu-shares`, which runc and crun turn into a weight by one of two
    conversions (the newer maps 1024 to 100 and 256 to 35, the fleet's in
    2026-11; the older is linear, 256 to 10; cgroup v1 weighs by the
    shares), neither in proportion; kran picks the fewest shares whose
    weight under the node's conversion reaches the job's weight. The
    access check's container (started with `--cpu-shares 256`) reads its
    `cpu.weight` back once per daemon and Docker, which names the
    conversion; unread, the newer one is assumed and logged. Under
    contention the kernel then divides the CPUs by ask: a job asked for 16
    beside two asked for 4 gets 16 of a pool of 24; asks of 20 in a pool of
    18 get ask/20 × 18 each.
  * **One physical bound for all of kran's jobs.** One cpuset they share,
    `--cpuset-cpus`: of the CPUs a container may run on (the access check
    reads its `cpuset.cpus.effective`, else its affinity), the
    highest-numbered, as many as the machine's CPUs less its CPU reserve in
    force (§6.13, rounded up to whole CPUs, at least one for kran); the
    reserve keeps the lowest-numbered ones (CPU 0 takes most interrupts).
    Where containers may use no more than that anyway (a Mac's Docker VM
    of 11 CPUs on a host of 12 with a reserve of 1) no cpuset is needed:
    the VM's fixed size is the bound. The CPU list and the conversion are
    read again when Docker's CPU count or version changes (a resized VM,
    a new engine). Beside it always `--cpus <the pool's
    size>`: a quota as large as the cpuset never throttles, and `cpu.max`
    keeps saying what the job may use, so tools that size by the quota
    (Go ≥ 1.25, a script reading `cpu.max`) size to the pool. Where Docker
    cannot pin containers to CPUs (`docker info` `CPUSet` false, e.g.
    rootless Docker without the cpuset controller delegated) the quota is
    the only bound: it keeps the reserve against any one job but not
    against several together; the daemon logs it once.
  * **`"share"`: a ceiling per job that sums to the pool.** Weights divide
    CPU time only among threads runnable at the same moment: a job whose
    threads sleep and wake through pipes (a build, a test runner) loses its
    weight's share to a neighbour of busy loops (measured 2026-11-30: an
    8-ask job got 3.3-5.0 of the 10.3 CPUs its weight entitled it to; a
    4-ask job ran 2.6× slower beside a 2-ask one). With `"share"` every
    container job also gets a quota: its ask plus a part of what the asks
    of the container jobs running or starting there leave of the pool, the
    part in proportion to the ask (an ask under one CPU weighs one; an ask
    counts at least half a CPU), rounded down to 1/100 CPU, rewritten via
    the Docker Engine HTTP API (`POST /containers/{name}/update` with `NanoCpus`,
    falling back to `docker update --cpus` when no unix socket API is present)
    for every running job (and its setup container
    while that runs) whenever one starts or ends, the lowered ones first
    (`cpushare.go`). A job alone gets the whole pool. While the asks fit the
    pool (kran books by ask) the ceilings sum to it and each is at least the
    job's ask, so no neighbour holds a job below its share whatever its
    threads do. When they do not (CPU lending lets the asks reach
    `accept.cpu_asks` × the pool) each job's ceiling is its ask (at least one
    CPU, at most the pool), as with `"ask"`, and the guarantee is the ask's,
    not the share's. A share one job leaves idle is not used by another
    until the next start or end. A start counts the jobs still starting
    under the same lock it records itself, so two that start together each
    see the other. An update that fails (the job's container is still being
    set up) is tried again every few seconds (suppressing expected startup
    404 log noise during the first 15 s and never re-inserting an already
    finished job); the passes run in a loop the
    manager owns, one at a time. After a daemon restart the restored jobs'
    ceilings are set again from the new start's cap mode, never left at a
    stale small value (another mode: the whole pool they were planned
    with), never above the CPUs Docker has now; under `"share"` a job a
    previous daemon started under `"pool"` counts with its ask and gets its
    share. `cpu.max` therefore changes while
    a job runs: a job sizing itself by the quota at its start sizes to its
    share then (the whole pool when alone); `KRAN_CPUS_ASK` stays the
    stable figure. Weights stay as with `"pool"` for the split below the
    ceilings.
  * **Lending the share (`accept.cpu_share_lend`, on by default).** A
    ceiling a job does not use is room nobody else may use (measured: a
    mostly idle 4-ask job halved a lone job's ceiling, 29.7 s against 18.4
    s alone). Every 2 s (`shareTick`, plus event-driven kicks on job
    start/exit) the daemon reads each share job's use (its
    supervisor's live reading). A job that has run its command (after its
    sync and setup, whose container its readings do not cover) for a whole
    window (15 s, longer than common pauses: with 5 s a job pausing 10 s
    between bursts lent and paid about 2 s at its ask at each next burst)
    and whose most used in it, plus a margin (a quarter, at least one
    CPU; rounded up to half CPUs), lies at least one CPU below its share
    lends the rest: its ceiling goes down to that, **never below its ask**,
    and what it frees is added to the ceilings of the jobs that do not lend,
    in proportion to their asks (each at most the pool); the ceilings still
    sum to the pool. A lender whose latest reading comes within half its
    margin of its lowered ceiling gets its whole share back at the next
    pass, the borrowers' ceilings lowered first. So a job whose threads
    sleep and wake keeps its ask at all times, and waits for the part above
    it about one reading plus one pass (about 2 s) plus the docker updates.
    A young job, a stale reading (over 3 s) or nobody to lend to lends
    nothing. A borrower's raise under half a CPU waits (fewer updates; the
    ceilings then sum to less than the pool).
  * **Containers a job creates run on the pool's CPUs too.** kran's Docker
    proxy sets `HostConfig.CpusetCpus` to the job's cpuset (`KRAN_INIT_CPUSET`)
    on every container a job creates through the socket (a test database, an
    e2e stack, a buildx container builder) that does not outlive it (no
    restart policy `always`/`unless-stopped`: Docker checks a cpuset at every
    start, and the pool's highest CPUs are the first a shrunk VM loses, so a
    pinned kept container could no longer start); a create that names
    CPUs keeps those of them in the pool (the narrower), one naming CPUs all
    outside the pool gets the pool, and a spelling Docker would read as
    `CpusetCpus` other than its own is refused, as for the kill-order keys.
    So where the pool has a cpuset (`cpu_pool`, a reserve) the jobs and their
    siblings together keep at most that many CPUs busy, as a default against
    accidents, not a fence: a job may still `docker update` a container's
    CPUs, and `docker build` with Docker's own BuildKit (the usual builder)
    runs inside dockerd, which no create names. It bounds which CPUs a
    sibling runs on and nothing else: **no ceiling (`cpu.max`) and no memory
    cap** for siblings; they stay outside the job's share and its memory cap
    (a parent cgroup per job is the next phase). Containers created before
    this version keep their CPUs until they are created again; without a
    cpuset (a Mac VM no larger than the pool, rootless Docker without the
    controller) nothing changes.
  * **On a Mac, one parent cgroup for all of it (`/<ns>-pool`).** Where
    Docker runs in a VM of its own with the cgroupfs driver on cgroup v2,
    under `"pool"` or `"share"` every job container and setup container kran
    starts, and every container a job creates through the socket (kept ones
    too: the gate's test databases run with `--restart unless-stopped`), is
    created with `--cgroup-parent /<ns>-pool` (`<ns>` the daemon's namespace,
    so a scratch daemon never shares it); the proxy overwrites any parent a
    create names and refuses other spellings of `CgroupParent`. A one-shot
    helper, as for returning the VM's memory, writes only that parent's
    `cpuset.cpus`, in two steps so that the kernel bounds its writes: the
    write runs with no capability and only the parent's own directory
    bind-mounted; only when that directory does not exist yet does a make
    step run first, with `DAC_OVERRIDE` alone (making a cgroup in the VM's
    mode-555 cgroup root needs it) and the root mounted, which makes the
    directory and writes nothing (both: no network, a read-only root, at
    Docker's own parent). It writes `cpuset.cpus` = the pool's CPUs: before
    a job's container goes under it when the pool changed or ten minutes have
    passed (one write at a time), and at every refresh unless written within
    the last minute (the ten-minute tick, so within ten minutes of a Docker or
    VM restart, which removes the parent; after a daemon start, from its first
    job start; a refresh that fails only logs). A write that
    fails keeps jobs at Docker's own parent and is tried again after ten
    minutes. A VM whose Docker reports another cgroup driver, cgroup v1, no
    cpuset or rootless gets no parent, logged once. Builds (`POST /build`)
    are not under the parent. Nothing else is set on the parent: no `cpu.max`, no
    quota, no memory limit; a container under it is never throttled by it.
    Under `"ask"` the parent gets every CPU again (where it exists), once per
    daemon start. Way back by hand, from the host with kran's Docker:
    `docker run --rm --pull=never --network none --user 0:0 --cap-drop ALL
    --read-only --mount type=bind,src=/sys/fs/cgroup,dst=/h --entrypoint
    /bin/sh <runner image> -c 'cat /h/cpuset.cpus.effective >
    /h/<ns>-pool/cpuset.cpus'`. Containers created before keep their parent
    until they are created again. Linux hosts keep Docker's own parent in
    this version.
  * **`accept.cpu_pool`: how many CPUs that is.** By default the pool is
    the machine's CPUs less its reserve. `cpu_pool = N` keeps kran within
    N CPUs: the reserve in force is at least the machine's CPUs less N, so
    the cpuset, the ceilings and the bookings all follow it. On a Mac it is
    the lever that matters: a VM's vCPUs all slow down together once more
    of them are busy than the host has free performance cores (measured on
    an M4 Pro, 8 performance cores, Spotlight busy: one vCPU's work took
    2.7 s alone, 3.1 s with 4 busy, 4.9 s with 6, 6.2 s with 11), which no
    weight or ceiling inside the VM can see; a cpuset of N vCPUs bounds how
    many are busy at once, the quotas alone only on average.
  * **Fail closed.** When the CPUs a container may run on are not known
    (the access check has not run or could not read them), a job gets the
    `"ask"` arguments, never none. The daemon logs the reading once per
    change, also on a machine in `"ask"` mode, so it can be read before
    the switch: `container runtime: containers may run on CPUs 0-23;
    --cpu-shares 256 became weight 35`, or that the CPUs are not known or
    the conversion was not read.

  Nothing here needs root: Docker applies the arguments to the container it
  creates. A reserve changed while jobs run reaches new jobs only (§6.13).
  `nproc` and `os.availableParallelism()` read the cpuset, so they see the
  pool, not the ask; every job gets `KRAN_CPUS_ASK` (native jobs too): the
  CPUs it was placed and weighed by, to size what costs memory (test
  processes, workers) while its threads use what is free. It is a stable
  figure for a job with `--cpus`; without it, it is the estimate, which
  follows the job's use. `"ask"` is kran's behaviour before the pool:
  `--cpus <its CPUs>` and, niced, `--cpu-shares 256`. Holds (§6.12) stay
  the scheduler's: with weights in proportion to the ask, a held class's
  job keeps its ask's share beside any job that may burst. Native jobs are
  unchanged (no CPU limit; kran.slice bounds memory only).
  `accept.cpu_cap` is read when the daemon starts: a change needs `kran
  service restart`, and running jobs keep the arguments they started with.
  A daemon older than the key refuses a `config.toml` that names it
  (unknown keys are errors): write it only on a machine that already runs
  this version, and remove it before going back to an older one. On this
  version, unset `cpu_cap` defaults to `"share"`; the way back to per-job
  ask capping is setting `cpu_cap = "ask"` and restarting (remove the key
  before downgrading to an older version that does not know it).
* Kill order (container jobs): when a Linux VM (a Mac's Docker VM) or a
  Linux host runs out of memory as a whole, its kernel ends the process
  with the highest badness: resident memory plus `oom_score_adj`
  thousandths of the VM's or host's memory. kran starts every job container
  (and its setup container) with `--oom-score-adj`: 1000 for a job that
  runs on lent memory (a borrower, §6.3), 900 for a job without `--mem`,
  500 for one with `--mem`, and 100 for a job that may lend memory where
  memory is lent (a lender, §6.3: after every other kran job, still
  before the owner's own containers) (`ctrLimitArgs`). The machine's own containers sit at Docker's 0, so
  kran's jobs go first, a borrower before every other process of any size,
  a job without `--mem` before one that asked for its memory. In a
  39.1 GiB VM, 1000 adds 39.1 GiB, 900 adds 35.2 GiB and 500 adds
  19.6 GiB to a job's own size. A native Linux job that is a borrower has
  its `oom_score_adj` set to 1000 just after it started, a lender to 100,
  and, on a machine that lends memory, every other native kran job to 500 (the supervisor's
  `runStep`, the CLI's `startLocal`, through `oomscore.Raise`, the only
  place kran writes one; raising it needs no privilege; what it starts
  afterwards inherits it); the kernel's memory-cgroup OOM inside
  kran.slice orders by the same score. kran's helpers
  (the sync helper, the cache trim) stay at 0 and so come after every job.
  Every container a job creates through kran's Docker proxy is labelled
  `kran.created_by=<job id>` (nothing is removed by it: such a server is
  often meant to outlive the job; the node shows it with the containers it
  counts, §6.3, and with the containers jobs leave behind, below). A
  container that *outlives the job* gets Docker's 0,
  never the job's score: the proxy sees only
  the create, so it decides by the restart policy there, `always` or
  `unless-stopped` (Docker starts it again after it ends, after the
  engine's and the VM's restart: a test database server, a compose
  service meant to stay); a higher score asked for is kept, a negative
  one raised to 0, `OomKillDisable` dropped. It serves every later job,
  and a job's memory must not end it before the jobs: on 2026-11-20 five
  test database servers a `--mem` job had created at 500 were what a full
  VM ended first, every time, beside lenders at 100. A container created
  before this rule keeps its score (Docker cannot change it): it is
  recreated once to get 0.
* *A job's foreground containers end with the job.* A job's foreground
  container is one it created through kran's proxy and attached to: the
  proxy passed an attach stream for it (`docker run` without -d, `docker
  start -a`, `docker attach`, `compose up` without -d, `compose run`). The
  create cannot tell: `compose up -d`, `compose create` and `docker create`
  ask to attach too (review of 15dcf46, F-1). `docker logs -f`, a plain
  `docker start` and `compose up -d` attach nothing. A label cannot change
  after create, so the proxy keeps a record: `attach <ref>` when it passes
  an attach on, `detach <ref>` when that connection ends. A native job's
  proxy (its own socket, below) writes the record in its job dir; kran's
  proxy in a container job writes
  `/run/kran/docker/attached` in the job's container, and the supervisor
  copies it into the job dir through the engine (the archive API, as
  `docker cp`) before it
  removes that container. The mark stays once made: a client that detaches
  or dies while the job lives leaves the container the job's foreground
  work. The stop runs once, at the job's end (after the main step, or
  after a setup step that ends the job): a foreground container a setup
  that passed left for the main command lives until then (review F-3).
  When the job ends, for any reason, kran's TERM reaches the job's
  docker CLI, never the container: the CLI forwards it, and a PID 1 without
  a TERM handler ignores it; the KILL after the grace cannot be forwarded
  (on 2026-12-02 such a container, `--rm` and piped into `tail`, ran on for
  twelve hours). So the supervisor stops through the engine each
  container the job attached to that still runs (`POST
  /containers/{id}/stop` with the job's grace, at most 10 s; the engine's
  KILL after it; 45 s for all): never one kept on purpose (a restart
  policy, `kran.keep`), one an exec runs in, one another running job holds
  an attach to (read from the other jobs' records: native ones in their
  job dirs, container ones in their running containers), or one another
  running container shares a user-defined network, a network namespace or
  a named volume with. A `--rm` container is then removed by the engine;
  another stays stopped. A rerun of an evicted job starts only after this.
  A hung engine never hangs a job's end: each docker call of a step's end
  is bounded (10 s, `dockerFinishCallMax`, the CLI killed at the bound), and so the whole end is:
  four calls, the attach record's read (10 s), the stop (45 s) and the
  other jobs' records within it (10 s), 105 s at most (review F-9).
  A foreground container (one the job attached to: the node reads the
  job's record) that still runs after its job ended and is not kept on
  purpose is named at once (the scan is made due by the job's end; the
  reaper runs every 30 s): `kran status` "1 container still runs after its
  job ended", `kran doctor` warns "<name> (created by job X, its job ended
  (canceled) 12 minutes ago): still running after its job ended …". A
  container the job only started detached (a server, `compose up -d`,
  `docker create` + `docker start`) is not: it waits the day like any
  other below, since a later job may rely on it (review F-2). Wire:
  `runtime.recent_containers` (added; entries as in `left_containers`, with
  `recent` and `creator_state`), a field of its own: an origin of
  0.1.12-359 does not know it and ignores it, and so never shows such a
  container as left over a day ago (review F-6).
  Not covered (review F-8):
  - *Native jobs without their socket.* A native job whose own socket
    could not be served, that names its own engine (`DOCKER_HOST`,
    `DOCKER_CONTEXT`) or asks for none (`KRAN_DOCKER_PROXY=off`) reaches
    the engine without kran's proxy: its containers carry no
    `kran.created_by`, so kran neither records, stops nor names them, at
    once or after a day.
  - *What bypasses the proxy.* An attach made past the job's proxy (a tool
    that dials the engine's socket by path, a `DOCKER_HOST` or `--context`
    the job sets) is not recorded; the container is then not the job's
    foreground work and is not stopped.
  - *Another job's hold.* Only the records of jobs running on the same node
    are read: a client attached from elsewhere (another machine, a shell
    outside kran) is not seen, and the stop ends its stream. Nor is a use
    that is no attach: another job or a client using the container through
    a published port or the host network, or following it with `docker
    logs -f`, is no hold, and the stop ends that use (review F-7). A
    container job's record is read through the engine (10 s for all); one
    the engine does not serve in time counts as no hold.
  - *Names.* An attach is matched to a container by the ref the client
    sent: its id, an id prefix of at least 4 characters, or its name at
    the job's end. A container renamed after the attach is not matched. A
    record is read up to 1 MiB, its newest part (from a whole line): a
    record past that (about 7,000 foreground runs in one job) loses its
    oldest attaches, so a foreground container started that early and
    still running at the end is not stopped (review of 1c278f1, R2-1).
  - *The record is the job's.* kran's proxy runs as the job's user and the
    record lies in the job's reach (`/run/kran/docker`, mode 1777), so a job
    can forge or erase it. That changes only which of its own containers
    are stopped, or keeps another job's container running (a forged open
    attach); it can never make kran stop a container of another job, which
    must carry the job's own `kran.created_by` (R2-4).
  - *A supervisor that never ends.* A supervisor killed with KILL (or a
    machine that crashes) writes no end: nothing is stopped and nothing is
    named at once. The node then knows no end for the job and takes the
    container's creation for it: the container is named a day after it was
    created, within the reaper's 10 minutes (review F-10).
* *A native job's own Docker socket.* A native job's docker CLI reached the
  engine directly, so the rule above could not see its containers. Now the
  native job's supervisor serves kran's proxy on `jobs/<id>/docker.sock`
  (0600), upstream the engine kran itself uses (kran's resolution: the
  daemon's `DOCKER_HOST`, then its context, then the well-known sockets;
  not the job CLI's, so on a node whose kran unit sets a `DOCKER_HOST` its
  jobs did not, native jobs move to kran's engine: review of eeecbf2, N-4),
  and hands it to the job as
  `DOCKER_HOST` (`DOCKER_CONTEXT` cleared); testcontainers' reaper gets the
  engine's own socket (`TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE`, unless the
  job set one), as it must outlive the job's socket. The record and the end
  rule above apply: the proxy writes the job's record in its job dir
  (`jobs/<id>/attached`), where the end reads it and the node's other jobs
  read it as this job's holds (its newest 1 MiB, from a whole line, as a
  container job's: N-2). Labelled, a native job's containers also enter
  the naming of containers left over a day and `kran trim
  --left-containers` (only when asked; kept ones excluded), as container
  jobs' always did: a detached one without a restart policy (a `run -d`
  qdrant) is named a day after its job (N-3). It is not given to a job
  that names its own engine (`DOCKER_HOST` naming an engine of this host,
  or `DOCKER_CONTEXT`, in its environment) or asks for none
  (`KRAN_DOCKER_PROXY=off`, forwarded with `--env`). A `DOCKER_HOST` that
  is no engine of this host does not count: a socket under kran's jobs
  dir (an outer native job's, which a nested `kran run` forwards) or a
  unix socket that is not here; the job gets its own socket (N-1). It fails open: where the
  socket cannot be served the job runs as before and its stderr says so on
  one line; a request the proxy cannot read or label (two spellings of
  `Labels`, a bind of the container path's `/kran/tmp`) goes on as the job
  sent it, unlabelled: a native job's socket never refuses what the engine
  would take. Not covered: a command that dials the engine past the socket
  (its own `DOCKER_HOST`, `--context`, a tool that opens
  `/var/run/docker.sock` by path).
* *Containers jobs leave behind.* kran removes no other container a job
  created through its proxy by itself: the proxy sees only the create, and
  a later job may rely on a server an earlier one made. The node reads them every
  10 minutes (its reaper; the Engine API: the list by `kran.created_by`,
  one inspect and, for a running one, one stats read each, 20 s for all,
  2 s for one) and names those whose creator ended more than a day ago
  (`proto.LeftAfter`): name, how long ago the creator ended, the creating
  job, what it holds now (usage less the page cache on the file LRUs) and
  whether it is *kept on purpose*. When the creator ended is its job's
  status time on this node; where the node no longer has the job dir
  (pruned after 7 days) or never had it, the container's own age stands
  for it and is said to be an upper bound. A container whose creator runs
  on the node is that job's and is not named; kran's own (`kran.ns`) never.
  The keep rule (`proto.KeptOnPurpose`): a restart policy of
  `unless-stopped` or `always` (what `lk testdb` sets, and what makes the
  proxy give it Docker's kill score, above) or `on-failure` (any restart
  policy says its creator meant it to run on), or a non-empty label
  `kran.keep=<reason>`, which a job sets on the create like any label;
  anything else is *left behind*. Names, IDs and sizes only: never a
  container's environment or command line. The node's runtime status
  carries them (`runtime.left_containers`, added; an older node sends
  none), `kran status` counts them on the node's line ("3 containers jobs
  left over a day ago (2 left behind, 1 kept on purpose; kran doctor names
  them)"), and `kran doctor` (`containers.left_behind`) names each, warn
  where one is left behind or the engine could not stop it, info where
  every one is kept on purpose. On 2026-12-02 a rootless Linux node held 25
  such containers, twelve of them sidecars of jobs that had ended four
  days before, and six of them six to nine days old; nothing named them.
  `kran trim --left-containers [--older-than D] [--dry-run] [-n NODE]`
  removes them, only when asked and nothing else (no trim pass, no
  workspace, no volume, no image): its own API call and peer request
  (`node.trim_left`, who may: `accept.pause_from`, as a drain; an older
  node answers that it does not know it and removes nothing). It takes a
  container only when all hold: a job created it through the proxy; its
  creator ended longer ago than `--older-than` (default a day), known from
  the job's status on this node, never from the container's age; it is not
  kept on purpose (above); it was not started after its creator ended
  (`State.StartedAt`) and no process was run in it with `docker exec`
  (`ExecIDs`: one running now), either of which says something uses it; it
  was not *used* after its creator ended: the node follows the engine's
  event stream (`/events`, from the last event it read, again after a break)
  and keeps per container a job created the last start, restart, unpause,
  attach, `exec_create` (not the engine's own health-check execs, told by
  the container's health-check command as the engine names its exec: the
  first word, a space and the rest joined by spaces, so a check of one word
  ends in a space; `CMD-SHELL` in the container's own `Shell`, `/bin/sh -c`
  when it has none; an exec someone runs with exactly that command is not
  told apart) and network connect, in its state
  directory (`left-touched.json`), forgetting containers that are gone. The
  job's Docker proxy sees the same calls but runs inside the job's
  container, with no way back to the daemon; the events also show calls
  made around it. What stays unseen, and `kran trim`'s help and `kran
  doctor` say so: use over a published port or a network address, and use
  by a native job. A span in which the node did not follow the events is
  never taken for no use: the trim removes a container only when the node
  KNOWS nothing used it since its creator ended. The node keeps every such
  span as a gap in `left-touched.json` (file `version` 2, since it carries
  the last event's ID and action and the pending execs; a file of any other
  version, or one that cannot be read, is "never followed"; an older kran
  never reads the file): its daemon not running (from the cut it saved
  at its stop, else from the last event it saved: a daemon killed while it
  listened), the stream cut (from the cut), a node that never followed them
  (from a time not known). Whether a re-follow heard everything is decided
  by the stream's first event: the engine writes 200 before it subscribes,
  so only an event proves the subscription stands, and it replays, under the
  same lock as the subscription, the newest run of its buffer not older than
  `since` (it stops at the first older event; Docker 29.2.1
  `daemon/events/events.go`). The replay is whole exactly when its first
  event is the last event the node read, same time, ID and action; an event
  dropped from the bounded buffer (292 events, 9.4 s on a busy host on
  2026-12-02) or an engine clock that stepped back (its newer events carry
  older times, so the replay stops at them) gives another first event, and
  the span up to that event is a gap. Until the first event the node is not
  listening. A container whose creator ended before the end of the last
  gap, or while the node is not listening now, is kept until it has been
  heard unused for the whole `--older-than` after that gap's end; the
  trim's reason and the node's status (`left_containers[].unheard`, said as
  of the moment the status is read, `kran doctor`, the count on the node's
  line) say "kept: kran may have missed the engine's events before B (a
  span it noticed from A)" and from when it can go; while a span is open
  they say which it is: "kran is not following the engine's events now",
  or, subscribed but no event yet (a quiet engine), "no event heard yet
  since the last (re)follow at T: nothing is removable until the first
  one". The engine drops events
  without a word for a subscriber with 1024 queued that has not read for
  100 ms, so the node's reader never waits: per event it decodes and
  records, nothing else. An `exec_create` whose container's health command
  is not known yet is kept pending, and the trim counts it as a use; the
  command is learned beside the reader, one lookup per container (on its
  create or start event, its first exec, and the 10-minute scan), a failed
  lookup remembered and tried again at most once a minute; once known, each
  pending exec is a use or the engine's own check. The record is saved
  beside the reader too. A use is stamped with the later of the event's time
  and the moment the node read it: the engine's clock (a Mac's VM after a
  sleep) may lag the node's, against which the creator's end is measured;
  so an event read late (replayed after a cut, or read again after a
  restart) counts from when it was read, and a container started shortly
  before its creator ended whose start is read after that end is kept as
  used. The 10-minute scan forgets the uses of containers its list did not
  show, except a use stamped at or after the list's start: that container
  may have been made after the list was read; and no container of
  a job that runs on the node (its own, or one it created) is on one of
  its user-defined networks, shares its network namespace either way, or
  mounts one of its named volumes. Where the node cannot read what the
  running jobs' containers use (a read is bounded, 2 s for one, 20 s for
  all, and fails on a loaded engine), it removes nothing, says which it
  would have removed and why it did not, and `kran trim` exits 1
  (`incomplete`). Removal is the engine's stop (10 s grace) and then its
  remove, without `v`: the container's volumes stay, and so do its images.
  kran sends no signal of its own: where the engine cannot stop or remove
  one, the result says so for that container with the engine's words, the
  AppArmor label of its process where the node can read it, and the way by
  hand (`kill -KILL <pid>` as the account that runs the engine, "not root"
  said only on a rootless engine, the pid read again first: the line names
  the pid it had at the trim and when, for a restart of the container gives
  that pid to another process; then `docker rm`); the node keeps that line in its
  status for `kran doctor` while the container exists, and `kran trim`
  exits 1. On 2026-12-02 twelve sidecars ran `tcpdump` as their init, which
  the host's AppArmor profile `tcpdump` confines so that it takes signals
  only from unconfined processes; the rootless engine (`rootlesskit`) and
  runc are named profiles, so every stop and kill of the engine was
  refused, and a kill of the exact host pids by the engine's own account
  (unconfined) followed by `docker rm` removed them.
  Any other container a job creates through kran's Docker proxy (a test
  database for this job alone, a compose service it stops) gets at least
  the job's own score in its `POST
  /containers/create` (`applyOOMScore`; the proxy reads it from
  `KRAN_INIT_OOM_SCORE`, which kran-init unsets before the job starts): a
  higher score asked for is kept, a lower or negative one is raised to the
  job's, and `OomKillDisable` is dropped. With a score the proxy sends its
  own encoding of every create and refuses with 400 (`kran: the Docker
  proxy refused this container create (…)`) one that Docker could read
  otherwise than kran: not exactly one JSON object (`null`, an array,
  trailing data), a `HostConfig` that is not an object, or `HostConfig`,
  `OomScoreAdj`, `OomKillDisable`, `RestartPolicy` in any spelling but
  Docker's own (Docker folds case) or more than once, and the same for
  `Labels` whenever the proxy labels the create (`kran.created_by`: a
  `labels` Docker would take instead loses the label). It sends every request with `Connection:
  close`, one request per connection, so nothing follows a request unread.
  Updates, execs and every other request pass unchanged. On rootless Docker
  kran sets only a borrower's 1000 (and the proxy raises what a borrower
  creates to it): a raise above the daemon's own score needs no privilege
  (measured 2026-12-01 on a rootless node: a container inherits 200, and
  `--oom-score-adj 1000` reads back 1000), while 900, 500, 100 or 50 may
  lie below the inherited score and be refused, so the others keep it and
  a borrower still goes first. The score is given only at create time (the `docker
  run` of a job container kran creates, a job's create request through the
  proxy): never with `docker update`, never through `/proc`, never to a
  container kran finds or did not start.

  This order is a default against accidents (a runaway test, a forgotten
  container), not a fence against a job that wants out: Docker's own
  socket is in every job at `/run/kran/docker-host.sock` (a client using it
  gets whatever score it asks for), a privileged `exec` or container can
  re-score itself, `docker build` steps run at BuildKit's (dockerd's) own
  score (-500 on Docker's systemd unit, below the machine's containers;
  the build API has no score option), and swarm services
  (`/services/create`) are not rewritten. A fence would need the real
  socket kept out of jobs (§9).

  Whether an OOM end was the job's own cap or the machine (its VM, its
  kran.slice) running out as a whole is read, not guessed: the job
  cgroup's `memory.events` counts in `oom` the hits of the cgroup's own
  limit and in `oom_kill` every kill, a wider OOM's included, so a kill
  without a hit of its limit is a wider OOM. The supervisor reads them for
  a native job from its own job cgroup at the step's end, and for a
  container on a Linux host from the container's cgroup as the kernel
  changes them (an inotify watch: cgroup v2 notifies the file) and with
  every sample, since the cgroup goes with the container; a loaded machine
  that samples late still reads the kill as it happens. The machine ran out, exactly, when
  the counters say so, when the job's cap is at or above all the memory of
  the kernel it runs on (the VM's on a Mac: a `--mem 8G` job in a 7.7 GiB
  VM keeps its ask as its cap, which can never be reached first), or when
  the job has no cap of its own. Such an end is reported as `the kernel's
  out-of-memory killer ended the job on mac: mac's Linux VM ran out of
  memory as a whole and took this job, not the job's own cap (…); kran
  starts it again where its caller allows`, exit 137, and is the machine's
  books (`Exit.runtime_oom`, with `evicted`), not the command's: its origin
  starts it again like a lending end (§6.1 step 8: where the caller allows
  it, firm: never on lent memory, at most twice), with a restart mark and a
  notice that say the machine ran out (`… ran out of memory as a whole
  and its kernel took this job`), and a job that may not start again ends
  as kran's (125) saying so. Its curve family is careful as after a
  lending end (§6.3). A native job without a cap is started again at most
  once, and not at all when it used the most memory of the jobs in its
  slice at its last sample (it read its siblings' `memory.current` with
  each sample): it most likely filled the slice itself, and a restart would
  do that again to the others; it ends as a failure saying so and asking
  for a cap. Without the counters (a container in a Mac's VM, whose cgroup
  kran cannot read; a container whose last read came before the kill) a
  container the OOM killer ended while its measured peak was below half
  its cap is reported as before, `… ran out of memory and took this job
  (its highest measured use was 1 GiB of its 8 GiB cap)`, exit 137, and is
  not started again: a job that jumps from under half its cap to the cap
  between two samples reads the same.

  kran keeps its three kinds of end apart, and apart from a job's own cap,
  in each job's record (`evicted_by`, one entry per earlier attempt;
  `ended_by` for a last attempt kran ended and did not start again:
  `lending`, `hold`, `runtime_oom`, `pressure` (a squeeze, §6.3), and `own_cap` for a job that hit its
  own memory cap, `Exit.own_cap`, which is the command's need and never
  started again) and in what each machine counts since its local midnight
  (`evicted_today`: lending ends only; `runtime_oom_today`: the machine
  ran out; `own_cap_today`: own caps; `hold_loans.evicted_today`: hold
  ends), and `kran status` says them apart (`… ended for lent memory
  today`, `… ended as the machine ran out of memory today`, `… hit their
  own memory cap today`, `… ended for the held class today`): a watch of
  lending counts only lending ends. Local and native jobs on Linux keep the score they inherit (a
  systemd scope takes no `OOMScoreAdjust`).
* Why a job ended: a job whose scope, job cgroup or container saw the
  kernel's OOM killer end a process (systemd's `Result=oom-kill` of a local
  scope, read at every ending since systemd then stops the rest of the scope
  with TERM; `memory.events` `oom_kill` of a remote job cgroup; Docker's
  `OOMKilled`) gets the reason `the kernel's out-of-memory killer ended a
  process of the job on server: the machine ran out of memory (the job has no
  memory cap of its own); journalctl --user -u kran-local-<id>.scope shows
  more` (on a Mac: `mac's Linux VM ran out of memory`); with a cap, the
  cap message above. A job ended by a signal kran run (or the origin, for a
  remote job) did not pass on gets `job ended by signal TERM on server` (not
  for `PIPE`, nor `INT`, `QUIT` or `HUP` of a job on a terminal). The reason
  is `kran run`'s `kran:` line, `kran jobs --why`'s column and the line
  `kran logs` prints after the output of a job that did not succeed. A local
  scope that failed is reset so no failed unit stays behind.
* Pipe limit: every job of a node runs as one user. Once that user's pipes
  hold `fs.pipe-user-pages-soft` pages (the kernel default 16384, 64 MiB),
  every new pipe gets a single page, and a program writing more than 4 KiB
  into a pipe nobody reads yet blocks until its time limit. Each Linux
  runtime reports the value of the kernel its jobs run under
  (`Runtime.pipe_user_pages_soft`: the host's; on macOS the Docker VM's,
  read through the sync helper with the 5-minute slot check, 0 until one
  ran) and `kran doctor` shows it per node, warning at the default with
  where to raise it to 262144 (a Linux host: a file in `/etc/sysctl.d`; a
  Docker VM: its own start-up, e.g. Colima's `provision` in
  `colima.yaml`). kran never changes a kernel setting itself: it does not
  own the Docker VM (Colima, Docker Desktop do), and its job containers get
  no privilege to set a non-namespaced sysctl.
* Disk short: a remote job that fails (exit ≠ 0) while a disk it writes to
  was full keeps its exit code, but the supervisor marks it
  (`Exit.DiskShort`, `disk_short` in the job and the `exit` event) and the
  reason says so (`kran: disk short: the Docker disk on mac had 300 MiB
  free when the job failed; rerun it`). The disks kran reads are the job
  dir's, and the slot's or, in the volume layout, the Docker disk through the
  sync helper. With an ENOSPC message in the output (`No
  space left on device`, `ENOSPC`) the job is disk short when any reading
  found less than the floor (`proto.DiskFloor`, under which kran starts no
  job) or fewer than 1024 inodes free; with no message, only when less than
  1 GiB was free at the job's end. A job gives its space back as it ends (its
  cleanup, a container's `/tmp`), so kran reads the disks when the output
  first says it (per step: a setup's reading does not count for the command),
  before it removes the container of a failed job, and at the end. Any of
  these readings that fails or times out keeps the warning and names the disk.
  Only when every reading found room is the reason a note with the least free
  space read and when (`the job's output mentions no space left on device;
  the least kran read was ...`, `disk_short` false): space freed before a
  reading is not seen, so the note does not claim the disk never ran full. A
  job that exits 0 gets nothing. The earlier readings never mark a job
  without the message. Nothing reruns a disk-short job by itself
  (`--rerun-evicted` covers kran's memory lending only).

### 6.9 Draining (pausing) a machine

A draining machine finishes its running jobs and takes no new job from any
machine. `kran drain <machine>` (alias `kran pause`), `kran resume
<machine>`, the `d` key of `kran top` and the dashboard's Drain/Resume
button act on the machine they name, typed on any machine linked with it:

* Its own name: the daemon drains or resumes itself.
* A linked peer's name: the daemon asks that peer over the link
  (`node.drain`, body `{on}`, §8.3) to drain or resume ITSELF. The peer
  records who asked (the name the asker is linked as) and when (its clock),
  and answers with its state. Its status stream carries `draining`,
  `drained_by` and `drained_at`, so every machine linked with it shows it
  draining, with the same reason (`laptop is draining (drained from desktop
  at Nov 19 14:03; undo: kran resume laptop)`), and no scheduler places on it.
  A resume also lifts a drain the asking machine holds for it itself.
* `--here` keeps the effect on the machine where it is typed: it stops (or
  starts again) sending new jobs to that peer; other machines are not
  affected. This was the only meaning of a peer's name before; an older
  kran still does exactly this.
* The machine cannot be asked (not connected, or its kran is older and
  answers `bad_request`, unknown method): a drain is held here only, a
  resume lifts only what is held here. Both say so and fail (the API with
  HTTP 409, the CLI with exit 1): `laptop runs kran 0.1.12, which
  does not know this yet (…); drained here only: desktop sends it no new jobs,
  other machines still do`.
* The result is the named machine's state afterwards
  (`proto.DrainResult`). A call whose outcome is not the state asked for
  fails with the reason; a resume never reports success while the machine
  still drains. Nor while a linked machine still holds it with a drain of
  its own (a `--here`, or an earlier fallback): every `mesh.nodes` answer
  says, per machine, whether the answering machine holds it (`held_here`),
  so a resume, also one typed on the machine itself, names who still holds
  it (`laptop takes jobs again, but desktop still holds it with a drain of
  its own (drained from desktop only)`, exit 1) and, on success, which
  linked machines could not say (not answering, or older).

The drain is the drained machine's own state, kept in its store: it
survives a restart of that machine (with who and when) and is not touched
by a restart of the asker. `accept.start_drained = true` makes a machine
whose own state was never set by a drain or resume start drained (`drained_by`
`config`), so a machine joins the mesh without taking a job; the first
resume, from anywhere, lets it take jobs, and from then on the last drain or
resume holds across restarts. A drain held here for a peer is kept in this
machine's store as before.

Who may: every machine linked with the named one, in either direction. A
request is served only on a session past `hello`, which only a machine in
this machine's `peers.toml` passes (§9); a machine linked one-way (it
only receives) is drained over the session its sender opened, and it can
drain its sender over the same session. A machine with no link to it has
no such session. `accept.pause_from = ["name", …]` narrows it: only the
machines named may drain or resume this one (its own user always may); any
other gets `pause_refused` (`server takes a drain or resume only from desktop
(its accept.pause_from); laptop may not; nothing changed`) and nothing is
held anywhere. A request passed on through a relay (§6.10) is judged by the
machine it was passed on for. Use it for a machine others depend on.

Mixed versions (from `TestE2EDrainAcrossVersions`, real binaries):

| asker | named machine | `kran drain <named>` typed on the asker |
|---|---|---|
| new | new | the named machine drains itself; every linked machine sees it |
| new | old | held on the asker only; exit 1 with "does not know this yet; drained here only" |
| old | new | held on the asker only (the old meaning), exit 0 |
| old | old | held on the asker only (unchanged) |

An older asker's `kran resume` of a machine that drained itself still
prints "accepts jobs again" and changes nothing there: that is the older
asker's own code; upgrading it ends that.

### 6.10 The whole mesh in one view (one hop)

`kran status`, `kran top`, the dashboard and `/api/v1/state` show this
machine, the machines it links directly, and the machines THOSE link that
this one does not: every `MeshEvery` (5 s) the daemon asks each connected
peer `mesh.nodes`, bounded by `MeshAsk` (3 s) per peer, all peers at once.
A peer answers with the machines it links directly, as it sees them, never
with what it sees through others, so the view reaches exactly one hop.

* Such a machine appears once (through the first linking peer by name),
  never this machine or a directly linked one, so a ring of links shows
  no loops. It carries `via` (the peer) and the reason `seen through c`
  (`kran status` adds `(through c)` to its name). Its figures are the
  peer's view: shown, never used.
* Nothing is placed on it: the scheduler never learns of it. `--node` of
  such a machine is refused like an unknown name; link it to run jobs
  there.
* When the peer is not connected or has not answered for 3 `MeshEvery`,
  the machine is shown `offline` with `not seen: only c links it, and it has
  not answered since …` (or `c and d link it, and none has answered since …`), with nothing
  free and no running jobs. In this case only, `via_stale: true` tells the
  dashboard to show the machine as **Unknown**, with the relay and time
  of the last report. A current report of an offline machine still shows
  **Offline**. Relays that answered recently go first: a
  machine two peers link is shown live, and paused, through the one that
  answers.
* A drain or resume of it (§6.9: CLI, `kran top`, the dashboard) goes to
  the peer as `mesh.drain` `{on, node}`; the peer asks the machine with
  `node.drain` `{on, for}`, and the machine records `a through c` as who
  drained it. Of that, `c` is the machine's own reading of who asked (the
  session's linked name); `a` is what c wrote. A kran relay writes the
  name of its own authenticated session with the asker, but a relay that
  runs other code could write any name: `drained from X through Y` vouches
  for Y, and for X only as far as Y is trusted. The same holds for
  `accept.pause_from` judging a passed-on request by X (§6.9). A request that came that way is never passed on again, and it
  never changes the relay's own `--here` hold of that machine (that is its
  user's): a resume says when the relay still holds it, and when the
  machine cannot be asked nothing is held anywhere ("nothing changed").
  `--here` does not apply (nothing goes there from here anyway).
* A peer that does not know `mesh.nodes` contributes nothing (asked again
  after a minute); one that does not know `mesh.drain` makes a drain
  through it fail with `… cannot pass a drain on yet; nothing changed`.

**The jobs of the machines it shows.** In the same round, with the
same bounds, the daemon asks each connected peer `mesh.jobs`: the peer
answers with its OWN running and waiting jobs (origin = the peer), exactly
as its `kran status` shows them: state, where it runs, asked / booked /
uses, why it waits, its place in the peer's queue, how long it has waited,
and the command as its origin shows it. Never the jobs of other origins it
runs as a target from its own records. Left out: the
environment and the description of the origin's user and tools; at most
`proto.MeshJobsMax` jobs (placed first, then the queue), with a count of
the rest. Beside them (`linked`, with `linked_more`) it passes on the jobs of the other origins it
links directly as it shows them now, with their `stale` and `seen_at`
(from its last round: nothing is asked for the answer, so no ask fans out
further), at most `proto.MeshJobsMax`; never what it sees through others:
one hop, exactly as with machines. A laptop linked only with gx10 so sees
every job of every machine it shows, also those sent from devmac to
mariuspc. The command line goes to every machine one hop away: machines of one
mesh already run each other's commands (a link is that trust; §9, "What a link allows").

* Each origin is shown from one source: its own answer while it is
  connected and answers, else the first such peer (by name) that passes
  its jobs on, marked `via` (`kran status`: `of devmac (through gx10)`),
  else its own last (stale) answer, else the passing peer that answered
  last. Jobs a peer passes on stale stay stale; a peer that stops
  answering makes what it passed on stale too. A stale job is left out
  once its `seen_at` is `proto.MeshJobsKeep` old, whoever passes it on. A
  peer never passes the asker's own jobs back to it.
* The trust this adds: an origin's command lines and owner names reach
  the machines its linked machines link, which it may not link itself,
  and it cannot keep them from there. kran's mesh is one owner's machines
  (§9, "What a link allows"), and a machine one hop away can already
  pause the origin through the machine in between, so showing it the
  origin's jobs is accepted; a mesh of several owners should not link a
  machine with two of them.

* `/api/v1/state` carries them as `mesh_jobs` (each a job with `origin`,
  `seen_at`, `stale`, `via`), apart from `jobs`; the dashboard gets
  `mesh.jobs` events when they change. `kran status` lists them after this
  machine's own, the ID marked `of <origin>`, and `(here)` after the
  machine of every job that runs on this one; `kran top` marks the command
  `of <origin>:`; the dashboard's running and waiting lists show every
  machine's jobs with an Origin column, filter "This machine's only"
  (remembered per browser). The dashboard's machines draw every job it
  shows in the machine it runs on, whoever sent it, by owner, so every
  machine's dashboard looks like the origin's; what a machine's allocation
  holds beyond the jobs shown is "other machines' jobs not listed here".
  The dashboard counts only current job reports as active or waiting.
  A stale job of another origin is listed under Last known with the time
  of the report and left out of the resource strips, and only
  the allocation and this machine's own jobs say a machine is
  overcommitted (another origin's list may be a round behind). A click
  on another origin's job leads to its row (the filter is switched off
  when it hid the row); only this machine's jobs have details here.
  This machine's berth, its own jobs ("this machine") and the jobs running
  on it ("here", whoever sent them) are marked apart from the others.
* Shown only: the scheduler never learns of them, and nothing here cancels
  them, changes their priority or follows their output (`kran cancel`,
  `kran top` and the dashboard say to use kran on the origin). No link rule
  lets another origin act on a job.
* An origin that is not connected or has not answered for 3 `MeshEvery` has
  its jobs shown `stale`, with `seen_at` (`kran status`: `as c showed it at
  09:12:03Z (no answer since)`), for `proto.MeshJobsKeep` (1 min); then they
  are left out. A peer that does not know `mesh.jobs` (older kran) adds no
  job (asked again after a minute or on a new session). Both machines must
  run a kran that knows it: the answering origin and the asking one; a
  peer older than `linked` passes no other origin's jobs on.

### 6.11 What a machine takes (`accept.pinned_only`, `refuse`, `take`)

A machine may say which jobs of OTHER machines it takes; its own jobs
(submitted on it) are never judged. (What forwarded variables those jobs
get there is `accept.env_allow`, §6.5; it refuses no job.) The rule has three parts, all
optional; an empty rule takes everything, as before:

* `pinned_only = true`: only jobs that name it (`kran run -n <it>`).
* `refuse = [terms]`: never a job that matches one of the terms.
* `take = [terms]`: when set, only jobs that match one of the terms.

A term is `key` (the job carries label `key`, any value), `key=value`
(that label with that value; `kran run --label key=value`), or
`owner:<x>` (the job's owner kind, `human`, `claude`, `codex`, `agent`,
`ci`, or its owner ID exactly, as `KRAN_OWNER` sets it; never the free-text
display name). A refusal
is one sentence: `laptop does not take jobs with class=ci (its
accept.refuse)`, `laptop takes only jobs that name it (kran run -n
laptop; its accept.pinned_only)`.

The rule is enforced twice:

* By every scheduler that would place there: the machine's status carries
  `accept_rule`, and a machine whose rule refuses a job is simply not
  considered for it (the job goes elsewhere or runs here, never waits for
  it). A job that may run only on machines that refuse it (pinned with
  `--node`, or `--remote` with every other machine refusing) fails at once
  with their sentences.
* By the machine's own admission (`admit`, and again at `job.start` from
  the job's spec), so an older or misbehaving origin cannot place what it
  refuses: code `refused`. An origin that does not say the job's labels
  and pin in `admit` (older than this version) gets `refused` with
  `laptop takes only some jobs (its accept rule) and cannot tell whether
  this is one: desktop runs an older kran that does not say; upgrade it` when
  the rule depends on labels or the pin (a rule on owners alone is judged
  from what every origin sends). An older origin treats `refused` as a
  failed start: the job is excluded from that machine and placed elsewhere
  or here, a pinned one fails at once; it does not loop. Its breaker on
  that machine may open after three refusals in a row, which only keeps it
  from trying there for a while.

`kran status` shows the rule in a few words (`takes only jobs that name it;
refuses class=ci`). A machine older than this version has no rule and
takes everything.

Why the machine says it and not the caller: a caller-side constraint
("only on machines that will not sleep") needs every caller to know and
send it, and protects nothing from a caller that forgets or is older; a
rule on the machine holds against every caller at once and needs no
change in callers. The two do not exclude each other: a caller that wants
fixed machines already has `--node`, and labels let a caller mark a class
of jobs that machines can refuse.

### 6.12 Room held back for a class of jobs (`[accept.hold]`)

A machine may keep room for one class of jobs that must start at once
when they come, and still let every other job use it. `[accept.hold]`
names the room (`cpus`, `mem`) and the class (`for`, terms as in §6.11).
A job of the class may use the whole machine; any other job, the
machine's own included, fits there only while that room stays free after
it. One hold per machine; nothing running is ever stopped for it.

* How it is counted: in every check of whether a job outside the class
  fits (placement, the wait estimate, the short-job rule, passing a
  waiting job, the room of a VM runtime and the host memory it charges,
  the machine's own admission), its need counts as its own plus the held
  room; it is booked with its own size. The held room is exact: the CPU
  overcommit (§6.1, × 1.25) applies to the job's own CPUs and never to the
  held part, so a job outside the class fits only while `own ≤ (free −
  held) × 1.25` (CPUs) and `own ≤ free − held` (memory). On a machine with
  22 free CPUs and 12 held, jobs outside the class get at most 10 × 1.25
  booked CPUs, never the 14 that overcommitting the held room let in. The
  short-job rule's double CPU overcommit (§6.3) never applies to a job the
  machine holds room back from. A job of the class fits against the whole
  free room, as any job does.
* What is held while the class runs: the held room is the hold less what
  the class's jobs already booked on the machine, never below nothing
  (`held = max(0, hold − class bookings)`, CPUs and memory each). So the
  hold and the class's running jobs together keep `max(hold, class
  bookings)` from other jobs, not their sum: a hold sized for the class's
  whole need does not double while the class runs. The machine counts its
  class bookings (every origin's jobs, by the facts each admission
  carries) and says them (`hold_in_use`); a scheduler adds its own jobs
  there that the report does not list yet. Against a machine that does
  not say it (older), a scheduler counts only its own class jobs there. A job larger than any machine never runs alone on one that holds
  room back from it.
* Enforced twice, like §6.11: by every scheduler (the hold travels in the
  machine's `accept_rule`) and by the machine's own admission, which
  refuses such a job with code `busy` and the reason (`server: needs 4 CPUs
  and 2.0 GiB, has 14 CPUs and 40.0 GiB free, but it holds 12 CPUs and 10.0
  GiB back for jobs with class=ci`). An origin, also an older one, treats
  that as a full machine: the job goes elsewhere or here; a job pinned
  there waits for room and says why. An origin that does not say the job's
  labels (older than §6.11) has its jobs judged as outside the class.
* What others see: `free` stays the machine's whole free room (what a job
  of the class gets); `free_outside_hold` is what any other job may use.
  `kran status`: `… · 12 CPUs, 10.0 GiB held for class=ci (6 cpus, 30.0 GiB
  free for other jobs)`, where "free for other jobs" is the free room
  less what is still held (above).
* A machine older than this version holds nothing back.

**Other jobs elsewhere while the class runs (`prefer_elsewhere`).** With
`prefer_elsewhere = true` (default off), while a job of the class is
booked on the machine (its class bookings, `hold_in_use`, above zero), a
scheduler places a job outside the class on another machine where it fits
now, as it places a loan last: the machine is the job's last choice, never
a refusal, so a job that fits nowhere else still goes there, and the
origin's preference for itself does not take the job to it while another
machine fits. A job of the class, and every job while no job of the class
is booked there, is placed as before. The hold travels in the
`accept_rule` (`prefer_elsewhere`), so every scheduler sees it; a
scheduler older than this ignores it. Why (2026-11-30, devmac): other
sessions' container jobs ran beside the land gate's walls job and filled
the Docker disk until the gate's next walls job went to a slower machine.
Within the scheduling pass that places a job of the class, the class's
booking is not counted yet for the jobs placed after it in that pass.

**Lending the held room (`lend_to_restartable`).** A machine may lend its
held room to jobs outside the class while no job of the class needs it
(off by default; nothing changes without it):

* Who borrows: another machine's job (never one the machine's own CLI runs)
  that may be started again (`JobSpec.MayBorrow`: `rerun_evicted`, no stdin,
  not `--firm`), estimated to end within `lend_max_run` (default 10 min),
  ended for the class fewer than `proto.MaxHoldEvictions` (2) times (one
  ended that often borrows only on a final loan, below), that
  fits nowhere without a loan, and that fits inside what is left of the
  held room in every dimension the hold holds: a loan never takes more than
  the held room (the loans together stay within it). Its origin places it
  there "on loan"
  (`Requirements.HoldLoan`) only when the machine says it lends now
  (`hold_loans.open`); the machine's admission judges it again. A loan is
  first in the kernel's kill order (`Placement.Borrows`).
* When: no job of the class runs there and the last one ended at least
  `lend_after_quiet` ago (default 3 min; the daemon's start counts as an
  end), or a job of the class runs there and lends what it leaves: the held
  room less the class bookings, less room for one more side of the class
  (as much as the running ones book, at most half the hold; a docs side
  beside walls), is lent to jobs that may be started again; a new class job
  ends them as any other time. Held whole for what cannot start, devmac's VM
  stood idle beside waiting jobs on 2026-11-27.
* `class_at_once` (1 or 2; unset: 2) says how many jobs of the class the
  machine expects to run at once. 2 keeps the room for one more side from
  loans while one runs, as above. 1 keeps none: while a job of the class
  runs, the whole held room it leaves (`hold − class bookings − loan
  bookings`) is lent, and a second job of the class ends loans at once as
  the first does after a quiet time (admitted in the same call, its command
  started once the loans it ended are gone). Lends still go only to jobs
  that may be started again, within `lend_max_run`, and never beyond what
  is left of the held room. The setting travels in the hold's lending rule
  (`lend.class_at_once`, omitted for 2); an origin older than this keeps the
  side, so it places fewer loans than the machine admits, never more. Why
  (2026-12-03, devmac, `MEASURE` of the week before): the land gate ran one
  job at a time for 99.91 % of the 86.6 hours it ran there (two at once for
  4.7 minutes: a walls and a docs job that arrived in the same second, and
  two 1-second probes), while the kept side (8 CPUs, 12 GiB beside walls of
  a 16-CPU, 24 GiB hold) left a loan 0 GiB on average and ten jobs that may
  be started again waited 2–22 minutes; none of the 106 loans ended for the
  class that week was ended by a class job that came beside a running one.
  While a job of the class runs, the machine says what a new loan may still
  take and what it keeps for one more (`hold_loans.beside`: `room`, `kept`,
  `class_at_once`); `kran status`: `… beside the class's running job it
  lends 6.8 cpus, 11.5 GiB more of the held room, keeping none for a second
  one (class_at_once = 1: a second ends loans as the first does)`. Short
  probes of the class are jobs of it: under `class_at_once = 1` a probe
  arriving beside a running walls job ends a loan (on devmac about twice a
  week, by the week measured; the loan starts again and its hold-eviction
  count rises). Only 1 or 2 are accepted (an explicit 0 is refused), and 1
  only with `lend_to_restartable` (it would do nothing without it). A waiting
  job's reason names the kept room and the setting that lends it. The key
  pins the machine to this version or newer (an older daemon refuses an
  unknown key and does not start): remove it before going back. Every connected linked
  machine must also say `knows_hold_loans`. A job
  that kept running over a restart or an upgrade of the daemon is judged by
  its facts (labels, pin, owner: the node's record of it keeps them since
  §6.11) against the rule now, whatever version admitted it; a record older
  than that keeps none, and the job is judged outside the class, as an
  older origin's job is at admission (its booking still counts). A loan
  that kept running stays a loan (the record keeps `hold_loan`): a job of
  the class arriving after the restart ends it as any other.
* How it counts: loans sit inside the held room, so what is still held
  from other jobs is `max(0, hold − class bookings − loan bookings)`: the
  room beside the hold is what it was. A job of the class is judged
  against the machine without its loans, by every scheduler and by the
  machine's admission, in every bound a loan holds: its booking (ledger,
  CPUs), its ask (the ask bounds), its memory in the live figure of the
  pool that holds it, the host's live figure, the VM's growth claim and the
  host's reserve guard, the job count (`accept.max_jobs`), and its
  workspace slot (its repository and slot location travel in
  `hold_loans`). A reservation a waiting job of the class makes there holds
  the machine for every other job too. `free` and `free_by_runtime`, what a
  job of the class gets, count the loans as free.
* The memory a loan uses comes back too, not only what it has not used
  yet: what it uses now by the node's reading of it (`hold_loans.jobs[].used`
  for another origin's loan), not capped at its booking, since it gives
  back the pages it holds, also beyond its booking. A loan on the host gives
  the host's live figure what it uses. A loan in the node's VM gives the VM
  its booking or its use, whichever is more, and jobs in the VM what it
  uses, as pages the VM holds, which the next jobs in the VM take first and
  so take that much less from the host. A job on the host gets nothing from
  them, also where the VM hands what its guest frees back to the host
  (`vm_returns_free`): the host has them only after the guest freed them
  and the VM handed them over. The use counts only for a loan placed before
  the host's last sample: the sample did not see a later loan's use, and its
  whole booking still counts there as not used yet. The host's live figure,
  the "its Linux VM would take N more of it" charge, the reserve guard
  (`placed`) and the guards that charge a job in the VM in full (VM not
  measured from inside, host short, pressure not reported) all count it;
  the host's own pressure verdict is a reading and changes only with the
  next one. Why (2026-12-01, macbook-main): a VM whose holdings are not
  measured, a loan using 10.6 GiB of its 11, and a 13 GiB job of the class
  0.3–0.9 GiB short of the Mac's live memory for five minutes; the loan was
  never ended, because a loan ends only when the class's job is admitted.
  What this costs: the job is admitted before those pages are free, but its
  command starts only once every loan it ended is gone (below), so nothing
  runs on their memory while they hold it; a loan whose KILL works is gone
  in seconds (median 1.05 s, at most 5.5 s measured), and then the job takes
  the pages it freed: no memory beyond what kran counts. A reading of the
  use taken after the host's sample can count up to the loan's growth
  between them (one 2 s interval) more than it gives back; the owner's
  reserve takes that.
* When the class comes: the admission of a job of the class that does not
  fit beside the loans (the loans that stay judged at their ask for CPUs:
  one booked low may grow back) picks loans one at a time until it fits:
  while its repository has no free slot, the newest loan holding such a
  slot; else the newest loan (the least work lost). It admits the job in
  the same call (a job of the class larger than the machine, which runs
  alone, ends every loan), keeping any loan picked first that the job
  turns out not to need beside the later ones (no loan ends for nothing;
  a job that does not fit even with every loan gone is refused, says so,
  names the loans and ends none) and ends them at once (KILL, no grace; a
  container by `docker kill`, a native job by its cgroup or process group;
  a loan not started yet loses its reservation and its origin's next step
  is told busy). The KILL is sent again at every sweep while the loan
  lives, and the machine names one that outlives 30 s. Loans already being
  ended count as gone for later jobs of the class (their room went to the
  job that ended them), but the class's command starts only once every
  loan being ended is gone. One that still runs 30 s after the class's job
  asked to start (a hung KILL: a `docker kill` that does not return, a
  process stuck in the kernel) keeps it from starting: the machine lets its
  reservation go and its start fails as busy, naming the loans, and its
  origin places it again, here (where the loans still being ended count as
  gone, so it waits again) or elsewhere. A job of the class never starts
  beside a loan it ended, so what it was admitted on is never held twice.
  The cost of a hung KILL to such a job pinned to the machine: it waits
  until a KILL works (each try 30 s, then the origin's pause before it asks
  again), or until its caller gives up. Its cap is read
  from a sample taken after they were gone; in a runtime with memory of its
  own, from a reading inside the runtime taken after they went, or else the
  runtime's figure with what they held added back (never more than the
  runtime's size). A job of the class the machine places on itself ends the
  loans it needs the same way (the daemon's next sweep sends the KILL). Why a loan is being ended is
  kept in the machine's record of it, so its exit says so after a restart
  too; a loan that finished by itself before the KILL reached it keeps its
  own exit. The exit
  says `Evicted` with `HoldEvicted` and why; the origin starts the job again
  in front of its queue (attempt + 1, `Requirements.HoldEvicted` + 1, not
  made firm; these ends do not use up `MaxEvictionRestarts`).
* Final loans: a job the machine ended `proto.MaxHoldEvictions` (2) times
  for the class (`Requirements.HoldEvicted`) is lent the held room only
  while the class is idle there, on a final loan: the class does not end
  it before `lend_max_run` has passed since it was placed, whatever its
  estimate, and may end it as any loan from then on; a job of the class
  that comes and waits for its room shortens that to `lend_yield_grace`
  (default 1 min) after its arrival, if that is earlier (its origin's
  queue time, sent as `waited_s` at admission, else the machine's first
  refusal of it; the origin judges each class job by its own arrival, the
  one it sends), counted from the arrival or the loan's placement, whichever
  is later, and never past `lend_max_run`; a node always sends
  `yield_grace_s` in its rule, and an origin treats a missing or zero one
  as a node that does not yield (an older kran), so the upgrade order does
  not matter; every text names that real end. Idle: the machine
  lends now (`hold_loans.open`), no final loan runs there (one at a time),
  no job of the class runs there, none waits in its own queue, none was
  refused there for room (`busy`, `max_jobs`) within `lend_after_quiet` (a
  refused job of another origin may still wait for the room; the machine
  sees nothing else of other origins' queues), and no final loan ended
  there within it (below); the origin adds that no job of the class is
  booked there by its view, none waits in its own queue that may run
  there, and no final loan of its own runs there. The machine says whether
  it takes one now (`hold_loans.final_open`, else `final_why`), and its
  admission judges it again; every other rule of a loan holds
  (`lend_max_run` for its estimate, inside what is left of the held room,
  first in the kill order).
* No final loan for: a job ended on a final loan (`hold_evicted` beyond
  2: it gets no held room again), and a job whose attempt ended for the
  class had run `lend_max_run` or longer (`Requirements.HoldEvictedRan`,
  the longest such attempt by its exit's wall time, else since its command
  started on the machine): its estimate leaves ended attempts out, so it
  does not bound such a job.
* How a final loan counts: inside the held room as a loan does, but until
  `lend_max_run` after it was placed, a job of the class is judged with it
  there, by every scheduler and by the machine's admission: no job of the
  class ends it, nor a linked machine that does not know loans, nor a hold
  that stopped lending; a job of the class that does not fit beside it
  waits, and its reason names it and from when the class may end it ("it
  waits for job w (the class may end it from 21:04:05Z) on a final loan of
  the held room"). From then it is a loan as any other: a job of the class
  that needs its room ends it at once, and its end says so ("it was on a
  final loan, which the class may end from lend_max_run (10m) after it was
  placed, and it gets no other"). The machine reports final loans apart
  from its loans while the class may not end them (`hold_loans.final`,
  each with `until`, from when it may), then among its loans; an origin
  reading a report older than `until` counts it as a loan from `until` on,
  and one reported without `until` as a loan at once. For its own final
  loan an origin counts from its placement until the machine reports it,
  then the later of that and the machine's `until` (the machine counts
  from its admission, after the workspace scan), so it does not send a job
  of the class there to be refused while the machine still keeps it out.
  An older origin counts a final loan's room as taken, never as the
  class's; an older machine reports no `final_open`, and no origin places
  such a job there: it waits outside the hold as before. A restored final
  loan stays final until `lend_max_run` after its admission (the machine's
  record keeps `hold_loan`, `hold_evicted`, `hold_evicted_ran` and
  `hold_from`).
* Why final, not "lent once more": a job lent again on the same terms
  would be ended again by the next job of the class and wait outside the
  hold once more, so it is never sure to finish; a final loan finishes
  when it ends within `lend_max_run`, and one that does not is ended as
  any loan and waits outside the hold from then on. What it costs the
  class: a job of the class that comes while one runs waits for it at most
  until `lend_max_run` (default 10 min) after it was placed, whatever the
  estimate says; one final loan at a time, and no new one starts there
  while the machine or the placing origin sees a job of the class waiting
  (refused there, or in either queue). A job of the class at a third
  origin whose own view keeps it from asking is not seen; so for
  `lend_after_quiet` after a final loan ends, the machine takes no new one
  (`final_why` says until when), and such a job gets the room first: the
  class waits for one final loan at a time, never a chain of them. The
  cost to a job ended twice: on a machine where final loans follow one
  another, it may wait that quiet time. Why (2026-12-05, devmac, a hold of
  16 CPUs and 24 GiB for `lkland=gate`): two `--rerun-evicted` jobs of 6
  CPUs and 12 GiB, each ended there twice for the class, waited 1h40m+ for
  room outside the hold that never came, also while no job of the class
  ran or waited there. The reasons: placed, "on room devmac holds for jobs
  with lkland=gate, a final loan: it was ended there 2 times for the class
  and no job of the class runs or waits there, so a job of the class that
  comes waits for it; the class may end it from 21:04:05Z (lend_max_run,
  10m, after it was placed)"; waiting, "this job was ended there 2 times
  for the class, so it takes that room only while no job of the class
  runs or waits there, and the class may then end it only after
  lend_max_run (10m); now: job ci of the class waits for it here".
  `kran status` names each final loan and from when the class may end it.
* Versions: an older origin never asks for a loan (the machine holds the
  room from it as before); an older machine says no `hold.lend`, so no
  origin asks it. The use a loan gives back for the class
  (`hold_loans.counts_use`) needs both ends: an origin that counts it may
  ask an older machine for a job of the class that machine refuses as busy
  beside what its loans use, as before; the origin then names the loans and
  the machine's version in the job's reason. An older origin does not
  count it, so it asks a newer machine for such a job only when it fits by
  the older rule, as before. An origin counts another origin's loan's use
  only where the machine reports it (`used`). While a connected linked machine does not know loans, the
  machine lends nothing, says which one, and ends running loans at once
  (its jobs of the class could not see them as free).
* Why a job waits: one that may borrow but needs more than a loan may take
  is told which: "this job counts 4.3 CPUs where a loan may take 4", the
  memory, or both. A job of the class judged without the loans says its
  figures count them as ended and names them ("counted with the 2 jobs on
  its held room (a, b) ended").
* What others see: `hold_loans` (`open`, `why`, `counts_use`, each loan's
  job, booking, ask, use, VM and since when it is being ended,
  `evicted_today`, `final_open`, `final_why`, the final loans with
  `until`, from when the class may end each); `kran status`:
  `… · 10 cpus, 16.0 GiB of the held room lent to 3 jobs that may be started
  again (ended when the class needs it) · 2 jobs ended for the held class
  today`, or `held room not lent: <why>`.

### 6.13 Room a machine keeps free (`kran reserve`)

`accept.reserve_cpus` and `accept.reserve_mem` are a machine's own
headroom: no kran job is ever placed into it (§6.3), except a small job
that may run only on its origin, which may start on the origin under up
to half of it (§6.3, "Small origin-only jobs under the reserve"). The CPU
reserve is also kept physically from container jobs, by their shared
cpuset (§6.8, `accept.cpu_cap = "pool"`). They are the
default; `kran reserve <machine> --cpus N --mem SIZE`, typed on any
machine linked with it, sets the machine's reserve for every machine
(either flag alone changes only that part), and `kran reserve <machine>
--clear` returns it to its configuration. Say someone works on a laptop
beside the jobs: `kran reserve laptop --cpus 4 --mem 12G`. A machine with
`accept.cpu_pool = N` (§6.8) keeps at least its CPUs less N whatever the
reserve says: the CPU reserve in force (its capacity, its status, the
reply of `kran reserve`, and the room a small origin-only job may start
under) is the larger of the two.

It travels like a drain (§6.9, §6.10): its own name, the daemon sets
it; a linked peer's, the daemon asks the peer over the link
(`node.reserve`, body `{cpus?, mem?, clear}`), which sets its OWN reserve
and records who asked and when; a machine seen through a peer, the peer
passes it on once (`mesh.reserve`), recorded as `a through c`. Who may:
`accept.pause_from`, the same rule as for a drain (one rule for who may
change how a machine serves others); anyone else gets `pause_refused`
and nothing changes. A request passed on through a relay is judged by
the machine it was passed on for, which the relay names: it vouches for
the relay, and for that machine only as far as the relay is trusted
(§6.10). The machine keeps it in its store, so it survives
its restarts; it changes its capacity and its status reserve at once,
so new jobs meet it at once. Running jobs are never stopped for it: on
Linux, kran.slice's limit (what the machine can spare less the reserve,
§6.8) stays where it was when the reserve rises, so the jobs in it keep
all the room they had to grow; from there it falls only as their use
falls, to what they use plus that room, and goes to the new figure once
none of the jobs that ran at the rise is left (the slice's child
cgroups say which). A job that is still compiling or linking
when the owner raises the reserve keeps growing; only new jobs meet the
reserve at once. A machine that cannot be asked (offline, or older and answering
`bad_request`) changes nothing anywhere: the command says why and exits
1 (`laptop runs kran 0.1.12, which does not know this yet …; nothing
changed`). A reserve is the machine's own: there is no "here only"
meaning. A reserve of all the machine's CPUs or memory, or more, is
refused with its figures (`laptop has 12 CPUs and 48 GiB; a reserve of
4 CPUs and 64 GiB would leave kran nothing there; nothing changed`); to
take a machine out, drain it (§6.9).

`NodeState.reserve` is the reserve in force, `reserve_by` and
`reserve_at` who set it and when (absent: from the configuration).
`kran status` shows `keeps 4 cpus, 12.0 GiB free (set from desktop at
Nov 19 14:03; kran reserve laptop --clear)`; `kran top` and the
dashboard show it on the machine's row, and the dashboard changes it
beside the Drain button. An older machine shows its configured reserve,
as before.

### 6.14 Closed loopback ports (`internal/loopback`)

A connect to a port nothing listens on is refused at once, and programs
and tests rely on that. Under WSL2 with mirrored networking it is not for
127.0.0.1: the connect gets no answer and Linux gives up after about two
minutes (upstream: microsoft/WSL#10855; 135 s measured on 2026-12-01 with
Linux's defaults). `::1` and the machine's other addresses refuse there.
Container jobs run on the host's network (§6.8) unless they ask for one of
their own, so nearly every job on such a machine meets it, and a test that expects a refusal turns slow or fails on
its time limit with nothing that says why.

Each daemon reads this once at start and then every 30 minutes, on a
goroutine of its own that nothing waits for: one connect to 127.0.0.1 and
one to `::1`, each bounded by 2 s. It connects to port 1, then 2 and 3
only where something listens. These are privileged ports, as good as never
bound: where the fault was measured, a port that had been bound before was
refused at once, so asking the kernel for a free port and closing it would
hide the fault. Refused reads `ok`; no answer within the 2 s, `hangs`;
anything else (no `::1`, a connect not permitted, a listener on all three
ports), `unknown`.

`NodeState.loopback_refusal` carries the reading: `state` and `ms` for
127.0.0.1, `ipv6: {state, ms}` for `::1`, `wsl` (the kernel's release
names Microsoft) and `at` (when, by the node's clock). It is absent until
the first probe ran and from an older node, which both mean unknown; an
older origin ignores it. Only a `state` of `hangs` is announced (a hang of
`::1` alone is recorded and nothing more):

* `kran status`, on the machine's line unless it is offline: `closed
  127.0.0.1 ports do not refuse here (a WSL kernel; this is what mirrored
  networking does): tests that expect a refusal wait about two minutes;
  ::1 refuses`. "here" stands on the answering machine's own line; on any
  other it names the machine (`… do not refuse on <machine> …`). The end is
  said only of what `::1` read.
* `kran doctor`: a warning per such machine with the same words and, on a
  WSL kernel, the upstream bug's number.
* A job whose command runs there, on this machine or another, gets one
  notice in its output (`kran: closed 127.0.0.1 ports do not refuse on
  <machine> …`), once per job and machine (a daemon restart between two
  starts of one job forgets that it was told): for a job on another machine
  behind its running phase and before its first output (or before its exit,
  where a short command ended before that phase arrived), for a local one
  when `kran run` reports the start, which may follow the command's first
  output. A job that waits or never starts there gets none, so that no
  caller reads the line as kran's reason for that; a job that started may
  still end with it as kran's last notice. It is an ordinary notice: `kran
  run --quiet` hides it.

The parenthesis is said only on a WSL kernel and is an inference: kran reads
the kernel's release and that nothing answered, not the networking mode.
Mirrored networking is the known cause; a rule of another kind that swallows
the connect there would be described the same way.

The probe reads the daemon's own network. On a Mac that is the host's, not
the Linux VM its container jobs run in.

**Placing by it.** Only a job that asks, `kran run --needs
loopback-refusal`, is placed by the reading: never on a machine whose
127.0.0.1 `state` is `hangs`; every other machine, including one with no
reading, is placed on as usual (§6.3). Every other job is placed as if
there were no reading. A new reading of the daemon's own machine goes to
its scheduler at once. Before such a job fails because every machine it may
use reads `hangs`, those machines are read once more on demand (§6.3).

**What kran does not do.** It changes no route, firewall rule or network
setting, on the machine or in a job, it does not repair the fault, and no
scheduling decision rests on the reading except a job's own `--needs
loopback-refusal`. The owner of an affected WSL
machine has these cures; kran neither applies nor recommends one:

* A routing rule in the distribution, as root, that sends 127.0.0.0/8 back
  to Linux's own loopback (`ip rule add pref 0 to 127.0.0.0/8 lookup
  local`, made permanent at the distribution's boot). It is reported to
  break `localhost` between Windows and WSL in both directions, and the
  network stack is shared by the machine's WSL 2 distributions.
* A third-party tc/eBPF filter on the distribution's `loopback0` that
  repairs the refusal Windows sends. It claims to keep `localhost` between
  the two; it is code kran's authors have neither reviewed nor run.
* `networkingMode=nat` in Windows' `.wslconfig` instead of mirrored. It
  needs `wsl --shutdown`, which stops every distribution and running job,
  and a link to the machine's mirrored address then needs port forwarding
  or a new address.

### 6.15 A rootless container engine in a job (`--needs rootless-engine`)

Some jobs must start containers of their own: an image build, a test that
brings up a service, a runtime under test. The Docker socket a container
job gets (§6.8, §9) does that, but it is root-equivalent on the node, and a
job that must not have it (`--no-docker`) could start nothing: every
node's job container blocks user namespaces, which a rootless engine needs.
Measured on 2026-12-06 (one read-only job per node): on the Colima VMs
(devmac, the MacBooks, mini) Docker's default seccomp profile and AppArmor's
`docker-default` with Ubuntu's `apparmor_restrict_unprivileged_userns`
block them; gx10 and lk-land-01 restrict them host-wide; on mariuspc (WSL2,
no LSM enabled, user namespaces open) only Docker's default seccomp profile
does.

**The class.** `kran run --needs rootless-engine` puts a job in a class of
its own. Its container differs from every other container job's in exactly
these ways, and every other job's `docker run` stays byte for byte what it
was (`TestNormalJobDockerArgsGolden` holds them to the arguments of the
build before the class, 2cc2de8):

* **Its seccomp profile** (`--security-opt seccomp=<file>`), not Docker's
  built-in one and never `unconfined`: Docker's default profile, embedded
  (moby/profiles `seccomp/v0.1.0`, what Docker 29.2.1 builds in) and pinned
  by sha256 (a profile that does not hash to the pin is never used), with
  `unshare`, `clone`, `clone3`, `setns`, `mount`, `umount2`, `pivot_root`,
  `chroot`, the mount API (`open_tree`, `move_mount`, `fsopen`, `fsconfig`,
  `fsmount`, `fspick`, `mount_setattr`), `sethostname` and `setdomainname`
  taken out of every rule they were in and allowed by one rule without an
  argument filter. Docker allows them only to a container with
  `CAP_SYS_ADMIN` (`chroot`: `CAP_SYS_CHROOT`; `clone`: without namespace
  flags; `clone3`: not at all). The kernel still checks each against the
  caller's capabilities in the user namespace that owns what it changes: in
  the container's own namespaces, where the job has no capability, they
  fail as before; they succeed only in a user namespace the job made. Every
  one was needed for `podman run` (2026-12-06, one at a time: without
  `chroot` the image layer does not unpack, without the mount API crun
  cannot `open_tree` `/sys`, without `sethostname` the container's UTS
  namespace fails). Every other rule is Docker's (`TestRootlessSeccompProfile`):
  `keyctl`, `bpf`, `perf_event_open`, module loading, `kexec`, `ptrace` and
  the rest stay barred. The daemon writes the profile once into its state
  directory under a name of its content; the docker CLI reads it there and
  hands it to the engine, so a Docker VM needs no file.
* **No `no-new-privileges`.** newuidmap and newgidmap must map the job's
  subordinate ids into the user namespaces it makes, which needs
  `CAP_SETUID`/`CAP_SETGID` in the container's namespace: a privilege the
  kernel grants on exec only without no_new_privs. The class's image
  carries them as file capabilities (`cap_setuid=ep`, `cap_setgid=ep`), not
  setuid root, and has no setuid or setgid bit and no other file capability
  on its whole file system (stripped from `/` at the build, which fails if
  any other is left, and checked again by every probe): a setuid-root
  newuidmap would not work anyway (root without `CAP_DAC_OVERRIDE` cannot
  open the job's `/proc/<pid>/uid_map`, which the job's user owns), and a
  job may gain nothing else. The bounding set stays SETUID, SETGID and KILL
  (and CHOWN for a job the node gives a fresh home, §6.8, which kran-init
  needs to hand it the home; no file grants CHOWN, so the job cannot gain
  it), so neither helper, nor anything, can gain more. The volumes a job
  mounts (its workspace, the shared caches and tools, its `/tmp`) are not
  `nosuid`: nothing root-owned and setuid is written there (synced files
  keep `mode & 0o777`, mise runs as the job's user), and the class relies
  on that.
* **No Docker init.** Docker's `--init` (tini) stays root for the job's
  life; for the class it is left out, and kran-init, pid 1 while it runs as
  root, hands pid 1 to tini started as the job's user (in the class's
  image). Signals reach the job as before: tini forwards them (`docker
  stop` of a job of the class took 222 ms, measured), and it reaps orphans
  as pid 1. kran's own `docker exec` into the job's container (the tmpfs
  watch, §6.8) runs as the job's user for the class. So once kran-init has
  dropped, no process of the class's container is root (the probe checks
  it, `noroot`).
* **`--device /dev/net/tun`**: pasta, the engine's network, makes its tap
  device there (without it: "Failed to open() /dev/net/tun").
* **`--security-opt systempaths=unconfined`**: Docker masks parts of the
  container's `/proc` and `/sys` and mounts `/proc/sys`,
  `/proc/sysrq-trigger` and others read-only, and the kernel refuses a new
  procfs mount for a pid namespace while the visible one is partly covered
  ("mount `proc` to `proc`: Operation not permitted", measured); a nested
  container gets its own pid namespace and so its own procfs. Keeping
  `/proc/sys` read-only does not work: with it, neither a full procfs nor
  one with `subset=pid` mounts (kernel 6.17, measured), and podman fails
  with or without `proc-opts=subset=pid` and without its default sysctls.
  This is the class's one weakening that is not inside a user namespace:
  - `/proc/sys` and `/proc/sysrq-trigger` are writable for any process with
    uid 0 in the container's (the init) user namespace, and for the
    non-namespaced settings that check only that uid, that is the node's
    kernel (the WSL distribution's, the Docker VM's): every uid-0 process in
    the class's container is root of that kernel. There is one while
    kran-init runs, before it drops, and none after: no Docker init (above),
    kran's `docker exec` as the job's user, the job cannot get uid 0 back
    (no setuid file; the two helpers' file capabilities are theirs alone),
    and root inside a user namespace the job made is not uid 0 to the
    kernel's sysctl check. kran-init's root steps take nothing of the job
    but data: they run with a clean environment (only kran's `KRAN_INIT_*`,
    a fixed `PATH`, `LANG=C`) in `/`, the job's environment is kept in a
    root-only file and given back to the job's user only (§6.8), and every
    program they run as root is the image's own.
  - Unmasked for reading: `/proc/kcore`, `/proc/keys`, `/proc/timer_list`,
    `/proc/latency_stats`, `/proc/sched_debug` where the kernel has it,
    `/proc/scsi`, `/proc/acpi`, `/sys/firmware` and
    `/sys/devices/virtual/powercap`. Some are root-only (`kcore`, most of
    `/sys/firmware`), some world-readable (`timer_list` names the node's
    timers and tasks; powercap's energy counters are a known side channel).
    Information about the node's kernel, not a way to change it.
* **Its image** (`<ns>-rootless:<version>`, `runner-rootless.Dockerfile`):
  this version's runner image plus podman with crun, conmon and netavark,
  pasta (passt) and uidmap, without another network stack
  (containernetworking-plugins, iptables), with the setuid bits and file
  capabilities as above; about 110 MB over the runner image (measured on
  arm64). Built only on a node whose owner opted in, when its probe first
  runs or its first job of the class starts, so no other node pays for it
  and every other job's image is the runner image as before. Its own
  repository, so the runner image's pruning (§6.8) never mistakes it for an
  older runner image; the reaper removes the class's images of other kran
  versions (an older kran does not know the class, so an older one is no
  way back).
* **No Docker socket**: `--needs rootless-engine` implies `--no-docker`,
  also against a `.kran.toml` that sets `docker = true`, and the executor
  never mounts the socket into a job of the class. There is no need that
  asks for Docker, so no combination is refused; a socket and an engine of
  the job's own together would defeat the class.
* **kran-init** (`KRAN_INIT_ROOTLESS=<first id>`, set for the class only)
  writes `/etc/subuid` and `/etc/subgid` for the job's user (65536 ids from
  100000, or from 200000 when the user's own id falls in that range: each
  container has its own `/etc`, so jobs never clash). The range is the same
  for every job of the class and may overlap the ids the node's own
  `/etc/subuid` gives its user or another user (Debian's first range is
  100000:65536): files a nested container writes on a mount the job shares
  then belong to ids the node also hands out. Today a job sees only its own
  mounts, so this widens nothing; it is said so that nobody relies on the
  ids being the node's. kran-init also writes the engine's
  configuration: storage (`overlay`) under `/tmp/kran-engine/storage`, the
  job's own ext4 volume (§6.8) that goes with the container, no cgroups of
  its own (`cgroups = "disabled"`, `cgroup_manager = "cgroupfs"`), no
  keyring (`keyctl` stays barred) and events to a file.

AppArmor is left as it is: on mariuspc no LSM is enabled; elsewhere
`docker-default` denies the mounts and the probe reads `blocked` (below).
kran never changes a sysctl, an AppArmor profile, the Docker daemon or its
socket for the class, and never passes `--privileged`, `CAP_SYS_ADMIN`, an
ambient capability, `--userns`, the host's pid or ipc namespace or another
device.

**Cgroups.** The engine's containers get no cgroup of their own: they stay
in the job's container's cgroup, so kran's memory and CPU caps (§6.6, §6.8)
cover them, their use is the job's, and they end with the job's container.
Nothing is created through kran's Docker proxy, so nothing is left behind
there either (§6.8, "containers jobs leave").

**Fsync off.** The fsync-off filter (§6.8) sets no_new_privs on the job's
process to install itself, which would stop newuidmap: a job of the class
keeps fsync on, and on a node with `fsync = "off"` it says so at its start
(`kran: fsync stays on in this job: a --needs rootless-engine job keeps it
on …`). On mariuspc WSL's init holds the one seccomp listener, so the filter
was never installed there anyway.

**Opt-in and probe.** A node offers the class only when its owner puts a
file named `accept-rootless-engine` beside its `config.toml` (its content
does not matter; absent by default) and its daemon's probe reads `ok`. A
file of its own, not a key of `config.toml`: an older kran refuses unknown
keys and would not start, and it never reads this file, so a node rolled
back keeps running (without the class). `kran upgrade` (here, or `-n` a
linked machine) does not install a version that does not list
`needs.rootless-engine` (asked of that version's own binary, `kran internal
capabilities`) while the file is there, and names the file to remove: a
node does not lose the class without a word. The daemon reads the file at
start. Without the opt-in the daemon probes nothing, builds nothing and
sends no reading, its executor refuses a job of the class whatever an
origin placed, and the reaper removes the class's image (also this
version's). With it, the daemon
probes once at start (which a `kran upgrade` is), on a goroutine nothing
waits for, and again every 2 minutes while the reading is `unknown` (the
runner image is still being built, Docker does not answer, the class's
image could not be built); `ok` and `blocked` stand until the daemon starts
again. The probe is one throw-away container of the class's image with the
class's options (the same capability, profile, device and `systempaths`
arguments as a job of it), kran-init with the node's user and the class's
subordinate ids, 1 CPU and 512 MiB, and a script run as the job's user that
says `ok` or `fail <what it said>` for each check: `userns` (`unshare
--user`), `newuidmap` (both helpers in the image), `mapwrite` (`unshare
--map-root-user`: a uid map write), `subids` (`unshare --map-auto`: a map of
the subordinate ids through newuidmap), `procfs` (a new pid namespace with
its own procfs), `overlay` (an overlay mount on the job's `/tmp` in a user
namespace), `tun`, `engine` (`podman --version`), `image` (no setuid or
setgid file and no file capability but the two helpers' on the image's file
system), `sysctl` (the job's user cannot write `/proc/sysrq-trigger`,
`/proc/sys/kernel/core_pattern`, `hostname`, `modprobe` or
`/proc/sys/vm/drop_caches`) and `noroot` (no process of the container has
uid 0 in any of its real, effective, saved or file-system ids, pid 1
included). Every check `ok` reads `ok`; the first that failed reads
`blocked` with it (`procfs: unshare: cannot change root filesystem
propagation: Permission denied`); a container that did not start reads
`blocked` with Docker's error; a check the probe did not report reads
`unknown`. A failed build of the class's image (a pinned package the
mirror no longer has) is not tried again at every probe: it waits 2 minutes
after the first failure, doubling up to an hour, and the reading says until
when; a success, another image to build (a new kran version) or a daemon
start (which reads the opt-in anew) starts over. The probe's container carries the label `kran.rootless-probe`;
one that does not end within 2 minutes is removed by its exact name (the
reading is `unknown`, and asked again), and the reaper removes any such
container no probe runs any more.

`NodeState.rootless_engine` carries the reading: `state` (`ok`, `blocked`,
`unknown`), `why` and `at` (the node's clock). It is absent from a node
that did not opt in and from an older node; both mean the node does not
offer the need. `kran status` adds it to the node's line (`offers a
rootless container engine to jobs (--needs rootless-engine)`, `a rootless
container engine cannot start in a job there: …`, `its rootless-engine
reading is not taken yet`), and `kran doctor` reports it per node that sent
one (`ok`; a warning for `blocked`; `unknown` as information).

**Placing by it** is §6.3's `needs` rule for rootless-engine: only on a
node that reads `ok`, in its container runtime, never on the origin, never
by `kran run` on its own, and checked again by the node at admission and at
the job's start, from the spec its executor runs: the admission and the
start must both name the class or neither, and the node must offer it then.

**Which node.** mariuspc, the only one where nothing outside the job's
container blocks user namespaces. Its WSL2 distribution is the class's blast
radius, not the Windows host: a kernel flaw reached through the user
namespace code owns the distribution, and with it its Docker (every job
there), kran's daemon, state and the machine's mesh key (which may drain,
place jobs on and set the reserve of the machines it links, §9). A job with
the Docker socket reaches as far already; a `--no-docker` job, the class's
comparison, does not. Its closed loopback ports hang (§6.14), which
a rootless engine's own network should be tested against. Every other node
must not opt in: on the Colima VMs and on gx10 and lk-land-01 AppArmor
blocks the class (the probe reads `blocked` there), and lifting that is a
VM- or host-wide change kran does not make.

**What was measured, and where.** On gx10 (Docker 29.2.1, kernel 6.17,
arm64), through kran's own container path with this version's kran-init and
the class's image built by the executor: the probe reads `blocked` at
`procfs` (AppArmor `docker-default`, as expected there; `image`, `sysctl`
and `noroot` read `ok`), and a job of the class gets everything above, its
container's processes all of the job's uid (tini as pid 1, the tmpfs watch,
the cache lock's holder, the job), but podman cannot mount its storage.
With the same arguments and only the host's already-loaded `podman`
AppArmor profile (unconfined, with `userns`) in place of `docker-default`,
standing in for a machine without an LSM, every check reads `ok` and
`podman run --rm alpine true` exits 0 as the job's user. Not measured on
mariuspc's kernel (x86_64, WSL2) before its owner opts in.

## 7. Public types (`internal/proto`)

See `internal/proto/*.go` — the source of truth. JSON field names are
`snake_case`. Times are RFC 3339 UTC. Sizes are bytes (int64). IDs are
lowercase base32 (job IDs: 10 chars, sortable by time).

## 8. APIs

### 8.1 Local HTTP API (unix socket and UI listener)

| Method | Path | Purpose |
|---|---|
| GET | `/api/v1/state` | `proto.State` snapshot (`nodes[].free` is the host pool; for a container job on a node whose runtime has memory of its own read `nodes[].free_by_runtime.container`, §6.3; `mesh_jobs`: the directly linked machines' own jobs, shown only, §6.10) |
| GET | `/api/v1/events` | SSE: `proto.Event` stream (`state` first, then deltas) |
| GET | `/api/v1/jobs?limit=&owner=&node=` | job history |
| GET | `/api/v1/jobs/{id}` | one job |
| GET | `/api/v1/jobs/{id}/log?follow=1&offset=` | output (SSE when follow) |
| POST | `/api/v1/jobs/{id}/cancel` | cancel (204); with `{"if_queued": true}` only a job not yet placed, answered 200 with `{"canceled", "state"}`; an empty body is the plain cancel, any other body that is not exactly that one field (damaged, cut short, unknown fields) is answered 400 and cancels nothing |
| POST | `/api/v1/jobs/{id}/priority` | `{priority}` |
| POST | `/api/v1/nodes/{name}/drain` / `resume` `?here=1` | drain or resume the named machine (§6.9): 200 `proto.DrainResult`; 409 `APIError` when the outcome is not the state asked for; an older daemon answers 204 and holds the drain here |
| POST | `/api/v1/run` | upgrade to run session (unix socket only) |
| POST / DELETE | `/api/v1/daemon/hold` | `{seconds, reason}`: hold new jobs before a restart (at most 15 min) / release (unix socket only) |
| GET | `/api/v1/version` | `proto.VersionInfo` |
| GET | `/` | UI assets |

### 8.2 Run session frames

`HTTP/1.1 Upgrade: kran-run/1`, then frames: `type:u8 | len:u32be | payload`.
Control frame payloads are JSON (`proto.RunFrame*` types); data frames are
raw bytes. Types: `submit`, `notice`, `decision`, `started`, `stdin`,
`stdin_eof`, `stdout`, `stderr`, `resize`, `signal`, `exit`, `heartbeat`,
`reattach`, `error`, `stdin_credit`, `stdin_resume`. See
`internal/proto/frames.go`. Input to a remote job (`-i`) is flow-controlled
end to end: `kran run` forwards stdin only below the credit's limit (the
job's consumed offset + 8 MiB), keeps what was not consumed, and sends it
again from `resume` after a lost connection; signals never wait behind
input. Input is never dropped silently: when it cannot be recovered, the
job's stdin is closed with a warning.

`stdout`/`stderr` also flow client→daemon for a job the CLI runs locally:
a copy of the child's output for the job history (`kran logs`, the UI).
The CLI sits between child and terminal (a pty with the terminal's
settings when the output is a terminal, pipes otherwise) and writes every
read to the real destination first, unbuffered; the copy goes through a
bounded queue (8 MiB) that never blocks the child: when the daemon falls
behind, data is dropped and `[kran: output truncated in history]` is
recorded instead. Frames are sent only after `started` (after `reattach` +
`started` on a new session) and before `exit`. The daemon appends them to
the job's spool (at most 64 MiB per job, then the same mark) and never
echoes them back to run sessions; older daemons ignore them.

### 8.3 Peer protocol

yamux session over the ssh stdio. Each yamux stream begins with a
`proto.PeerRequest` JSON line naming the method; owned by package A; the
target side delegates to `execenv.Manager` (§10). Methods: `hello`,
`metrics.subscribe`, `slot.acquire`, `slot.diff`, `blob.put`, `slot.commit`,
`job.start`, `job.attach`, `job.heartbeat`, `job.signal`, `job.resize`,
`job.cancel`, `slot.release`, `mesh.peers`, `node.drain` (§6.9),
`mesh.nodes`, `mesh.drain`, `mesh.jobs` (§6.10), `node.restarting` (§6.2),
`node.loopback` (a closed-port reading taken now, §6.14; any linked machine
may ask; an older peer answers unknown method). Version negotiation in `hello`
(major must match; minor may differ).

Workspace sync (protocol 1.1, `internal/daemon/syncproto.go`): a 1.1
target adds `"sync": 1` to its `slot.acquire` answer. The origin then
sends a `slot.diff` body `{format, hash, base}`: `kmf1` (the compact
manifest, zstd), `kmd1` (a delta against manifest `base`, zstd) or `same`
(no data; `base` = `hash`). The target keeps recent manifests by origin
and hash (it hashes them itself; an origin can only refer to its own) and
answers code `manifest_base` when it lacks the base or the result does not
hash to `hash`; the origin then sends `kmf1`. `SyncPlan.committed` tells
the origin the slot is already up to date. A 1.0 target (no `sync`) gets
zstd JSON and `slot.commit` as before; a 1.0 origin's body-less
`slot.diff` is read as JSON and its `slot.commit` after a committing diff
is a no-op.

## 9. Security

* No listening TCP except the UI on loopback (default). The API on that
  listener always requires the token (loopback TCP is open to every account
  on the machine): `kran ui` opens and `kran ui --print-url` shows
  `http://host:7270/#token=…` (token stored in state dir, 0600); GETs accept
  `?token=` (EventSource), mutating endpoints only the `X-Kran-Token` header.
  The unix socket needs no token. Static UI assets are public.
* Unix sockets 0600 in a 0700 dir. All state files 0600/0700.
* Peer auth = SSH with dedicated key + forced command + pinned host key.
  `restrict` disables forwarding/pty/agent.
* What a link allows, and nothing more: a linked machine may place jobs on
  this one (within `accept.*`), read its state and metrics and those of the
  machines it links, its own running and waiting jobs and those of the
  machines it links (§6.10), follow
  and stop the jobs it placed there, and
  drain or resume this machine or set its reserve, and, through it, those
  of a machine it links (§6.9, §6.10, §6.13): one hop, so linking two machines with a common one lets each pause
  the other. A machine linked with neither cannot. A link
  is the trust of one owner's machines in each other; there is no shell,
  no file access outside a job's slot, and nothing is relayed further than
  that one hop (jobs only to be shown, never to be acted on).
* Secrets never synced (§6.7) nor forwarded (§6.5) by default.
* Jobs run as the node's user, never root; the daemon refuses to run as
  root (`kran daemon --allow-root` overrides) and `kran service install`
  never installs one that would. A container job starts as root in its own
  container only for kran-init (§6.8), with no capabilities but SETUID,
  SETGID and KILL, under `no-new-privileges`; it writes only the
  container's own `/etc` and image files, never the mounted volumes, and the
  job's process has no capabilities and cannot regain any.
* **The `--needs rootless-engine` class weakens its own container, and only
  it, on a node whose owner opted in (§6.15).** What is weakened: Docker's
  seccomp profile allows the namespace and mount calls a user namespace
  needs (each still checked by the kernel against the caller's capabilities
  in the namespace it changes), `no-new-privileges` is off (two file
  capabilities, `cap_setuid` on newuidmap and `cap_setgid` on newgidmap, are
  all a job can gain; the class's image has no setuid or setgid bit and no
  other file capability), `/dev/net/tun` is there, and `/proc` is not masked
  (`systempaths=unconfined`: `/proc/sys` and `/proc/sysrq-trigger` are
  writable to uid 0 of the container, which makes every uid-0 process there
  root of the node's kernel; the only one is kran-init before its drop,
  which runs as root with a clean environment in `/` and gives the job its
  environment back as the job's user; the class has no Docker init, kran
  execs into it as the job's user, and the probe checks that no process is
  root after the drop; `/proc/kcore`, `/proc/keys`, `/proc/timer_list`,
  `/sys/firmware`, powercap and the like are unmasked for reading, some
  world-readable: kernel information). The kernel's user-namespace code,
  with its history of local privilege escalations, is reachable from such a
  job; the blast radius is the node's Docker VM or WSL distribution, with
  its Docker, every job there, kran's state and the machine's mesh key. The
  class's subordinate ids (100000:65536) may overlap ids the node itself
  hands out. What stays barred: `--privileged`, `CAP_SYS_ADMIN` and every
  capability but SETUID, SETGID and KILL in the bounding set (and CHOWN for
  a fresh home, which no file grants), ambient capabilities, seccomp
  `unconfined`, `keyctl`, `bpf`, `perf_event_open`, module loading, the
  host's pid and ipc namespaces, every other device, any sysctl, AppArmor
  or Docker daemon change, and the Docker socket (the class implies
  `--no-docker`). Every other job's container is exactly as before.
* **Container jobs get the Docker socket by default**, so testcontainers and
  `docker compose` work. The job's socket is kran's bind-mount proxy
  (§6.8); it maps only to the job's own mounts and adds no access Docker
  does not already give. With rootful Docker (Linux without rootless mode)
  that is root-equivalent on the node: a job can start a privileged
  container and own the host or the Docker VM, including other repos'
  slots. Only run code you would run as root there, or opt out per repo
  (`.kran.toml docker = false`) or per run (`kran run --no-docker`). Native
  jobs run as the node user, who can reach Docker anyway if they are in the
  `docker` group.

## 10. Internal Go interfaces

Defined in code (authoritative):
* `internal/execenv/execenv.go` — `Manager` (target side).
* `internal/workspace/workspace.go` — `Scan`, `Detect`, `ProjectConfig`.
* `internal/scheduler/scheduler.go` — `Scheduler`.
* `internal/metrics/metrics.go` — `Prober`.
* `internal/estimate/estimate.go` — `Estimator`.
* `internal/store/store.go` — `Store`.
* `internal/client/client.go` — `Client`.

## 11. CLI surface

```
kran setup                 first-run wizard: service, node name, optional link + agents
kran link [host]           link a machine over SSH (no host → pick from ssh config / tailscale / mDNS)
kran unlink <node>
kran run [flags] -- cmd    run a job where it fits (alias: kran r)
kran status [--json]       mesh at a glance
kran top                   live terminal view
kran ui [--print-url]      open the web dashboard
kran jobs [--json] [-a] [--why]   recent jobs (--why: the scheduler's reason); a job that has not ended is always listed, whatever the limit, and the limit cuts only the finished history (`GET /api/v1/jobs` the same; the filters owner, node, state still apply); kran logs <id> [-f]; kran cancel [--if-queued] <id> (`--if-queued` cancels the job only if it has not been placed: the origin decides under the lock that takes the scheduler's placement, so a job is never both started and reported canceled; a started or ended job is left alone, the line `not canceled <id>: <state>` names its state and the exit code is 4; no such job is 5; a daemon that does not list the `cancel.if_queued` capability in `GET /api/v1/version` is refused by the client with 6 and nothing is sent)
kran drain [--here] <node> / kran resume [--here] <node>   pause / resume a machine for every linked machine (§6.9)
kran reserve <node> --cpus N --mem SIZE | --clear   room a machine keeps free from kran's jobs (§6.13)
kran trim [--node N] [--dry-run]   run the trim pass now: idle workspaces, finished jobs' output over the spool budget, blobs over their cap (§6.2)
kran trim --left-containers [--older-than D] [--dry-run] [--node N]   remove only the containers jobs left behind (§6.8)
kran doctor [--fix] [node]
kran agents install|uninstall|status
kran service install|uninstall|start|stop|restart|status
kran upgrade [--version V] [--local-only | -n machine]   self-update this and linked nodes
kran version
```

Style: plain sentences, no emoji, color only on a tty and when `NO_COLOR`
unset, every error says what to do next. `--json` everywhere it makes sense.

### Exit codes
| Code | Meaning |
|---|---|
| the command's | normal |
| 125 | kran infrastructure failure after the job started, `--no-fallback` failure, or a git repository kran cannot read (§6.7; nothing ran) |
| 126/127 | command not executable / not found (as a shell would) |
| 128+n | killed by signal n (as a shell would) |
| 2 | kran usage error |
| 4 / 5 / 6 | `kran cancel --if-queued` only: the job had started or ended (nothing changed) / no such job / the daemon is older than the option (nothing sent) |

A job started again (§6.3, `--rerun-evicted`) has one result: the exit of
the attempt that finished, whose output kran run streamed last. An attempt
kran's lending or a node's held class ended never yields a status, neither
its own nor 0; when no attempt finished, kran run exits 125. A disk-short
failure (§6.8) keeps the command's own non-zero code. kran run never exits 0
for a job its record shows as failed.

## 12. Testing

* Unit tests in every package; `go test -race ./...` green on linux and
  darwin.
* `internal/e2e`: spins up 2–3 daemons in one process tree with separate
  state dirs, connected via the in-memory transport and via a real
  `x/crypto/ssh` server (in-process) executing `kran serve --stdio` — no
  external sshd needed. Covers: local run, remote run, fallback, queueing,
  fairness, cancel, reattach after target daemon restart, lease expiry after
  network cut, origin daemon crash, disk floor, OOM cap, env filtering,
  secret exclusion, mtime preservation, exit code/signal passthrough.
* Chaos suite (`make chaos`): randomized kills of CLI/daemons/supervisors and
  connection cuts; invariant checks: no orphan processes, no leaked
  allocations, every job reaches a terminal state, queue drains.
* Replays of a recorded week: `KRAN_REPLAY_DB=<kran.db>` (opened read-only)
  puts the jobs a node really sent, in the order it sent them, through the
  real estimator (`TestReplayWeekDurations`: how far expected run times were
  from the runs) and, with `KRAN_REPLAY_NODES=<kran status --json>` and
  `KRAN_REPLAY_FROM=<RFC 3339>[,…]`, through the real scheduler on a model of
  the machines (`TestReplayWeekPlacement`: what jobs and waves of jobs waited
  and took). A change to either is judged by both, before and after; a new
  placement rule needs a gain there. Tried and left out on 2026-12-22, each
  worth 1 to 6% of a wave's time: longest job of a wave first, waiting for a
  faster machine that is expected to finish sooner, moving stragglers.
* Real-machine smoke test (`make smoke NODE=mac`) against a linked node.
