import type { Snapshot } from '../store'
import type { Page } from '../dashboard'
import { memo } from 'preact/compat'
import { useState } from 'preact/hooks'
import { cancelJob, setPriority } from '../actions'
import { bytes, clock, command, cores, duration, gib, roughDuration, validTime } from '../format'
import type { Job, Priority } from '../types'
import { CopyCommand, Icon, OwnerChip, StateBadge, useNow } from './bits'

import { Activity } from './Header'

type Open = (id: string) => void

/** What both job lists share: whose machine this is, and the filter. */
export interface Scope {
  self: string
  mine: boolean
  setMine: (v: boolean) => void
}

/** The origin of another machine's job; '' for this machine's own. */
export function otherOrigin(j: Job, self: string): string {
  return j.origin && j.origin !== self ? j.origin : ''
}

/** "of gx10", or "of devmac, seen through gx10" for an origin this machine does not link. */
export function originWords(j: Job, self: string): string {
  const o = otherOrigin(j, self)
  if (!o) return `from ${self || 'here'}`
  return j.via ? `of ${o}, seen through ${j.via}` : `of ${o}`
}

/** Runs on this machine, whichever machine sent it. */
export function runsHere(j: Job, self: string): boolean {
  return !!j.node && !!self && j.node === self && !j.fallback
}

/** The DOM id of a job's row in the running or waiting list. */
export function rowId(j: Job): string {
  return `job-${j.origin || 'here'}-${j.spec.id}`
}

/**
 * Another origin's job has no details here (its origin has them): a click
 * on it in a machine's strip leads to its row, which is marked a moment.
 */
