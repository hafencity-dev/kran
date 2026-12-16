import { useLayoutEffect, useState } from 'preact/hooks'
import { counts, status, type Page } from '../dashboard'
import { clock, duration, validTime } from '../format'
import { store, type Snapshot } from '../store'
import { CopyCommand, Icon, useNow } from './bits'

function Theme() {
  const [theme, setTheme] = useState(() => {
    try {
      return localStorage.getItem('kran.theme') || 'system'
    } catch {
      return 'system'
    }
  })
  const next = theme === 'system' ? 'dark' : theme === 'dark' ? 'light' : 'system'
  const label = 'Theme: ' + theme + '. Switch to ' + next
  useLayoutEffect(() => {
    document.documentElement.dataset.theme = theme
  }, [theme])
  return (
    <button
      class="btn btn-quiet btn-icon theme"
      title={label}
      aria-label={label}
      onClick={() => {
        setTheme(next)
        try {
          localStorage.setItem('kran.theme', next)
        } catch {
          /* tab only */
        }
      }}
    >
      <Icon name={theme === 'system' ? 'machines' : theme === 'dark' ? 'moon' : 'sun'} />
    </button>
  )
}

export function Header({ snap, page }: { snap: Snapshot; page: Page }) {
  const { active, waiting } = counts(snap)
  const tab = page === 'waiting' || page === 'last-known' ? 'running' : page
  const nav = [
    ['overview', 'grid', 'Overview'],
    ['running', 'jobs', 'Jobs'],
    ['history', 'history', 'History'],
  ]
  return (
    <header class="top">
      <div class="top-inner">
        <a class="brand" href="#overview" aria-label="kran overview">
          <svg class="mark" viewBox="0 0 32 32" aria-hidden="true">
            <path d="M3 28V4h26v5H8v19z" />
            <rect x="16" y="14" width="12" height="14" rx="1.5" />
          </svg>
          kran
        </a>
        <nav class="jump" aria-label="Dashboard">
          {nav.map(([id, icon, label]) => (
            <a key={id} href={'#' + id} aria-current={tab === id ? 'page' : undefined}>
              <Icon name={icon} />
              {label}
              {id === 'running' && <span class="count num">{active + waiting}</span>}
            </a>
          ))}
        </nav>
        <ConnStatus snap={snap} />
        <Theme />
      </div>
    </header>
  )
}

function ConnStatus({ snap }: { snap: Snapshot }) {
  const labels = {
    connecting: 'Connecting',
    live: 'Local feed live',
    stale: 'Feed delayed',
    reconnecting: 'Reconnecting',
    down: 'Disconnected',
    unauthorized: 'Needs token',
  }
  return (
    <div class="source">
      <span class="source-name">{snap.self}</span>
      <span class={'conn conn-' + snap.conn} role="status">
        <i class="dot" />
        {labels[snap.conn]}
      </span>
    </div>
  )
}

export function Banner({ snap }: { snap: Snapshot }) {
  const now = useNow()
  if (snap.conn === 'unauthorized') {
    return (
      <div class="banner banner-bad" role="alert">
        <p>
          <strong>This dashboard needs a token.</strong> The daemon only shows its data to links that carry one. On{' '}
          {snap.self || 'the machine running kran'}, run
        </p>
        <CopyCommand cmd="kran ui --print-url" />
        <p>and open the link it prints.{snap.connDetail ? ` (${snap.connDetail})` : ''}</p>
      </div>
    )
  }
  if (snap.loaded && (snap.conn === 'stale' || snap.conn === 'reconnecting'))
    return (
      <div class="banner notice" role="status">
        <Icon name="retry" /> Showing the last snapshot from {clock(new Date(snap.lastEventAt).toISOString())}. Waiting for the local daemon to
        reconnect.
      </div>
    )
  if (snap.conn !== 'down') return null
  const wait = Math.max(0, Math.ceil((snap.retryAt - now) / 1000))
  return (
    <div class="banner banner-bad" role="alert">
      <p>
        <strong>The kran daemon is not answering.</strong>{' '}
        {snap.loaded ? `What you see is from ${clock(new Date(snap.lastEventAt).toISOString())} and may be out of date. ` : ''}
        Jobs still run locally without it. Start it with
      </p>
      <CopyCommand cmd="kran service start" />
      <p class="banner-retry">
        {snap.connDetail && <span>{snap.connDetail}. </span>}
        {wait > 0 ? `Trying again in ${wait} s.` : 'Trying again.'}{' '}
        <button type="button" class="btn btn-small" onClick={() => store.retryNow()}>
          Try now
        </button>
      </p>
    </div>
  )
}

