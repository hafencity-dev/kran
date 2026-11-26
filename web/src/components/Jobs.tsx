import { memo } from 'preact/compat'
import { useState } from 'preact/hooks'
import { cancelJob, setPriority } from '../actions'
import { bytes, clock, command, cores, duration, gib, roughDuration, validTime } from '../format'
import type { Job, Priority } from '../types'
import { CopyCommand, OwnerChip, StateBadge, useNow } from './bits'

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
  el.scrollIntoView({ block: 'center', behavior: matchMedia('(prefers-reduced-motion: reduce)').matches ? 'auto' : 'smooth' })
  el.classList.remove('is-flash')
  void el.offsetWidth
  el.classList.add('is-flash')
}

function MineToggle({ scope, others }: { scope: Scope; others: number }) {
  if (others === 0 && !scope.mine) return null
  return (
    <label class="mine-toggle">
      <input type="checkbox" checked={scope.mine} onChange={e => scope.setMine((e.currentTarget as HTMLInputElement).checked)} />
      <span>This machine's only</span>
      {scope.mine && others > 0 && <span class="muted"> ({others} of other machines hidden)</span>}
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
      {j.stale ? `no answer since ${clock(j.seen_at)}` : 'shown only'}
    </span>
  )
}

function OriginCell({ job: j, self }: { job: Job; self: string }) {
  const o = otherOrigin(j, self)
  if (!o) return <span class="tag tag-self">this machine</span>
  return (
    <>
      <span class="origin-other">of {o}</span>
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
  return validTime(j.started_at) || validTime(j.queued_at)
}

// ---------------------------------------------------------------------------

export function Running({ own, others, scope, onOpen }: { own: Job[]; others: Job[]; scope: Scope; onOpen: Open }) {
  const jobs = scope.mine ? own : [...own, ...others]
  return (
    <section class="section" id="running" aria-labelledby="running-h">
      <div class="section-head">
        <h2 id="running-h">
          Running <span class="count num">{jobs.length}</span>
        </h2>
        <MineToggle scope={scope} others={others.length} />
      </div>
      {jobs.length === 0 ? (
        <div class="teach">
          <p>Nothing is running. Put kran in front of a heavy command and it runs on whichever machine has room:</p>
          <CopyCommand cmd="kran run -- go test ./..." />
          <p class="muted">
            Coding agents can do this on their own after <code>kran agents install</code>.
          </p>
        </div>
      ) : (
        <div class="table-wrap">
          <table class="jobs running">
            <thead>
              <tr>
                <th scope="col">Phase</th>
                <th scope="col">Command</th>
                <th scope="col">Owner</th>
                <th scope="col">Origin</th>
                <th scope="col">Where</th>
                <th scope="col">Time</th>
                <th scope="col">Using now</th>
                <th scope="col">
                  <span class="sr-only">Actions</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {jobs.map(j => (
                <RunningRow key={`${j.origin}/${j.spec.id}`} job={j} self={scope.self} onOpen={onOpen} />
              ))}
            </tbody>
          </table>
        </div>
      )}
    </section>
  )
}

const RunningRow = memo(function RunningRow({ job: j, self, onOpen }: { job: Job; self: string; onOpen: Open }) {
  const cmd = command(j.spec.argv, j.spec.shell)
  const other = otherOrigin(j, self)
  const here = runsHere(j, self)
  const cls = [other ? 'is-other' : 'is-own', other && j.stale ? 'is-stale-row' : '', here ? 'is-here' : ''].filter(Boolean).join(' ')
  return (
    <tr
      id={rowId(j)}
      class={cls}
      onClick={e => !other && !(e.target as HTMLElement).closest('button,select,a') && onOpen(j.spec.id)}
    >
      <td class="cell-phase" data-label="Phase">
        <StateBadge job={j} />
      </td>
      <td class="cell-cmd" data-label="Command">
        {other ? (
          <code title={cmd}>{cmd}</code>
        ) : (
          <button type="button" class="cmd-link" onClick={() => onOpen(j.spec.id)} title={cmd}>
            <code>{cmd}</code>
          </button>
        )}
        <span class="sub">
          {j.spec.workspace.name}
          {j.spec.workspace.branch ? ` on ${j.spec.workspace.branch}` : ''}
        </span>
        {j.reason && <span class="sub reason-line">{j.reason}</span>}
      </td>
      <td class="cell-owner" data-label="Owner">
        <OwnerChip owner={j.spec.owner} />
      </td>
      <td class="cell-origin" data-label="Origin">
        <OriginCell job={j} self={self} />
      </td>
      <td class="cell-where" data-label="Where">
        <span class="where">{where(j)}</span>
        {here && <span class="tag tag-here">here</span>}
      </td>
      <td data-label="Time" class="cell-time">
        <Elapsed job={j} />
      </td>
      <td data-label="Using now" class="cell-live num">
        <LiveUse job={j} />
      </td>
      <td class="cell-actions">
        {!other && (
          <button type="button" class="btn btn-small btn-quiet" onClick={() => cancelJob(j)} aria-label={`Cancel ${cmd}`}>
            Cancel
          </button>
        )}
      </td>
    </tr>
  )
})

function Elapsed({ job: j }: { job: Job }) {
  const now = useNow()
  const start = startedAt(j)
  const el = start ? Math.max(0, (now - start) / 1000) : 0
  const est = j.estimate?.duration_s ?? 0
  const frac = est > 0 ? Math.min(1, el / est) : 0
  const over = est > 0 && el > est * 1.1
  return (
    <span class="elapsed">
      <span class="num el-main">{duration(el)}</span>
      {est > 0 && (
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
  if (!j.live || j.state !== 'running') return <span class="muted">{j.state === 'running' ? '–' : 'not yet'}</span>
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
    </>
  )
}

// ---------------------------------------------------------------------------

const SHOW = 40

export function Waiting({
  own,
  others,
  more,
  scope,
  onOpen,
}: {
  own: Job[]
  others: Job[]
  more: Record<string, number>
  scope: Scope
  onOpen: Open
}) {
  const [all, setAll] = useState(false)
  const jobs = scope.mine ? own : [...own, ...others]
  const shown = all ? jobs : jobs.slice(0, SHOW)
  const hidden = scope.mine ? [] : Object.entries(more).filter(([, n]) => n > 0)
  return (
    <section class="section" id="waiting" aria-labelledby="waiting-h">
      <div class="section-head">
        <h2 id="waiting-h">
          Waiting <span class="count num">{jobs.length}</span>
        </h2>
        {jobs.length > 0 && (
          <p class="section-note">
            In the order they will start{others.length > 0 && !scope.mine ? ', each machine in its own queue' : ''}. Each says why it waits.
          </p>
        )}
        <MineToggle scope={scope} others={others.length} />
      </div>
      {jobs.length === 0 ? (
        <p class="quiet-empty">Nothing is waiting. When no machine has room, jobs line up here with the reason they wait.</p>
      ) : (
        <>
          <ol class="queue">
            {shown.map((j, i) => (
              <QueueItem key={`${j.origin}/${j.spec.id}`} job={j} pos={otherOrigin(j, scope.self) ? j.queue_pos || i + 1 : i + 1} self={scope.self} onOpen={onOpen} />
            ))}
          </ol>
          {hidden.map(([o, n]) => (
            <p key={o} class="section-note">
              and {n} more {n === 1 ? 'job' : 'jobs'} of {o} not shown
            </p>
          ))}
          {jobs.length > SHOW && (
            <button type="button" class="btn btn-quiet more" onClick={() => setAll(!all)}>
              {all ? `Show the first ${SHOW}` : `Show all ${jobs.length}`}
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
  return (
    <li id={rowId(j)} class={`qitem${other ? ' is-other' : ' is-own'}${other && j.stale ? ' is-stale-row' : ''}`}>
      <span class="qpos num" aria-label={other ? `Position ${pos} in ${other}'s queue` : `Position ${pos}`}>
        {pos}
      </span>
      <div class="qmain">
        <div class="qline">
          {other ? (
            <code title={cmd}>{cmd}</code>
          ) : (
            <button type="button" class="cmd-link" onClick={() => onOpen(j.spec.id)} title={cmd}>
              <code>{cmd}</code>
            </button>
          )}
          <Waited job={j} />
        </div>
        <div class="qmeta">
          {other ? (
            <span class="origin-other">
              of {other}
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
      <select value={j.spec.priority} onChange={e => setPriority(j, (e.currentTarget as HTMLSelectElement).value as Priority)}>
        <option value="high">High priority</option>
        <option value="normal">Normal priority</option>
        <option value="low">Low priority</option>
      </select>
    </label>
  )
}