export function showJob(j: Job, frames = 30) {
  const el = document.getElementById(rowId(j))
  if (!el) {
    // Just shown again (the filter was on): wait for the row's render.
    if (frames > 0) requestAnimationFrame(() => showJob(j, frames - 1))
    return
  }
  el.focus({ preventScroll: true })
  el.scrollIntoView({ block: 'center', behavior: matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth' })
  el.classList.remove('is-flash')
  void el.offsetWidth
  el.classList.add('is-flash')
}

function MineToggle({ scope, others }: { scope: Scope; others: number }) {
  return (
    <label class="mine-toggle">
      <input type="checkbox" checked={scope.mine} onChange={(e) => scope.setMine((e.currentTarget as HTMLInputElement).checked)} />
      <span>This machine's only</span>
      {scope.mine && others > 0 && <span class="muted"> ({others} hidden)</span>}
    </label>
  )
}

/** Another origin's job is only shown here: its origin acts on it. */
function OtherNote({ job: j, origin }: { job: Job; origin: string }) {
  return (
    <span
      class="sub other-note"
      title={
        j.stale
          ? `As ${origin} showed it at ${clock(j.seen_at)}; ${origin} has not answered since. Cancel, priority and output are on ${origin}.`
          : `Shown only. Cancel, priority and output are on ${origin}.`
      }
    >
      {j.stale ? `no answer since ${clock(j.seen_at)}` : 'Read only'}
    </span>
  )
}

function OriginCell({ job: j, self }: { job: Job; self: string }) {
  const o = otherOrigin(j, self)
  if (!o) return <span class="tag tag-self">this machine</span>
  return (
    <>
      <span class="origin-other">{o}</span>
      {j.via && <span class="sub">seen through {j.via}</span>}
      <OtherNote job={j} origin={o} />
    </>
  )
}

export function where(j: Job): string {
  if (!j.node) return '–'
  const rt = j.runtime === 'container' ? ', container' : ''
  if (j.fallback) return `${j.node} (fell back to local)`
  return `${j.node}${rt}`
}

/** When the job left the queue; falls back to queued_at for odd daemons. */
export function startedAt(j: Job): number {
  return validTime(j.started_at) || validTime(j.placed_at) || validTime(j.queued_at)
}

// ---------------------------------------------------------------------------

// Shell wrappers often have identical prefixes. Keep the submitted labels
// alongside the literal command so distinct workloads are easy to find.
export function JobCommand({ job }: { job: Job }) {
  const s = job.spec
  const labels = Object.entries(s.labels ?? {}).map(([k, v]) => (v ? k + '=' + v : k))
  return (
    <code>
      {labels.length > 0 && <span class="job-labels">{labels.join(' · ')} </span>}
      {command(s.argv, s.shell)}
    </code>
  )
}

interface JobsProps {
  page: Page
  snap: Snapshot
  scope: Scope
  onOpen: Open
}

export function Jobs({ page, snap, scope, onOpen }: JobsProps) {
  const [query, setQuery] = useState('')
  const [node, setNode] = useState('')
  const active = [...snap.placed, ...snap.meshPlaced].sort((a, b) => startedAt(a) - startedAt(b))
  const waiting = [...snap.queued, ...snap.meshQueued]
  const old = snap.lastKnown
  if (page === 'overview') {
    return (
      <>
        {waiting.length > 0 && (
          <a class="queue-notice" href="#waiting">
            <Icon name="queued" />
            <strong>{waiting.length} waiting</strong>
            <span>{waiting[0].reason?.replace(/^waiting: /, '') || 'Waiting for the scheduler'}</span>
            <Icon name="arrow" />
          </a>
        )}
        <Running jobs={active.slice(0, 5)} total={active.length} self={scope.self} onOpen={onOpen} preview />
        <Activity snap={snap} />
      </>
    )
  }
  const last = page === 'last-known'
  const queue = page === 'waiting'
  const all = last ? old : queue ? waiting : active
  const machines = new Set(snap.nodes.map((n) => n.info.name))
  for (const j of [...active, ...waiting, ...old]) {
    if (j.node) machines.add(j.node)
    if (j.origin) machines.add(j.origin)
  }
  if (node) machines.add(node)
  const q = query.trim().toLowerCase()
  const mine = !last && scope.mine
  const jobs = all.filter((j) => {
    if (mine && otherOrigin(j, scope.self)) return false
    if (node && node !== j.node && node !== j.origin) return false
    if (!q) return true
    const s = j.spec
    return [
      s.id,
      ...Object.entries(s.labels ?? {}).map(([k, v]) => k + '=' + v),
      command(s.argv, s.shell),
      s.owner.name,
      s.workspace.name,
      s.workspace.branch,
      j.node,
      j.origin,
      j.reason,
    ].some((v) => v?.toLowerCase().includes(q))
  })
  const tabs = [
    ['running', 'Active', active.length],
    ['waiting', 'Waiting', waiting.length],
    ['last-known', 'Last known', old.length],
  ] as const
  return (
    <>
      <h1>Jobs</h1>
      <div class="job-tabs">
        <nav class="segmented" aria-label="Job lists">
          {tabs.map(([id, label, n]) => (
            <a key={id} href={'#' + id} aria-current={page === id ? 'page' : undefined}>
              {label} <span class="num">{n}</span>
            </a>
          ))}
        </nav>
        {!last && <MineToggle scope={scope} others={queue ? snap.meshQueued.length : snap.meshPlaced.length} />}
      </div>
      <div class="toolbar">
        <label class="search">
          <Icon name="search" />
          <input
            type="search"
            placeholder="Search command, repo, owner or ID"
            aria-label="Search jobs"
            value={query}
            onInput={(e) => setQuery(e.currentTarget.value)}
          />
        </label>
        <select aria-label="Origin or target" value={node} onChange={(e) => setNode(e.currentTarget.value)}>
          <option value="">All machines</option>
          {[...machines].sort().map((m) => (
            <option key={m} value={m}>
              {m}
            </option>
          ))}
        </select>
        {(query || node) && (
          <button
            class="btn btn-quiet"
            onClick={() => {
              setNode('')
              setQuery('')
            }}
          >
            Clear filters
          </button>
        )}
      </div>
      {last && (
        <p class="subtitle">These reports have expired. The jobs may have finished. Times and usage reflect the last report from each origin.</p>
      )}
      {!jobs.length && all.length ? (
        <p class="quiet-empty">No jobs match your filters.</p>
      ) : queue ? (
        <Waiting jobs={jobs} original={waiting} self={scope.self} onOpen={onOpen} />
      ) : (
        <Running jobs={jobs} self={scope.self} onOpen={onOpen} last={last} />
      )}
    </>
  )
}

function Running({
  jobs,
  self,
  onOpen,
  preview,
  total,
  last,
}: {
  jobs: Job[]
  self: string
  onOpen: Open
  preview?: boolean
  total?: number
  last?: boolean
}) {
  return (
    <section class="section" aria-labelledby="running-h">
      <div class="section-head">
        <h2 id="running-h">
          {last ? 'Last known jobs' : 'Active jobs'} <span class="count num">{total ?? jobs.length}</span>
        </h2>
        {preview && (
          <a class="more-link" href="#running">
            View all jobs <Icon name="arrow" />
          </a>
        )}
      </div>
      {!jobs.length && last ? (
        <p class="quiet-empty">No older reports.</p>
      ) : jobs.length === 0 ? (
        <div class="teach">
          <p>No active jobs reported. Start a job with</p>
          <CopyCommand cmd="kran run -- go test ./..." />
        </div>
      ) : (
        <div class="table-wrap">
          <table class={'jobs running' + (preview ? ' preview' : '')}>
            <thead>
              <tr>
                <th scope="col">Phase</th>
                <th scope="col">Command</th>
                <th scope="col">Owner</th>
                <th scope="col">Origin</th>
                <th scope="col">{last ? 'Target' : 'Runs on'}</th>
                <th scope="col">{last ? 'Last seen' : 'Elapsed'}</th>
                <th scope="col">{last ? 'Last usage' : 'Using now'}</th>
                <th scope="col">
                  <span class="sr-only">Actions</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {jobs.map((j) => (
                <RunningRow key={j.origin + '/' + j.spec.id} job={j} self={self} onOpen={onOpen} preview={preview} />
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  )
}

const RunningRow = memo(function RunningRow({ job: j, self, onOpen, preview }: { job: Job; self: string; onOpen: Open; preview?: boolean }) {
  const [expanded, setExpanded] = useState(false)
  const cmd = command(j.spec.argv, j.spec.shell)
  const other = otherOrigin(j, self)
  const here = runsHere(j, self)
  const cls = other ? 'is-other' : 'is-own'
  return (
    <tr
      id={preview ? undefined : rowId(j)}
      tabIndex={-1}
      class={cls + (expanded ? ' show-command' : '')}
      onClick={(e) => {
        if (!(e.target as HTMLElement).closest('button,select,a')) other ? setExpanded(!expanded) : onOpen(j.spec.id)
      }}
    >
      <td class="cell-phase" data-label="Phase">
        <StateBadge job={j} />
      </td>
      <td class="cell-cmd" data-label="Command">
        {other ? (
          <button type="button" class="cmd-link" aria-expanded={expanded} onClick={() => setExpanded(!expanded)} title={cmd}>
            <JobCommand job={j} />
          </button>
        ) : (
          <button type="button" class="cmd-link" onClick={() => onOpen(j.spec.id)} title={cmd}>
            <JobCommand job={j} />
          </button>
        )}
        <span class="sub">
          {j.spec.workspace.name}
          {j.spec.workspace.branch ? ` on ${j.spec.workspace.branch}` : ''}
        </span>
        {!preview && j.reason && (
          <span class="sub reason-line" title={j.reason}>
            {j.reason}
          </span>
        )}
        {expanded && (
          <span class="sub">
            Job {j.spec.id} · Manage on {other}. {preview && j.reason}
          </span>
        )}
      </td>
      <td class="cell-owner" data-label="Owner">
        <OwnerChip owner={j.spec.owner} />
      </td>
      <td class="cell-origin" data-label="Origin">
        <OriginCell job={j} self={self} />
      </td>
      <td class="cell-where" data-label="Where">
        <span class="where">{j.node || '–'}</span>
        {!preview && (j.fallback || j.runtime) && <span class="sub">{j.fallback ? 'Local fallback' : j.runtime}</span>}
        {here && <span class="tag tag-here">here</span>}
      </td>
      <td data-label="Time" class="cell-time">
        {j.stale ? clock(j.seen_at) : <Elapsed job={j} preview={preview} />}
      </td>
      <td data-label="Using now" class="cell-live num">
        <LiveUse job={j} />
      </td>
      <td class="cell-actions">
        {!other && !preview && (
          <button type="button" class="btn btn-small btn-quiet" onClick={() => cancelJob(j)} aria-label={`Cancel ${cmd}`}>
            Cancel
          </button>
        )}
      </td>
    </tr>
  )
})

function Elapsed({ job: j, preview }: { job: Job; preview?: boolean }) {
  const now = useNow()
  const start = startedAt(j)
  const el = start ? Math.max(0, (now - start) / 1000) : 0
  const est = j.estimate?.duration_s ?? 0
  const frac = est > 0 ? Math.min(1, el / est) : 0
  const over = est > 0 && el > est * 1.1
  return (
    <span class="elapsed">
      <span class="num el-main">{duration(el)}</span>
      {est > 0 && !preview && (
        <>
          <span class={`bar${over ? ' bar-over' : ''}`} aria-hidden="true">
            <span style={{ transform: `scaleX(${frac})` }} />
          </span>
          <span class="sub num">{over ? `${duration(el - est)} over the ${roughDuration(est)} estimate` : `estimate ${roughDuration(est)}`}</span>
        </>
      )}
    </span>
  )
}

function LiveUse({ job: j }: { job: Job }) {
  if (!j.live || j.state !== 'running') return <span class="muted">{j.state === 'running' || j.stale ? '–' : 'not yet'}</span>
  const booked = j.booked && (j.booked.cpus !== j.alloc.cpus || j.booked.mem !== j.alloc.mem) ? j.booked : undefined
  return (
    <>
      <span>
        {cores(j.live.cpus)}
        <span class="muted of"> of {cores(j.alloc.cpus)}</span> <span class="muted">cores</span>
      </span>
      <span>
        {gib(j.live.mem)}
        <span class="muted of"> of {gib(j.alloc.mem)}</span> <span class="muted">GiB</span>
      </span>
      {booked && (
        <span class="sub booked-use">
          Booked {cores(booked.cpus)} cores · {bytes(booked.mem)}
        </span>
      )}
    </>
  )
}

// ---------------------------------------------------------------------------

const SHOW = 40

function Waiting({ jobs, original, self, onOpen }: { jobs: Job[]; original: Job[]; self: string; onOpen: Open }) {
  const [all, setAll] = useState(false)
  const shown = all ? jobs : jobs.slice(0, SHOW)
  const positions = new Map<string, number>()
  const rank = new Map<Job, number>()
  for (const j of original) {
    const pos = j.queue_pos || (positions.get(j.origin) || 0) + 1
    positions.set(j.origin, pos)
    rank.set(j, pos)
  }
  return (
    <section class="section" aria-labelledby="waiting-h">
      <div class="section-head">
        <h2 id="waiting-h">
          Waiting <span class="count num">{jobs.length}</span>
        </h2>
        {jobs.length > 0 && <p class="section-note">Position is relative to each origin’s queue.</p>}
      </div>
      {jobs.length === 0 ? (
        <p class="quiet-empty">No waiting jobs reported.</p>
      ) : (
        <>
          <ol class="queue">
            {shown.map((j) => (
              <QueueItem key={j.origin + '/' + j.spec.id} job={j} pos={rank.get(j)!} self={self} onOpen={onOpen} />
            ))}
          </ol>
          {jobs.length > SHOW && (
            <button type="button" class="btn btn-quiet more" onClick={() => setAll(!all)}>
              {all ? 'Show the first ' + SHOW : 'Show all ' + jobs.length}
            </button>
          )}
        </>
      )}
    </section>
  )
}

const QueueItem = memo(function QueueItem({ job: j, pos, self, onOpen }: { job: Job; pos: number; self: string; onOpen: Open }) {
  const cmd = command(j.spec.argv, j.spec.shell)
  const need = `${cores(j.spec.req.cpus || j.estimate.cpus)} cores, ${bytes(j.spec.req.mem || j.estimate.mem)}${j.spec.req.gpu ? ', a GPU' : ''}`
  const other = otherOrigin(j, self)
  const [expanded, setExpanded] = useState(false)
  return (
    <li id={rowId(j)} class={`qitem${other ? ' is-other' : ' is-own'}`}>
      <span class="qpos num" aria-label={other ? `Position ${pos} in ${other}'s queue` : `Position ${pos}`}>
        {pos}
      </span>
      <div class="qmain">
        <div class="qline">
          {other ? (
            <button
              type="button"
              class={'cmd-link' + (expanded ? ' expanded-command' : '')}
              onClick={() => setExpanded(!expanded)}
              aria-expanded={expanded}
              title={cmd}
            >
              <JobCommand job={j} />
            </button>
          ) : (
            <button type="button" class="cmd-link" onClick={() => onOpen(j.spec.id)} title={cmd}>
              <JobCommand job={j} />
            </button>
          )}
          <Waited job={j} />
        </div>
        <div class="qmeta">
          {other ? (
            <span class="origin-other">
              From {other}
              {j.via && <span class="sub"> (seen through {j.via})</span>}
            </span>
          ) : (
            <span class="tag tag-self">from this machine</span>
          )}
          <OwnerChip owner={j.spec.owner} />
          <span class="sub q-ws">
            {j.spec.workspace.name}
            {j.spec.workspace.branch ? ` on ${j.spec.workspace.branch}` : ''}
          </span>
          <span class="sub q-need">needs {need}</span>
        </div>
        <p class="qreason">{j.reason || 'waiting for the scheduler'}</p>
      </div>
      <div class="qactions">
        {other ? (
          <OtherNote job={j} origin={other} />
        ) : (
          <>
            <PrioritySelect job={j} />
            <button type="button" class="btn btn-small btn-quiet" onClick={() => cancelJob(j)} aria-label={`Cancel ${cmd}`}>
              Cancel
            </button>
          </>
        )}
      </div>
    </li>
  )
})

function Waited({ job: j }: { job: Job }) {
  const now = useNow()
  const q = validTime(j.queued_at)
  return <span class="waited num">{q ? `waiting ${duration((now - q) / 1000)}` : ''}</span>
}

export function PrioritySelect({ job: j }: { job: Job }) {
  return (
    <label class="prio">
      <span class="sr-only">Priority for {command(j.spec.argv, j.spec.shell)}</span>
      <select value={j.spec.priority} onChange={(e) => setPriority(j, (e.currentTarget as HTMLSelectElement).value as Priority)}>
        <option value="high">High priority</option>
        <option value="normal">Normal priority</option>
        <option value="low">Low priority</option>
      </select>
    </label>
  )
}
