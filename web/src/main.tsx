import { render } from 'preact'
import { useCallback, useEffect, useMemo, useState } from 'preact/hooks'
import { initToken } from './api'
import { ConfirmHost, NowProvider, Toasts } from './components/bits'
import { Banner, Header, Today } from './components/Header'
import { History } from './components/History'
import { JobDrawer } from './components/JobDrawer'
import { otherOrigin, Running, showJob, Waiting } from './components/Jobs'
import { Machines } from './components/Machines'
import { store, useSnapshot } from './store'
import type { Job } from './types'
import './styles.css'

// Deep link: #job=<id> opens that job's details.
function readJobHash(): string | null {
  return new URLSearchParams(location.hash.replace(/^#/, '')).get('job')
}

const MINE_KEY = 'kran.jobs.mine'

function readMine(): boolean {
  try {
    return localStorage.getItem(MINE_KEY) === '1'
  } catch {
    return false
  }
}

function App() {
  const snap = useSnapshot()
  const [open, setOpen] = useState<string | null>(readJobHash)
  // Every machine's jobs by default; "this machine's only" is remembered.
  const [mine, setMineState] = useState(readMine)
  const setMine = useCallback((v: boolean) => {
    setMineState(v)
    try {
      localStorage.setItem(MINE_KEY, v ? '1' : '0')
    } catch {
      /* the filter just is not remembered */
    }
  }, [])
  const scope = useMemo(() => ({ self: snap.self, mine, setMine }), [snap.self, mine, setMine])

  useEffect(() => {
    const onHash = () => setOpen(readJobHash())
    window.addEventListener('hashchange', onHash)
    return () => window.removeEventListener('hashchange', onHash)
  }, [])

  const openJob = useCallback((id: string) => {
    history.pushState(null, '', `#job=${encodeURIComponent(id)}`)
    setOpen(id)
  }, [])
  // A job in a machine's strip: this machine's opens its details; another
  // origin's has none here and leads to its row (shown first if the
  // filter hid it).
  const openFromMachines = useCallback(
    (j: Job) => {
      if (!otherOrigin(j, snap.self)) return openJob(j.spec.id)
      if (mine) setMine(false)
      showJob(j)
    },
    [snap.self, mine, setMine, openJob],
  )
  const closeJob = useCallback(() => {
    if (readJobHash()) history.replaceState(null, '', location.pathname + location.search)
    setOpen(null)
  }, [])

  const dim = snap.conn === 'down' || snap.conn === 'stale' || snap.conn === 'unauthorized'
  return (
    <>
      <a class="skip" href="#running">
        Skip to running jobs
      </a>
      <Header snap={snap} />
      <Banner snap={snap} />
      <main class={dim ? 'is-stale' : undefined} aria-busy={!snap.loaded}>
        {!snap.loaded ? (
          snap.conn === 'connecting' ? <p class="loading">Connecting to the kran daemon.</p> : null
        ) : (
          <>
            <Today snap={snap} />
            <Machines snap={snap} onOpenJob={openFromMachines} />
            <Running own={snap.placed} others={snap.meshPlaced} scope={scope} onOpen={openJob} />
            <Waiting own={snap.queued} others={snap.meshQueued} more={snap.meshMore} scope={scope} onOpen={openJob} />
            <History jobs={snap.finished} nodes={snap.nodes} onOpen={openJob} />
          </>
        )}
      </main>
      <footer class="foot">
        {snap.version && (
          <p class="muted">
            kran {snap.version.version}, API {snap.version.api}
          </p>
        )}
      </footer>
      <JobDrawer id={open} job={open ? snap.jobs.get(open) : undefined} onClose={closeJob} />
      <ConfirmHost />
      <Toasts />
    </>
  )
}

initToken()
store.start()
render(
  <NowProvider>
    <App />
  </NowProvider>,
  document.getElementById('app')!,
)
