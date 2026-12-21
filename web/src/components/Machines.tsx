import { status } from '../dashboard'
import { memo } from 'preact/compat'
import { useState } from 'preact/hooks'
import { drainNode, resumeNode, setReserve } from '../actions'
import { ago, bytes, command, cores, duration, gib, ms, osLabel, pct, rate, shortCommand, validTime } from '../format'
import type { Sample, Snapshot } from '../store'
import type { Job, NodeState, OwnerKind } from '../types'
import { CopyCommand, Icon, ownerKindLabel, ownerKinds, stateLabel, useNow } from './bits'
import { JobCommand, originWords, otherOrigin, startedAt } from './Jobs'
import { Sparkline } from './Sparkline'

interface Props {
  snap: Snapshot
  /** this machine's job: its details; another origin's: its row */
  onOpenJob: (j: Job) => void
}

export function Machines({ snap, onOpenJob }: Props) {
  // Every job the daemon shows, wherever it was sent from: this machine's
  // own and those of the other machines it sees (SPEC §6.10), so each
  // berth shows what runs there on every machine, as on the one that sent it.
  const all = [...snap.placed, ...snap.meshPlaced]
  const byNode = new Map<string, Job[]>()
  for (const j of all) {
    const k = j.node ?? ''
    const arr = byNode.get(k)
    if (arr) arr.push(j)
    else byNode.set(k, [j])
  }
  const [filter, setFilter] = useState('All')
  const rows = snap.nodes.filter((n) => {
    if (filter === 'With jobs') return byNode.has(n.info.name) || (n.status !== 'offline' && n.running > 0)
    if (filter === 'Issues') return n.status !== 'online' || limitation(n) || slow(n)
    return true
  })
  return (
    <section class="section machines" aria-labelledby="machines-h">
      <div class="section-head">
        <h2 id="machines-h">
          Machines <span class="count num">{rows.length}</span>
        </h2>
        <div class="segmented" role="group" aria-label="Filter machines">
          {['All', 'With jobs', 'Issues'].map((f) => (
            <button type="button" key={f} aria-pressed={filter === f} onClick={() => setFilter(f)}>
              {f}
            </button>
          ))}
        </div>
      </div>
      <div class="berths">
        <div class="machine-grid columns" aria-hidden="true">
          <span>Machine</span>
          <span>Status</span>
          <span>Jobs</span>
          <span>CPU busy</span>
          <span>Memory used</span>
          <span>Connection</span>
        </div>
        {rows.map((n) => (
          <Berth
            key={n.info.name}
            node={n}
            self={snap.self}
            jobs={byNode.get(n.info.name) ?? NONE}
            samples={snap.samples.get(n.info.name) ?? NONE}
            onOpenJob={onOpenJob}
          />
        ))}
        {!rows.length && (
          <p class="quiet-empty">
            No machines match this filter.{' '}
            <button class="btn btn-small" onClick={() => setFilter('All')}>
              Show all
            </button>
          </p>
        )}
      </div>
      {snap.nodes.length <= 1 && (
        <div class="teach">
          <p>Link another machine to share work across your devices.</p>
          <CopyCommand cmd="kran link" />
        </div>
      )}
    </section>
  )
}

const NONE: never[] = []

function Legend({ kinds }: { kinds: Set<OwnerKind> }) {
  return (
    <ul class="legend" aria-label="Legend">
      {ownerKinds
        .filter((k) => kinds.has(k))
        .map((k) => (
          <li key={k}>
            <span class={`swatch own-${k}`} aria-hidden="true" />
            {ownerKindLabel[k]}
          </li>
        ))}
      <li>
        <span class="swatch sw-others" aria-hidden="true" />
        Other machines' jobs not listed here
      </li>
      <li>
        <span class="swatch sw-phase" aria-hidden="true" />
        Syncing or setting up
      </li>
      <li>
        <span class="swatch sw-outside" aria-hidden="true" />
        Busy outside kran
      </li>
      <li>
        <span class="swatch sw-free" aria-hidden="true" />
        Free
      </li>
      <li>
        <span class="swatch sw-reserve" aria-hidden="true" />
        Kept for you
      </li>
    </ul>
  )
}

function slow(n: NodeState) {
  return n.link?.connected && (n.link.rtt_ms ?? 0) >= 3000
}

