# kran

kran moves heavy dev jobs (tests, builds, type checks, docker builds, GPU runs) to whichever of your machines has room, and never makes a job worse than running it locally. Output, colors and exit codes are the same as running the command yourself. If anything in kran fails before your command starts, the command runs on this machine.

## Quick start (60 seconds)

You need: macOS or Linux (arm64 or amd64) on both machines, and `ssh <other-machine>` working from this one. The installer downloads from GitHub without a login.

```sh
# 1. Install on this machine. Puts kran in ~/.local/bin and runs `kran setup`.
curl -fsSL https://raw.githubusercontent.com/hafencity-dev/kran/main/install.sh | sh
#    Alternative with a Go toolchain: go install github.com/hafencity-dev/kran/cmd/kran@latest
#    then run `kran setup`.

# 2. Link a second machine (kran installs itself there).
kran link mac          # or just `kran link` and pick from a list

# 3. Run something heavy, from any git repository.
kran run -- go test ./...
```

If the installer says `~/.local/bin` is not on your PATH, add the line it prints to your shell profile and open a new terminal.

`kran status` should now list both machines as `online`. `kran setup` creates this machine's identity and SSH key, installs the background service (systemd user unit or launchd agent) and, if Claude Code or Codex is installed, teaches them about kran (`kran agents uninstall` reverses that). It is safe to run again.

`kran link` uses plain `ssh`, so your SSH config, agent and jump hosts just work; with a terminal it asks once for a password or a new host key. It installs the matching kran binary on the other machine, creates a dedicated key restricted to one forced command, pins the host key and checks both directions. If only one direction works it says so and how to enable both. `kran link mac` names the machine `mac` on both sides.

## Everyday use

```sh
kran run -- cargo test                  # runs where it fits; same output, same exit code
kran run --sh 'pnpm i && pnpm build'    # a shell string: pipes, &&, cd
kran run -n mac -- docker build .    # pin a machine
kran run --local -- ./build.sh          # stay here, e.g. when you need the output files
kran status                             # machines, free CPU and memory, queue
kran top                                # live terminal view        kran ui   # web dashboard
kran jobs [--why]                       # history; --why shows where each job ran and why
kran logs [-f] [job]   kran cancel [--if-queued] <job>   # --if-queued: only while it has not been placed (exit 4: it had)
kran drain laptop / kran resume laptop  # pause / resume a machine, from any linked machine
kran reserve laptop --cpus 4 --mem 12G  # keep that much free on it for its owner (--clear: back to its config)
kran trim [--node N] [--dry-run]        # free kran's own idle workspaces, old job output and surplus blobs now
kran upgrade                            # update kran here and on every linked machine
kran doctor [--fix]                     # find and repair what is wrong
```

`kran drain <machine>` (or `kran pause`) pauses the machine it names for every machine: it finishes its running jobs and takes no new ones until `kran resume <machine>`, typed on any linked machine, or the Drain/Resume button in `kran top` and the dashboard. The pause survives restarts; `kran status` shows who paused it and when. If the machine cannot be asked (offline, or an older kran there), the command pauses it from this machine only, says so and exits 1. `--here` does that on purpose: only this machine stops sending it jobs. A machine that should join paused (a laptop that is not always free) sets `accept.start_drained = true`; a machine others depend on can name who may pause it with `accept.pause_from = ["desktop"]`. What a link allows, and nothing more: a linked machine may run jobs on this one (within its `[accept]` settings), read its state and that of the machines it links, and pause or resume it, and, one hop further, pause or resume a machine it links (the request goes through it and is recorded as `a through c`). No shell, no files, nothing further than one hop.

`kran trim` runs a machine's trim pass now (this one, or a linked one with `--node`; `--dry-run` only says what would go). It removes kran's own state and nothing else: idle workspaces, the output of finished jobs while they hold more than `runtime.job_spool_budget` (default 5 GiB, oldest first; a running job never), and blobs over `runtime.blob_cap` (default 20 GiB, 8 GiB on a Mac). The reaper keeps the same bounds on its own; never a volume, an image or a container.