export function Notices({ snap }: { snap: Snapshot }) {
  const { unknown, omitted } = counts(snap)
  const relays = [...new Set(snap.nodes.filter((n) => status(n) === 'unknown').map((n) => n.via))]
  if (!unknown && !snap.lastKnown.length && !omitted) return null
  return (
    <aside class="notice" role="status">
      <Icon name="infra_error" />
      <div>
        {unknown > 0 && (
          <p>
            <strong>Updates delayed via {relays.join(', ')}.</strong> {unknown === 1 ? 'One machine has' : unknown + ' machines have'} no current
            status. Job reports arrive separately.
          </p>
        )}
        {snap.lastKnown.length > 0 && (
          <p>
            {snap.lastKnown.length} {snap.lastKnown.length === 1 ? 'older job report is' : 'older job reports are'} excluded from live counts.{' '}
            <a href="#last-known">Last known jobs →</a>
          </p>
        )}
        {omitted > 0 && (
          <p>
            Additional jobs outside this view ·{' '}
            {Object.entries(snap.meshMore)
              .map(([name, n]) => n + ' from ' + name)
              .join(', ')}
            .
          </p>
        )}
      </div>
    </aside>
  )
}

export function Overview({ snap }: { snap: Snapshot }) {
  const { active, waiting, unknown, offline } = counts(snap)
  const here = [...snap.placed, ...snap.meshPlaced].filter((j) => j.node === snap.self).length
  const down = [unknown && unknown + ' unknown', offline && offline + ' offline'].filter(Boolean).join(' · ')
  const s = snap.stats
  const over = [...snap.placed, ...snap.meshPlaced].filter((j) => {
    const start = validTime(j.started_at)
    return start && j.estimate.duration_s > 0 && (snap.lastEventAt - start) / 1000 > j.estimate.duration_s * 1.1
  }).length
  return (
    <section class="summary num" aria-label="Overview">
      <h1 class="sr-only">Overview</h1>
      <div class="metric reachable">
        <span>
          <Icon name="server" /> Reachable
        </span>
        <strong>
          {snap.nodes.length - offline - unknown}
          <small> / {snap.nodes.length}</small>
        </strong>
        <p>{down || 'All machines reporting'}</p>
      </div>
      <a class="metric active" href="#running">
        <span>
          <Icon name="running" /> Active jobs
        </span>
        <strong>{active}</strong>
        <p>
          {here} here{over > 0 && ' · ' + over + ' over estimate'}
        </p>
      </a>
      <a class="metric pending" href="#waiting">
        <span>
          <Icon name="queued" /> Waiting
        </span>
        <strong>{waiting}</strong>
        <p>{waiting ? <Oldest snap={snap} /> : unknown ? 'No wait reported' : 'Queue clear'}</p>
      </a>
      <a class="metric saved" href="#history">
        <span>
          <Icon name="speed" /> Time saved today
        </span>
        <strong>{s?.saved_seconds_today ? '≈ ' + duration(s.saved_seconds_today) : '0 s'}</strong>
        <p>{s?.jobs_today ? s.offloaded_today + ' offloaded from ' + snap.self : 'No jobs sent from ' + snap.self}</p>
      </a>
    </section>
  )
}

function Oldest({ snap }: { snap: Snapshot }) {
  const now = useNow()
  const times = [...snap.queued, ...snap.meshQueued].map((j) => validTime(j.queued_at)).filter(Number.isFinite)
  return <>{times.length ? 'Longest wait ' + duration(Math.max(0, now - Math.min(...times)) / 1000) : 'View queue'}</>
}

export function Today({ snap }: { snap: Snapshot }) {
  const s = snap.stats
  if (!s) return null
  const cpus = Object.entries(s.cpu_seconds_by_node ?? {})
    .filter(([, v]) => v > 0)
    .sort((a, b) => b[1] - a[1])
  return (
    <>
      <h1>History</h1>
      <p class="subtitle">
        Jobs submitted from <strong>{snap.self}</strong>. Each machine keeps its own history.
      </p>
      <div class="today">
        <div>
          <h3>Today on {snap.self}</h3>
          <dl class="totals num">
            <div>
              <dt>Jobs</dt>
              <dd>{s.jobs_today}</dd>
            </div>
            <div>
              <dt>Offloaded</dt>
              <dd>{s.offloaded_today}</dd>
            </div>
            <div>
              <dt>Est. time saved</dt>
              <dd>{duration(s.saved_seconds_today)}</dd>
            </div>
            <div>
              <dt>Local fallbacks</dt>
              <dd>{s.fallbacks_today ?? 0}</dd>
            </div>
            <div>
              <dt>kran errors</dt>
              <dd>{s.failed_infra_today ?? 0}</dd>
            </div>
          </dl>
        </div>
        {cpus.length > 0 && (
          <figure class="cpu-by-node">
            <figcaption>CPU time by machine</figcaption>
            <table class="hbars">
              <tbody>
                {cpus.map(([name, v]) => (
                  <tr key={name}>
                    <th scope="row">{name}</th>
                    <td class="hbar-cell">
                      <span class="hbar" style={{ width: (v / cpus[0][1]) * 100 + '%' }} />
                    </td>
                    <td class="r num">{duration(v)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </figure>
        )}
      </div>
    </>
  )
}

export function Activity({ snap }: { snap: Snapshot }) {
  if (!snap.activity.length) return null
  return (
    <section class="section">
      <div class="section-head">
        <h2>Recent events</h2>
      </div>
      <ul class="activity">
        {snap.activity.slice(0, 6).map((a, index) => (
          <li key={index} class={'act-' + a.level}>
            <span class="num muted">{clock(new Date(a.time).toISOString())}</span> {a.msg}
          </li>
        ))}
      </ul>
    </section>
  )
}