function limitation(n: NodeState) {
  if (n.status === 'offline') return
  if (n.io_gate?.above) return { label: 'High I/O', reason: 'New jobs are paused while disk activity is high.' }
  if (!n.accepts) return { label: 'Local only', reason: 'This machine does not accept remote jobs.' }
  const container = n.info.runtimes?.find((r) => r.kind === 'container')
  if (container?.hold?.reason === 'cache-trim' && !container.available) {
    return { label: 'Cache cleanup', reason: container.reason || 'Container jobs are paused for cache cleanup.' }
  }
  const guest = n.metrics?.runtimes?.container?.inside
  if (guest?.disk_total && guest.disk_free != null) {
    // Match proto.DiskFloor for the scheduler, also on peers without a trim report.
    const floor = Math.max(10 * 2 ** 30, Math.min(Math.floor(guest.disk_total / 20), 20 * 2 ** 30))
    if (guest.disk_free < floor) {
      return {
        label: 'Low VM disk',
        reason: `Linux VM jobs are paused. The VM has ${gib(guest.disk_free, 1)} GiB free and needs at least ${gib(floor, 1)} GiB.`,
      }
    }
  }
  const problems = n.info.runtimes?.filter((r) => r.problem)
  if (problems?.length) return { label: 'Runtime issue', reason: problems.map((r) => r.reason || r.kind + ' unavailable').join(' · ') }
  // VMHostDisk.Short and Fresh (SPEC §6.3). The VM can have plenty of
  // room while the volume holding its disk file prevents another job.
  const disk = n.metrics?.runtimes?.container?.vm_disk
  if (disk && disk.host_total > 0) {
    const age = validTime(n.metrics.time) - validTime(disk.time)
    const GiB = 2 ** 30
    if (age >= -5000 && age <= 90000 && disk.apparent - disk.allocated >= GiB && disk.host_free < 30 * GiB) {
      return {
        label: 'Low disk',
        reason:
          'New Linux VM jobs are paused. The host has ' + (Math.floor((10 * disk.host_free) / GiB) / 10).toFixed(1) + ' GiB free and needs 30 GiB.',
      }
    }
  }
}

const statusText: Record<string, string> = { unknown: 'Unknown', online: 'Online', offline: 'Offline', draining: 'Draining', degraded: 'Degraded' }

type OpenJob = (j: Job) => void

