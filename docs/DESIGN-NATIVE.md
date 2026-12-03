# Native jobs: their foreground containers end with the job (design note)

Written 2026-12-02 for the branch that gives native jobs kran's Docker proxy; brought in line with the
attach rule (a job's foreground containers are the ones its proxy passed an attach to) and with the
review of eeecbf2 on 2026-12-03. SPEC §6.8 ("A native job's own Docker socket") is the contract; this
note keeps the reading behind it.

## Who runs native jobs

Only a Linux node that offers the native runtime (`native:true` in `kran status --json`). Today that
is one node, the land gate's host: its own jobs, the gate's local share and every `kran run` that
lands there run natively. Every other node offers containers only.

## How a native job reached the engine before

- `nativeEnv` builds the job's environment from the origin's forwarded variables minus host-specific
  ones, plus the host's login variables. Nothing set `DOCKER_HOST`.
- So the job's docker CLI used its own resolution: `DOCKER_HOST` if the origin forwarded one, else
  the current docker context, else `/var/run/docker.sock`.
- No proxy and no label: a foreground container of a cancelled native job ran on, unnamed.

## What kran gives a native job (no root, no change to the machine)

The supervisor of a native job, the process that lives exactly as long as the job, serves kran's Docker
proxy on `jobs/<id>/docker.sock` (0600, the job's own account, in the job dir, which is 0700). Upstream
it uses the engine kran itself uses: kran's own resolution (the daemon's `DOCKER_HOST`, then its
context, then the well-known sockets), not the job CLI's. The two agree where kran's unit sets no
`DOCKER_HOST` of its own. The supervisor hands the socket to the job:
- `DOCKER_HOST=unix://<that socket>`, with `DOCKER_CONTEXT` cleared;
- `TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE=<the engine's socket as a bind mount names it>`, unless the
  job set its own, so testcontainers' reaper (Ryuk) mounts the engine's own socket and not the job's,
  which ends with the job.

The proxy labels what the job creates (`kran.created_by`) and writes the job's attach record in its job
dir (`jobs/<id>/attached`, the newest 1 MiB of it read). At the job's end the containers it created and
attached to that still run are stopped through the engine (container jobs' rule), except those kept on
purpose, with an exec, held by another running job's open attach, or sharing a network, a namespace or
a volume with a running container. A survivor is named at once.

Labelled, a native job's containers also enter the left-container naming a day after their job (a
detached one without a restart policy, such as a `run -d` qdrant) and `kran trim --left-containers`
(only when asked; kept ones excluded), as container jobs' always did.

It fails open:
- **The socket cannot be served:** the job runs as before, and its stderr says so on one line once it
  runs.
- **A request the proxy cannot read or label:** a create with two spellings of `Labels`, or one binding
  the container path's `/kran/tmp`. It goes on exactly as the job sent it, unlabelled. A native job's
  socket never refuses what the engine would take, unlike a container job's.

## What it leaves as before, and what it could break

| who | before | with this | breaks? |
|---|---|---|---|
| a job that names its own engine (`DOCKER_HOST` of this host, or `DOCKER_CONTEXT`) | its engine | no socket of its own: as before | no |
| a `DOCKER_HOST` that is no engine of this host: a socket under kran's jobs dir (an outer native job's, forwarded by a nested `kran run`) or a unix socket that is not here | the outer job's proxy, or a docker that fails | ignored: the job gets its own socket (review N-1) | no |
| a job that asks for none (`--env KRAN_DOCKER_PROXY=off`) | engine | as before | no |
| a command that sets `DOCKER_HOST` itself, or `docker --context X` | that engine | bypasses the socket, unlabelled, as before | no (only not covered) |
| `docker context use X` inside the job | the context | `DOCKER_HOST` wins over a used context (docker CLI order); the CLI warns | no |
| docker compose, buildx, BuildKit sessions | engine | through the socket: upgraded connections pass one per connection; `compose up` in the foreground attaches and ends with the job, `-d` survives | no |
| testcontainers | `/var/run/docker.sock` | `DOCKER_HOST`; Ryuk gets the engine's own socket; containers created detached, never stopped | no |
| a tool that dials `/var/run/docker.sock` by path | engine | engine, unlabelled | no (only not covered) |
| `docker run -v /var/run/docker.sock:…` | the engine's socket | the same: a bind source is a host path the engine resolves | no |
| `lk testdb` (`docker run -d … --restart unless-stopped`; qdrant `run -d`) | engine | through the socket, labelled, detached: never stopped; kept on purpose (restart policy); a detached one without a policy is named a day after its job | no |
| the land gate's database (`docker run -d --rm …`) | engine | detached: never stopped; the gate removes it itself | no |
| socket path length | — | `jobs/<id>/docker.sock` under kran's state dir, well under the 107-character limit | no |

Decision: **default on** (no node setting, no new config key), with the job-level way out
`KRAN_DOCKER_PROXY=off` (forwarded with `--env`).

Not covered:
- what bypasses the socket (above);
- the reading of a native job's created containers into its live usage, which stays container jobs'
  only (created.go).

## Mixed mesh

All of it is on the node that runs the job: the supervisor and its socket. Older origins and peers see
nothing new: a label on containers, and the status fields the attach rule added.
