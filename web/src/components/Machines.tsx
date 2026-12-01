import { memo } from 'preact/compat'
import { useState } from 'preact/hooks'
import { drainNode, resumeNode, setReserve } from '../actions'
import { ago, bytes, command, cores, duration, gib, ms, osLabel, pct, rate, shortCommand } from '../format'
import type { Sample, Snapshot } from '../store'
import type { Job, NodeState, OwnerKind } from '../types'
import { CopyCommand, ownerKindLabel, ownerKinds, stateLabel, useNow } from './bits'
import { originWords, otherOrigin, startedAt } from './Jobs'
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
  const kinds = new Set<OwnerKind>(all.map(j => j.spec.owner.kind))
  const alone = snap.nodes.length <= 1
  return (
    <section class="section machines" id="machines" aria-labelledby="machines-h">
      <div class="section-head">
        <h2 id="machines-h">Machines</h2>
        <Legend kinds={kinds} />
      </div>
      <div class="berths">
        {snap.nodes.map(n => (
          <Berth
            key={n.info.name}
            node={n}
            self={snap.self}
            jobs={byNode.get(n.info.name) ?? NONE}
            samples={snap.samples.get(n.info.name) ?? NONE}
            onOpenJob={onOpenJob}
          />
        ))}
      </div>
      {alone && (
        <div class="teach">
          <p>
            Only {snap.self || 'this machine'} is here, so every job runs locally. Link another machine you can reach over SSH and heavy jobs move to
            whichever has room:
          </p>
          <CopyCommand cmd="kran link <host>" />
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
        .filter(k => kinds.has(k))
        .map(k => (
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

const statusText: Record<string, string> = { online: 'Online', offline: 'Offline', draining: 'Draining', degraded: 'Degraded' }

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
  const gpu = i.gpus?.[0]
  // A container runtime with memory of its own: not on the machine's own
  // kernel (another OS, or another total memory than the machine has).
  const vm = i.runtimes?.find(
    r => r.kind === 'container' && r.available && (r.os !== i.os || (r.mem > 0 && i.mem_total > 0 && r.mem !== i.mem_total)),
  )
  const vmLive = m?.runtimes?.container
  // What a job there would be admitted with now; the strips above show
  // the machine itself (what a native job gets).
  const vmFree = n.free_by_runtime?.container
  return (
    <article class={`berth is-${n.status}${n.self ? ' is-self' : ''}`} aria-labelledby={`node-${i.name}`}>
      <div class="berth-id">
        <h3 id={`node-${i.name}`} class="node-name">
          {i.name}
        </h3>
        <p class="node-status">
          <span class={`dot dot-${n.status}`} aria-hidden="true" />
          <span>{statusText[n.status] ?? n.status}</span>
          {n.self && <span class="tag">this machine</span>}
        </p>
        {n.reason && <NodeReason node={n} />}
        {i.runtimes?.filter(r => r.problem && r.reason).map(r => (
          <p class="node-reason" key={r.kind}>
            Cannot run container jobs: {r.reason}
          </p>
        ))}
        <p class="node-spec">
          {i.os_version || osLabel(i.os, i.arch)}, {i.arch}
        </p>
        <p class="node-spec">
          {i.cpus} cores{i.perf_cpus && i.perf_cpus !== i.cpus ? ` (${i.perf_cpus} performance)` : ''}, {bytes(i.mem_total)}
        </p>
        {gpu && (
          <p class="node-spec">
            {gpu.model}
            {gpu.unified ? ', unified memory' : gpu.mem_total ? `, ${bytes(gpu.mem_total)}` : ''}
          </p>
        )}
        <p class="node-spec node-link">
          {n.self ? (
            'Jobs start here without syncing'
          ) : n.link?.connected ? (
            <>
              {ms(n.link.rtt_ms)} away, {rate(n.link.bandwidth_bps)}
            </>
          ) : (
            'Not connected'
          )}
        </p>
      </div>

      <div class="berth-strips">
        <Strip kind="cpu" node={n} self={self} jobs={jobs} onOpenJob={onOpenJob} />
        <Strip kind="mem" node={n} self={self} jobs={jobs} onOpenJob={onOpenJob} />
        {jobs.length > 0 && <OnNode jobs={jobs} self={self} here={!!n.self} onOpen={onOpenJob} />}
        {!offline && <Bookings node={n} />}
        {vm && !offline && (
          <p class="vm-note">
            Linux jobs run in its Docker VM: {vm.cpus} cores, {bytes(vm.mem)}
            {vmFree
              ? `; a job there gets up to ${cores(vmFree.cpus)} cores and ${bytes(vmFree.mem)} now`
              : vmLive
                ? `, ${bytes(vmLive.mem_available)} available there now`
                : ''}
            .
          </p>
        )}
      </div>

      <div class="berth-vitals">
        <div class="vital">
          <span class="vital-label">CPU busy</span>
          <span class="vital-value num">{offline ? '–' : pct(m?.cpu_busy)}</span>
          <Sparkline samples={samples} pick={s => s.cpu} max={1} label="CPU busy" format={v => pct(v)} />
        </div>
        <div class="vital">
          <span class="vital-label">Memory used</span>
          <span class="vital-value num">{offline ? '–' : `${gib(m?.mem_used ?? 0)} of ${bytes(i.mem_total)}`}</span>
          <Sparkline samples={samples} pick={s => s.mem} max={i.mem_total} label="Memory used" format={v => bytes(v)} />
        </div>
        {!offline && <VitalsList node={n} />}
        <div class="node-actions">
          <NodeAction node={n} />
          {!offline && <ReserveControl node={n} />}
        </div>
      </div>
    </article>
  )
})

function NodeReason({ node: n }: { node: NodeState }) {
  const now = useNow()
  return (
    <p class="node-reason">
      {n.reason}
      {n.status === 'offline' && n.last_seen ? <span class="muted"> Last seen {ago(n.last_seen, now)}.</span> : null}
    </p>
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
  const u = n.in_use
  if (!u || (a.cpus <= 0 && a.mem <= 0)) return <p class="vm-note booking-note">{keeps}</p>
  const b = n.booked
  const lent = b && (cores(b.cpus) !== cores(a.cpus) || bytes(b.mem) !== bytes(a.mem))
  const over = n.capacity.cpus > 0 && a.cpus > n.capacity.cpus
  return (
    <p class="vm-note booking-note">
      {b && lent ? (
        <>
          Jobs here asked for {cores(a.cpus)} cores and {bytes(a.mem)}, are booked at {cores(b.cpus)} cores and {bytes(b.mem)}, use{' '}
          {cores(u.cpus)} cores and {bytes(u.mem)}.{' '}
        </>
      ) : (
        <>
          Jobs here booked {cores(a.cpus)} cores and {bytes(a.mem)}, use {cores(u.cpus)} cores and {bytes(u.mem)}.{' '}
        </>
      )}
      {over && (
        <>
          Oversubscribed: jobs asked for {cores(a.cpus)}, use {cores(u.cpus)} of {cores(n.capacity.cpus)} cores.{' '}
        </>
      )}
      {keeps}
    </p>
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
        Keep free on {name}…
      </button>
    )
  const c = Number(cpus)
  const g = Number(mem)
  const valid = cpus.trim() !== '' && mem.trim() !== '' && Number.isFinite(c) && Number.isFinite(g) && c >= 0 && g >= 0
  return (
    <form
      class="reserve-form"
      aria-label={`What ${name} keeps free from kran's jobs`}
      onSubmit={async e => {
        e.preventDefault()
        if (valid && (await setReserve(n, { cpus: c, memGiB: g }))) setOpen(false)
      }}
    >
      <label>
        Cores
        <input type="number" min="0" step="1" inputMode="numeric" value={cpus} onInput={e => setCpus((e.target as HTMLInputElement).value)} />
      </label>
      <label>
        GiB
        <input type="number" min="0" step="0.5" inputMode="decimal" value={mem} onInput={e => setMem((e.target as HTMLInputElement).value)} />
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
  const offline = n.status === 'offline'
  const free = offline ? 0 : val(n.free)
  // Other origins' jobs are as their origin showed them, up to a round
  // behind the machine's own allocation: a stale one is listed but not
  // drawn, and only the allocation and this machine's own jobs (live)
  // can say the machine is overcommitted.
  const drawn = jobs.filter(j => !(j.stale && otherOrigin(j, self)))
  const jobsSum = drawn.reduce((s, j) => s + val(j.alloc), 0)
  const ownSum = jobs.filter(j => !otherOrigin(j, self)).reduce((s, j) => s + val(j.alloc), 0)
  const used = Math.max(alloc, jobsSum)
  const outside = offline ? 0 : Math.max(0, cap - used - free)
  const total = Math.max(cap, used + outside + free) + reserve
  const segs: Seg[] = drawn.map(j => ({ key: `${j.origin}/${j.spec.id}`, v: val(j.alloc), cls: '', job: j }))
  // Jobs of machines this one does not see (or an older kran) run here
  // too; this daemon only sees them as part of the node's allocation.
  const others = offline ? 0 : Math.max(0, alloc - jobsSum)
  if (others > (cpu ? 0.05 : 64 * 1024 * 1024)) segs.push({ key: 'others', v: others, cls: 'seg-others' })
  if (outside > 0) segs.push({ key: 'outside', v: outside, cls: 'seg-outside' })
  if (free > 0) segs.push({ key: 'free', v: free, cls: 'seg-free' })
  if (reserve > 0) segs.push({ key: 'reserve', v: reserve, cls: 'seg-reserve' })
  const fmt = (v: number) => (cpu ? cores(v) : gib(v))
  const unit = cpu ? 'cores' : 'GiB'
  const overBy = Math.max(alloc, ownSum) - cap
  const over = overBy > 0
  const summary = offline
    ? `${n.info.name} is offline`
    : `${fmt(used)} ${unit} allocated to ${drawn.length} ${drawn.length === 1 ? 'job' : 'jobs'}${others > 0 ? ' and more from machines not listed here' : ''}${over ? `, ${fmt(overBy)} over capacity` : ''}, ${fmt(free)} free, ${fmt(reserve)} kept for you`
  let x = 0
  return (
    <div class={`strip-row strip-${kind}`}>
      <div class="strip-head">
        <span class="strip-label">{cpu ? 'CPU' : 'Memory'}</span>
        <span class="strip-sum num" aria-hidden="true">
          {offline ? (
            'offline'
          ) : (
            <>
              <b>{fmt(free)}</b> of {fmt(cap)} {unit} free
              {over && (
                <span class="over">
                  , {cpu ? 'oversubscribed' : 'overcommitted'} by {fmt(overBy)}
                </span>
              )}
            </>
          )}
        </span>
      </div>
      <div
        class={`strip${offline ? ' strip-off' : ''}`}
        role="group"
        aria-label={`${cpu ? 'CPU' : 'Memory'}: ${summary}`}
        style={cpu ? { '--cells': String(total) } : undefined}
      >
        {segs.map(s => {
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
  const cls = `seg blk own-${j.spec.owner.kind}${phase ? ' blk-phase' : ''}${other ? ' blk-other' : ''}${other && j.stale ? ' blk-stale' : ''}`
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
      {shown.map(j => (
        <OnNodeRow key={`${j.origin}/${j.spec.id}`} job={j} self={self} onOpen={onOpen} />
      ))}
      {jobs.length > ON_NODE && (
        <li class="onnode-more muted">
          and {jobs.length - ON_NODE} more under <a href="#running">Running</a>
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
          <code>{cmd}</code>
        </button>
        {other ? (
          <span class={`on-origin${j.stale ? ' is-stale-row' : ''}`}>of {other}</span>
        ) : (
          <span class="on-origin on-origin-self">from here</span>
        )}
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