const Berth = memo(function Berth({
  node: n,
  self,
  jobs,
  samples,
  onOpenJob,
}: {
  node: NodeState
  self: string
  jobs: Job[]
  samples: readonly Sample[]
  onOpenJob: OpenJob
}) {
  const i = n.info
  const m = n.metrics
  const offline = n.status === 'offline'
  const [expanded, setExpanded] = useState(false)
  const state = status(n)
  const unknown = state === 'unknown'
  const count = offline ? jobs.length : Math.max(n.running, jobs.length)
  const issue = limitation(n)
  const device = i.os === 'darwin' ? (/book/i.test(i.name + i.hostname) ? 'laptop' : 'machines') : 'server'
  const vm = i.runtimes?.find(
    (r) => r.kind === 'container' && (r.available || r.hold) && (r.os !== i.os || (r.mem > 0 && i.mem_total > 0 && r.mem !== i.mem_total)),
  )
  const room = n.free_by_runtime?.container
  const guest = n.metrics?.runtimes?.container?.inside
  const full = n.slots?.repos?.filter((s) => s.max > 0 && s.busy >= s.max) ?? []
  const reason = n.via ? n.reason?.replace('seen through ' + n.via, '').replace(/^: /, '') : n.reason
  const id = 'details-' + i.name
  return (
    <article class={'berth is-' + state + (expanded ? ' expanded' : '')}>
      <button
        class="machine-grid machine-toggle"
        type="button"
        aria-label={[
          i.name,
          statusText[state],
          count ? count + ' jobs reported' : offline ? 'No job report' : 'No jobs',
          n.via ? 'via ' + n.via : n.self ? 'This machine' : null,
          !offline && 'CPU ' + pct(m?.cpu_busy),
          !offline && 'Memory used ' + bytes(m?.mem_used),
          issue?.label,
        ]
          .filter(Boolean)
          .join(', ')}
        aria-expanded={expanded}
        aria-controls={expanded ? id : undefined}
        onClick={() => setExpanded(!expanded)}
      >
        <span class="identity">
          <span class="device">
            <Icon name={device} />
          </span>
          <span>
            <span class="node-title">
              <span class="node-name">{i.name}</span>
              {n.self && <span class="tag">You</span>}
            </span>
            <span class="os">
              {i.os ? osLabel(i.os, i.arch) : 'Platform unknown'}
              {i.cpus > 0 && ' · ' + i.cpus + ' cores'}
            </span>
          </span>
        </span>
        <span class="status-col">
          <span class="node-status">
            <i class="dot" />
            {statusText[state] ?? state}
          </span>
          {issue && !offline && <span class="small-warning">{issue.label}</span>}
        </span>
        <span class={'node-jobs num' + (count ? ' has-jobs' : '')}>
          <span>{count || (offline ? '–' : 0)}</span>
          <span class="mobile-label">{count === 1 ? ' job' : ' jobs'}</span>
          {offline && !!count && <span class="reported"> reported</span>}
        </span>
        {offline ? (
          <span class="last-update">
            <LastReport node={n} unknown={unknown} />
          </span>
        ) : (
          <>
            <Meter type="cpu" value={m?.cpu_busy} label="CPU" />
            <Meter
              type="memory"
              value={i.mem_total && m ? m.mem_used / i.mem_total : undefined}
              label="Memory"
              text={i.mem_total && m ? gib(m.mem_used) + ' / ' + bytes(i.mem_total) : '–'}
            />
          </>
        )}
        <span class={'link-info num' + (slow(n) ? ' slow' : '')}>
          {n.self ? (
            <>
              <Icon name="machines" />
              Local
            </>
          ) : n.via ? (
            <>
              <Icon name="via" />
              via {n.via}
            </>
          ) : n.link?.connected ? (
            <>
              <Icon name="signal" />
              {n.link.rtt_ms ? ms(n.link.rtt_ms) : 'Direct'}
              {slow(n) && ' · slow'}
            </>
          ) : (
            'No link'
          )}
        </span>
        <span class="chevron">
          <Icon name="down" />
        </span>
      </button>
      {expanded && (
        <div class="machine-detail" id={id}>
          {unknown ? (
            <p class="explain">
              No recent machine report via {n.via}. Jobs below come from their submitting machines. Resource readings are unavailable.
            </p>
          ) : (
            reason && <p class="explain">{reason}</p>
          )}
          {offline && !unknown && !!jobs.length && <p>Other machines still report jobs here. Their status may change when the link returns.</p>}
          {issue?.reason && <p class="explain">{issue.reason}</p>}
          {slow(n) && (
            <p class="explain">
              The round trip to {i.name} takes {ms(n.link.rtt_ms)}. Status requests may time out after 3 seconds.
            </p>
          )}
          <div class="machine-body">
            <div class="allocations">
              {!offline && (
                <>
                  <h3>Job capacity</h3>
                  <Bookings node={n} />
                  <Strip kind="cpu" node={n} self={self} jobs={jobs} onOpenJob={onOpenJob} />
                  <Strip kind="mem" node={n} self={self} jobs={jobs} onOpenJob={onOpenJob} />
                  <Legend kinds={new Set(jobs.map((j) => j.spec.owner.kind))} />
                  {full.length > 0 && (
                    <p class="vm-note slot-warning">
                      {full.length === 1 ? 'One repository has' : full.length + ' repositories have'} no free workspace slots
                      {' '}({full.map((r) => r.busy + '/' + r.max).join(', ')} in use). Other repositories can still have room.
                    </p>
                  )}
                  {n.free_outside_hold && (
                    <p class="vm-note">
                      Outside the priority class · {cores(n.free_outside_hold.cpus)} cores and {bytes(n.free_outside_hold.mem)} free on host
                    </p>
                  )}
                  {guest?.disk_total && guest.disk_free != null ? (
                    <p class="vm-note">VM disk · {gib(guest.disk_free, 1)} GiB free of {bytes(guest.disk_total)}</p>
                  ) : null}
                  {room && (issue || n.status === 'draining' || n.status === 'degraded') && (
                    <p class="vm-note slot-warning">
                      Linux VM · {cores(room.cpus)} cores and {bytes(room.mem)} blocked for new remote jobs
                    </p>
                  )}
                  {vm && (
                    <p class="vm-note">
                      Linux VM · {vm.cpus} cores · {bytes(vm.mem)}
                      {room && !issue && n.status === 'online' && (
                        <strong>
                          {' '}
                          · {cores(room.cpus)} cores and {bytes(room.mem)} available for a job
                        </strong>
                      )}
                      {n.runtime_guard?.container && ' (' + n.runtime_guard.container + ')'}
                    </p>
                  )}
                </>
              )}
              {jobs.length > 0 && (
                <>
                  <h3>Reported jobs</h3>
                  <OnNode jobs={jobs} self={self} here={!!n.self} onOpen={onOpenJob} />
                </>
              )}
              {!offline && n.running > jobs.length && (
                <p>
                  {n.running - jobs.length} more jobs reported by {i.name} without individual job details.
                </p>
              )}
              {offline && !jobs.length && <p>No current job reports.</p>}
            </div>
            <div class="berth-vitals">
              <h3>System</h3>
              <p>
                {i.os_version || osLabel(i.os, i.arch)} · {bytes(i.mem_total)} RAM
                {i.gpus?.[0] && ' · ' + i.gpus[0].model + (i.gpus[0].unified ? ' (unified)' : '')}
                {i.perf_cpus > 0 && i.perf_cpus !== i.cpus && ' · ' + i.perf_cpus + ' performance cores'}
              </p>
              {n.via ? (
                <p>Reported through {n.via}</p>
              ) : (
                n.link?.connected && (
                  <p>
                    Direct link · {ms(n.link.rtt_ms)} · {rate(n.link.bandwidth_bps)}
                  </p>
                )
              )}
              {!offline && (
                <>
                  <div class="vital">
                    CPU {pct(m?.cpu_busy)}
                    <Sparkline samples={samples} pick={(s) => s.cpu} max={1} label="CPU busy" format={pct} />
                  </div>
                  <div class="vital mem-vital">
                    RAM {bytes(m?.mem_used)}
                    <Sparkline samples={samples} pick={(s) => s.mem} max={i.mem_total} label="Memory used" format={bytes} />
                  </div>
                  <VitalsList node={n} />
                </>
              )}
            </div>
          </div>
          {!offline && (
            <div class="node-actions">
              <NodeAction node={n} />
              <ReserveControl node={n} />
            </div>
          )}
        </div>
      )}
    </article>
  )
})