`kran reserve <machine> --cpus N --mem SIZE` sets the room a machine keeps free from kran's jobs (say, while someone works on the laptop), from any linked machine, until `kran reserve <machine> --clear`; it survives restarts, never stops a running job (only new jobs meet it), follows the same `accept.pause_from` rule as a drain, and shows in `kran status`, `kran top` and the dashboard, where it can be changed beside the Drain button.

A machine can say what it takes from other machines in its `[accept]` settings: `pinned_only = true` (only jobs that name it), `refuse = ["some-label"]` or `take = [...]` (by label or owner). Every scheduler respects it and the machine enforces it itself; a job pinned to a machine that refuses it fails at once with the reason. A machine can also keep room for one class of jobs that must start at once (`[accept.hold]`: e.g. 12 CPUs and 10 GiB for jobs labelled `class=ci`): everything else still uses it, but never that room. See [docs/config.md](docs/config.md).

`kran status`, `kran top` and the dashboard also show the machines your linked machines link, one hop away, marked `(through <machine>)` with that machine's figures: a laptop linked to one machine sees the whole mesh and can pause any of it. Nothing is placed on a machine that is not linked here; when the machine in between is offline, the ones behind it show as `not seen`. They also list the running and waiting jobs of every machine they show (linked directly, or one hop away through a linked machine, then marked `(through <machine>)`), after this machine's own and marked `of <machine>`, exactly as that machine shows them (command, where it runs, why it waits): a laptop that sent nothing sees every job of the mesh, on the dashboard's machines too. Jobs running on this machine are marked `here`; the dashboard's "This machine's only" hides the others. They are shown only: cancel them, change their priority or read their output on the machine they came from. Both machines need this version of kran.

A job that runs on another machine works on a synced copy of your files: files it creates stay there. Use `--local` for commands whose output files you need here.

`kran run` flags: `-l/--local`, `-r/--remote`, `-n/--node`, `--gpu`, `--needs loopback-refusal`, `--needs rootless-engine`, `--cpus`, `--mem`, `--any-os`, `-i/--stdin`, `-q/--quiet`, `--json-events`, `--priority`, `--label k=v`, `--firm`, `--no-fallback`, `--env NAME`, `--sh`. `kran run --help` has examples.