function LastReport({ node, unknown }: { node: NodeState; unknown: boolean }) {
  const age = ago(node.last_seen, useNow())
  return <>{age === '–' ? 'No recent report' : (unknown ? 'Last update ' : 'Last seen ') + age}</>
}

function Meter({ type, label, value, text }: { type: string; label: string; value?: number; text?: string }) {
  return (
    <span class={'meter ' + type}>
      <span class="mobile-label">{label}</span>
      <span class="track">
        <span style={{ width: Math.min(100, Math.max(0, (value || 0) * 100)) + '%' }} />
      </span>
      <span class="num">{text ?? pct(value).replace(' ', '')}</span>
    </span>
  )
}

function VitalsList({ node: n }: { node: NodeState }) {
  const m = n.metrics
  const linux = n.info.os === 'linux'
  return (
    <dl class="vitals">
      <div>
        <dt>Load</dt>
        <dd class="num">{m.load1?.toFixed(1) ?? '–'}</dd>
      </div>
      {linux ? (
        <div>
          <dt title="Pressure stall information, share of time tasks waited (avg10)">Pressure</dt>
          <dd class="num">
            cpu {Math.round(m.cpu_pressure ?? 0)}, mem {Math.round(m.mem_pressure ?? 0)}, io {Math.round(m.io_pressure ?? 0)}
          </dd>
        </div>
      ) : (
        <div>
          <dt>Mem pressure</dt>
          <dd class="num">{Math.round(m.mem_pressure ?? 0)}</dd>
        </div>
      )}
      {m.gpu_util != null && m.gpu_util > 0 ? (
        <div>
          <dt>GPU</dt>
          <dd class="num">{pct(m.gpu_util)}</dd>
        </div>
      ) : null}
      {m.swap_used > 0 && (
        <div>
          <dt>Swap</dt>
          <dd class="num">{bytes(m.swap_used)}</dd>
        </div>
      )}
      <div>
        <dt>Disk free</dt>
        <dd class="num">{bytes(m.disk_free)}</dd>
      </div>
    </dl>
  )
}

// What the machine's jobs asked for, are booked at and use now (SPEC
// §6.3), whether they asked for more cores than kran may use there, and
// what it keeps free (§6.13).
function Bookings({ node: n }: { node: NodeState }) {
  const r = n.reserve
  const keeps = (
    <>
      Keeps {cores(r.cpus)} cores and {bytes(r.mem)} free
      {n.reserve_by ? ` (set from ${n.reserve_by})` : ''}.
    </>
  )
  const a = n.allocated
  const b = n.booked ?? a
  const u = n.in_use
  const over = n.capacity.cpus > 0 && a.cpus > n.capacity.cpus
  return (
    <>
      <table class="resource-ledger num" aria-label="Kran job resources">
        <thead>
          <tr><th scope="col">Jobs</th><th scope="col">Asked</th><th scope="col">Booked</th><th scope="col">In use</th></tr>
        </thead>
        <tbody>
          <tr><th scope="row">Cores</th><td>{cores(a.cpus)}</td><td>{cores(b.cpus)}</td><td>{cores(u?.cpus)}</td></tr>
          <tr><th scope="row">RAM</th><td>{bytes(a.mem)}</td><td>{bytes(b.mem)}</td><td>{bytes(u?.mem)}</td></tr>
        </tbody>
      </table>
      <p class="vm-note booking-note">
        {over && <span class="over">CPU requests exceed capacity. </span>}
        Bars show requests. The scheduler counts bookings. {keeps}
      </p>
    </>
  )
}

const gibOf = (b: number) => String(Math.round((b / 2 ** 30) * 10) / 10)

// Changes what the machine keeps free from kran's jobs (`kran reserve`),
// beside the Drain button.
function ReserveControl({ node: n }: { node: NodeState }) {
  const [open, setOpen] = useState(false)
  const [cpus, setCpus] = useState('')
  const [mem, setMem] = useState('')
  const name = n.info.name
  if (!open)
    return (
      <button type="button" class="btn btn-small" onClick={() => (setCpus(String(n.reserve.cpus)), setMem(gibOf(n.reserve.mem)), setOpen(true))}>
        Edit reserve…
      </button>
    )
  const c = Number(cpus)
  const g = Number(mem)
  const valid = cpus.trim() !== '' && mem.trim() !== '' && Number.isFinite(c) && Number.isFinite(g) && c >= 0 && g >= 0
  return (
    <form
      class="reserve-form"
      aria-label={`What ${name} keeps free from kran's jobs`}
      onSubmit={async (e) => {
        e.preventDefault()
        if (valid && (await setReserve(n, { cpus: c, memGiB: g }))) setOpen(false)
      }}
    >
      <label>
        Cores
        <input type="number" min="0" step="1" inputMode="numeric" value={cpus} onInput={(e) => setCpus((e.target as HTMLInputElement).value)} />
      </label>
      <label>
        GiB
        <input type="number" min="0" step="0.5" inputMode="decimal" value={mem} onInput={(e) => setMem((e.target as HTMLInputElement).value)} />
      </label>
      <button type="submit" class="btn btn-small" disabled={!valid}>
        Keep free
      </button>
      {n.reserve_by && (
        <button type="button" class="btn btn-small" onClick={async () => (await setReserve(n, 'clear')) && setOpen(false)}>
          Back to its config
        </button>
      )}
      <button type="button" class="btn btn-small btn-quiet" onClick={() => setOpen(false)}>
        Cancel
      </button>
    </form>
  )
}

function NodeAction({ node: n }: { node: NodeState }) {
  if (n.status === 'draining')
    return (
      <button type="button" class="btn btn-small" onClick={() => resumeNode(n)}>
        Resume {n.info.name}
      </button>
    )
  if (n.status === 'online' || n.status === 'degraded')
    return (
      <button type="button" class="btn btn-small" onClick={() => drainNode(n)}>
        Drain {n.info.name}
      </button>
    )
  return null
}

// ---------------------------------------------------------------------------
// The strip: one track per resource, scaled to capacity + reserve. Jobs are
// blocks sized by what the scheduler allocated to them; then work outside
// kran, free room, and the owner's reserve.