`--needs loopback-refusal` keeps a job off every machine where a connect to a closed `127.0.0.1` port hangs instead of being refused (WSL's mirrored networking does that; `kran status` and `kran doctor` name such a machine), for tests that expect a refusal. Every other machine is used as usual, including one whose reading is not known yet. Both the daemon and `kran run` need this version: an older daemon is not sent such a job, and `kran run` then runs it here only where closed ports refuse.

`--needs rootless-engine` lets a job start a rootless container engine (podman) as its own user, without the Docker socket (it implies `--no-docker`). It runs only in kran's container on another machine whose owner put a file named `accept-rootless-engine` beside its `config.toml` and whose probe of the class's container reads ok (`kran status` says so); never here, and where no machine offers it the job ends with 125 and says why. SPEC §6.15 lists what the class's container gets and what stays barred.

kran is quiet: it prints one `kran:` line on stderr only when that tells you something (running on another machine, waiting for room, falling back). Output, colors and exit codes are the command's own.

Exit codes: the command's own; `125` kran failed after your command started (or `--remote`/`--no-fallback` could not be honored); `126`/`127` not executable / not found; `128+n` killed by signal n; `2` usage error.

## How kran decides

1. **Describe the job.** Command, working tree, environment, who asked (you, Claude, Codex, CI) and what it needs, from flags, `.kran.toml` rules or what kran learned from earlier runs of the same command.
2. **Keep local what must stay local.** Working directory outside a project, a command that mentions `localhost`, `--local`, a `.kran.toml` rule, or no other machine linked. A command whose first step is `cd /abs/path` into a linked worktree of the same repository (an agent in the main clone that works in `/…/worktrees/<repo>/<name>`) is not kept here: that worktree becomes the job's workspace and is synced like any other. A small job that must stay here (at most 2 GiB and 2 CPUs) may start under this machine's owner reserve while at least half the reserve stays available: it is what you would otherwise run in your own shell.
3. **Check every machine.** Online, accepting jobs, same OS (a Mac offers a Linux container when Docker is running), GPU if asked, toolchains, disk (for a Mac's Linux VM also the Mac's own free space under the VM's disk file: below 30 GiB there the VM takes no new job, and kran trims its own idle workspaces, old job dirs and blobs; `kran status` shows "disk bound by the host"), and free CPU and memory after that machine's owner reserve; for a Linux container in a VM, the room in that VM (`kran status --json`: `free_by_runtime.container`; `free` is the machine's own pool). Free memory is what the machine has available minus the part of each running job's reservation it has not used yet. Memory is never overcommitted against bookings (except a small job that must stay on its machine, which may use up to half that machine's reserve, step 2). A machine lends to other jobs the CPUs its running jobs booked and do not use (`accept.lend`; memory too where it is switched on, with a kill order that ends a job running on lent memory first); `kran run --firm` keeps a job's whole booking. `kran status` shows per machine what its jobs booked and what they use now. What kran learned about a command books room for it; it caps a job's memory only where nothing else bounds it: `--mem` caps any job, and without it container jobs and jobs on macOS (or on Linux without systemd) get twice the estimate, at least 8 GiB, while local and native Linux jobs under kran.slice get no cap of their own.
4. **Pick the earliest finish** among the machines with room now: upload + setup + the duration scaled by how fast that machine is, learned from every command that ran on two of them. Short jobs, and jobs that cost more to upload than they save, stay local.
5. **Run it.** Changed files are synced into a slot on the target (content-addressed, so repeats are cheap), the command runs under a supervisor, output streams back, and you get the exit code. `.env` files, keys and secret-looking environment variables are never sent unless you ask (`--env NAME` or `.kran.toml`).
6. **Say so when waiting.** A job that has to wait says why on one line (`kran: waiting: needs 6 GiB, mac has 3.1 GiB free`), only after two seconds. A job that has waited over two minutes holds its machine; smaller jobs still go ahead when they cannot delay it. `kran jobs --why` shows the reason behind every past placement, and how a job ended when its output does not say (a memory cap, the kernel's OOM killer, a signal).

Per-repository hints go in `.kran.toml`, machine settings in `~/.config/kran/config.toml`; see [docs/config.md](docs/config.md).

## Coding agents

```sh
kran agents install
```

Installs the kran skill for Claude Code, a short block in `~/.claude/CLAUDE.md` and `~/.codex/AGENTS.md`, and a Claude Code `PreToolUse` hook that runs long tests, checks and builds as `kran run --sh '...'` automatically (`go test`, `cargo test`, `pytest`, `vitest`, `pnpm build`, `make test`, `docker build`, ...). Dev servers, watchers, installs, quick commands and anything meant to leave a file on this machine are never touched. `kran agents uninstall` removes exactly what was added. Details in [docs/agents.md](docs/agents.md).

For scripts and agents: `kran status --json`, `kran jobs --json`, `kran run --json-events` (progress as JSON lines on stderr) and the exit codes above. `kran run --print-spec [--dir DIR] -- <cmd>` prints, as JSON and without the daemon, exactly what kran would run for that command in that directory (the matched `.kran.toml` rule, sizes and flags, setup, sync lists, environment names, toolchains); compare two trees by comparing their output without its `where` part.

## Troubleshooting

Start with `kran doctor` (add `--fix` to repair what is safe to repair; `kran doctor mac` focuses on one machine). Every finding says what to do next.

| Symptom | Likely cause and fix |
|---|---|
| `kran: daemon not running — running locally` | `kran service start`, or `kran setup` if never installed. Jobs still run, just not offloaded. |
| Everything runs locally | `kran status` shows why a machine was skipped (offline, draining, other OS, missing toolchain, low disk). `kran jobs --why` shows the reason for each job. Short jobs stay local on purpose. |
| A machine shows `offline` | Does `ssh <host>` work? Then `kran link <host>` repairs keys. `kran doctor <host>` shows the reason. |
| Mac with no GUI login (headless Mac Studio): no launch agent | kran works on demand: the daemon starts when a job or linked machine connects. To keep it running, `kran service install --system` (asks for your password once; preview with `--dry-run`). |
| Stops accepting jobs after logout (Linux) | `loginctl enable-linger $USER` |
| Syncs are slow | `kran doctor` reports the upload speed per machine. Wi-Fi is the usual cause: use Ethernet, or a direct Tailscale path (`tailscale ping <host>`). |
| Jobs on a Mac fail with a container error | Linux projects run in a container on a Mac: start Docker (`colima start` or Docker Desktop). Without Docker only native jobs can run there. |
| `docker: not installed` in `kran doctor` | Only matters on a Mac that should run Linux jobs, or for `docker build` jobs. Linux machines run native jobs without it. |
| `kran doctor` warns about a version | kran versions differ between machines. Run `kran upgrade`. The daemon keeps the old binary until `kran service restart`. |
| A file my job wrote is missing | The job ran on another machine. Rerun with `kran run --local`. |
| Host key changed | The machine was reinstalled: `kran link <host>` pins the new key. Otherwise treat it as an attack. |

More in [docs/troubleshooting.md](docs/troubleshooting.md).

## Security model

- No listening ports except the dashboard on `127.0.0.1:7270` (non-loopback binds require a token).
- Machines talk over SSH using a dedicated ed25519 key (`~/.config/kran/id_ed25519`). On the peer, `authorized_keys` pins that key to `command="<kran> serve --stdio",restrict`: no shell, no forwarding, no pty. The host key is pinned at link time.
- Sockets and state are `0600`/`0700`. Jobs run as your user, never root.
- `kran unlink <node>` removes exactly the keys and entries `kran link` added on both sides.

## Development

```sh
make build        # bin/kran
make test         # go test -race ./...
make lint         # gofmt, go vet (linux + darwin)
make install      # install here and fill the binary cache for linux/darwin x arm64/amd64
```

The binary cache (`~/.cache/kran` or `~/Library/Caches/kran`) lets `kran link` install kran on machines of another OS or architecture without network access. `make cache` fills it for all four platforms of a clean commit with a `SHA256SUMS`; such a build between releases is then installed with `kran upgrade --version <version>` (`--local-only` for this machine, `-n <machine>` for one linked machine), from the cache only. A macOS node also needs the linux binary of its own version there (`bin/<version>/linux-<arch>/kran`) for container jobs; `kran link` and `kran upgrade` put it there (a Mac that upgrades itself fetches it from the same release, verified, before replacing its own binary; if that fails the upgrade changes nothing, and with `runtime.container.enabled = false` it is skipped). When it is missing, the daemon says so in its log, `kran status` shows `! <node> cannot run container jobs: …` and a waiting job names the path; the node keeps taking native jobs. Release builds come from tags via GoReleaser. Changes are listed in [CHANGELOG.md](CHANGELOG.md). The engineering contract is in [SPEC.md](SPEC.md); contributor rules in [AGENTS.md](AGENTS.md).

`kran top` uses Bubble Tea v2 and Lip Gloss v2, which do no terminal I/O at package init, so no kran command queries the terminal unless it opens the TUI.

## License

Apache License 2.0, see [LICENSE](LICENSE).