interface Seg {
  key: string
  v: number
  cls: string
  job?: Job
}

function Strip({ kind, node: n, self, jobs, onOpenJob }: { kind: 'cpu' | 'mem'; node: NodeState; self: string; jobs: Job[]; onOpenJob: OpenJob }) {
  const cpu = kind === 'cpu'
  const val = (r: { cpus: number; mem: number } | undefined) => (r ? (cpu ? r.cpus : r.mem) : 0) || 0
  const cap = val(n.capacity)
  const reserve = val(n.reserve)
  const alloc = val(n.allocated)
  const free = val(n.free)
  // Other origins' jobs are as their origin showed them, up to a round
  // behind the machine's own allocation: a stale one is listed but not
  // drawn, and only the allocation and this machine's own jobs (live)
  // can say the machine is overcommitted.
  const jobsSum = jobs.reduce((s, j) => s + val(j.alloc), 0)
  const ownSum = jobs.filter((j) => !otherOrigin(j, self)).reduce((s, j) => s + val(j.alloc), 0)
  const used = Math.max(alloc, jobsSum)
  const outside = Math.max(0, cap - used - free)
  const total = Math.max(1, Math.max(cap, used + outside + free) + reserve)
  const segs: Seg[] = jobs.map((j) => ({ key: `${j.origin}/${j.spec.id}`, v: val(j.alloc), cls: '', job: j }))
  // Jobs of machines this one does not see (or an older kran) run here
  // too; this daemon only sees them as part of the node's allocation.
  const others = Math.max(0, alloc - jobsSum)
  if (others > (cpu ? 0.05 : 64 * 1024 * 1024)) segs.push({ key: 'others', v: others, cls: 'seg-others' })
  if (outside > 0) segs.push({ key: 'outside', v: outside, cls: 'seg-outside' })
  if (free > 0) segs.push({ key: 'free', v: free, cls: 'seg-free' })
  if (reserve > 0) segs.push({ key: 'reserve', v: reserve, cls: 'seg-reserve' })
  const fmt = (v: number) => (cpu ? cores(v) : gib(v))
  const unit = cpu ? 'cores' : 'GiB'
  const overBy = Math.max(alloc, ownSum) - cap
  const over = overBy > 0
  const summary = `${fmt(used)} ${unit} allocated to ${jobs.length} ${jobs.length === 1 ? 'job' : 'jobs'}${others > 0 ? ' and more from machines not listed here' : ''}${over ? `, ${fmt(overBy)} over capacity` : ''}, ${fmt(free)} free, ${fmt(reserve)} kept for you`
  let x = 0
  return (
    <div class={`strip-row strip-${kind}`}>
      <div class="strip-head">
        <span class="strip-label">{cpu ? 'CPU' : 'Memory'}</span>
        <span class="strip-sum num" aria-hidden="true">
          <b>{fmt(free)}</b> of {fmt(cap)} {unit} free on host
          {over && (
            <span class="over">
              , {cpu ? 'oversubscribed' : 'overcommitted'} by {fmt(overBy)}
            </span>
          )}
        </span>
      </div>
      <div class="strip" role="group" aria-label={`${cpu ? 'CPU' : 'Memory'}: ${summary}`} style={cpu ? { '--cells': String(total) } : undefined}>
        {segs.map((s) => {
          const left = (x / total) * 100
          const width = (s.v / total) * 100
          x += s.v
          const style = { left: `${left}%`, width: `max(2px, calc(${width}% - 2px))` }
          if (!s.job) return <span key={s.key} class={`seg ${s.cls}`} style={style} />
          return <JobBlock key={s.key} job={s.job} self={self} kind={kind} style={style} right={left + width / 2 > 60} onOpen={onOpenJob} />
        })}
      </div>
    </div>
  )
}

function JobBlock({
  job: j,
  self,
  kind,
  style,
  right,
  onOpen,
}: {
  job: Job
  self: string
  kind: 'cpu' | 'mem'
  style: Record<string, string>
  right: boolean
  onOpen: OpenJob
}) {
  const cpu = kind === 'cpu'
  const other = otherOrigin(j, self)
  const open = () => onOpen(j)
  const alloc = cpu ? j.alloc.cpus : j.alloc.mem
  const live = j.live ? (cpu ? j.live.cpus : j.live.mem) : 0
  const ratio = alloc > 0 ? Math.min(1, live / alloc) : 0
  const phase = j.state !== 'running'
  const cmd = command(j.spec.argv, j.spec.shell)
  const label = `${cmd}, ${stateLabel[j.state].toLowerCase()} for ${j.spec.owner.name}${other ? `, ${originWords(j, self)}` : ''}. Allocated ${cores(j.alloc.cpus)} cores and ${bytes(j.alloc.mem)}${j.live ? `, using ${cores(j.live.cpus)} cores and ${bytes(j.live.mem)}` : ''}.`
  const cls = `seg blk own-${j.spec.owner.kind}${phase ? ' blk-phase' : ''}${other ? ' blk-other' : ''}`
  const tip = (
    <span class={`tip${right ? ' tip-right' : ''}`} aria-hidden="true">
      <code>{cmd}</code>
      <span>
        {j.spec.owner.name}, {stateLabel[j.state].toLowerCase()}
        {other ? `, ${originWords(j, self)}` : ''}
      </span>
      <span class="num">{cpu ? `${cores(live)} of ${cores(alloc)} cores in use` : `${bytes(live)} of ${bytes(alloc)} in use`}</span>
    </span>
  )
  if (!cpu) {
    // The memory strip repeats the CPU strip's jobs; one keyboard stop per
    // job is enough, so this one is pointer-only.
    return (
      <span class={cls} style={style} aria-hidden="true" onClick={open}>
        {tip}
      </span>
    )
  }
  return (
    <button type="button" class={cls} style={style} aria-label={label} onClick={open}>
      <span class="blk-label">{phase ? stateLabel[j.state] : shortCommand(j.spec.argv, j.spec.shell)}</span>
      {!phase && <span class="blk-live" style={{ transform: `scaleX(${ratio})` }} />}
      {tip}
    </button>
  )
}

const ON_NODE = 5

/** The jobs in the strip as text: what runs there, who sent it, and what it uses right now. */
function OnNode({ jobs, self, here, onOpen }: { jobs: Job[]; self: string; here: boolean; onOpen: OpenJob }) {
  const shown = jobs.slice(0, ON_NODE)
  return (
    <ul class="onnode" aria-label={here ? 'Jobs running on this machine' : 'Jobs running there'}>
      {shown.map((j) => (
        <OnNodeRow key={`${j.origin}/${j.spec.id}`} job={j} self={self} onOpen={onOpen} />
      ))}
      {jobs.length > ON_NODE && (
        <li class="onnode-more muted">
          and {jobs.length - ON_NODE} more under <a href="#running">Jobs</a>
        </li>
      )}
    </ul>
  )
}

function OnNodeRow({ job: j, self, onOpen }: { job: Job; self: string; onOpen: OpenJob }) {
  const other = otherOrigin(j, self)
  const cmd = command(j.spec.argv, j.spec.shell)
  return (
    <li>
      <span class={`swatch own-${j.spec.owner.kind}`} aria-hidden="true" />
      <span class="on-cmd">
        <button
          type="button"
          class="cmd-link"
          onClick={() => onOpen(j)}
          title={`${cmd} (${j.spec.owner.name}${other ? `, ${originWords(j, self)}` : ''})`}
        >
          <JobCommand job={j} />
        </button>
        {other ? <span class="on-origin">of {other}</span> : <span class="on-origin on-origin-self">from here</span>}
      </span>
      {j.state === 'running' && j.live ? (
        <>
          <span class="num on-cpu">
            {cores(j.live.cpus)}
            <span class="muted">/{cores(j.alloc.cpus)} cores</span>
          </span>
          <span class="num on-mem">
            {gib(j.live.mem)}
            <span class="muted">/{bytes(j.alloc.mem)}</span>
          </span>
        </>
      ) : (
        <span class="on-phase muted">{stateLabel[j.state].toLowerCase()}</span>
      )}
      <OnNodeElapsed job={j} />
    </li>
  )
}

function OnNodeElapsed({ job }: { job: Job }) {
  const now = useNow()
  const s = startedAt(job)
  return <span class="num on-time muted">{s ? duration((now - s) / 1000) : ''}</span>
}
