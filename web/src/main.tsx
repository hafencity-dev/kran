import { render } from 'preact'
import { useCallback, useEffect, useLayoutEffect, useMemo, useState } from 'preact/hooks'
import { initToken } from './api'
import { ConfirmHost, NowProvider, Toasts } from './components/bits'
import { Banner, Header, Overview, Today, Notices } from './components/Header'
import { History } from './components/History'
import { JobDrawer } from './components/JobDrawer'
import { Jobs, otherOrigin, showJob } from './components/Jobs'
import { Machines } from './components/Machines'
import { route } from './dashboard'
import { store, useSnapshot } from './store'
import type { Job } from './types'
import './styles.css'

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
  const [{ page, job: open }, navigate] = useState(route)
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
    const onHash = () => navigate(route())
    window.addEventListener('hashchange', onHash)
    return () => window.removeEventListener('hashchange', onHash)
  }, [])
  useLayoutEffect(() => {
    window.scrollTo(0, 0)
    document.getElementById('content')?.focus({ preventScroll: true })
  }, [page])

  const openJob = useCallback(
    (id: string) => {
      history.pushState(null, '', '#job=' + encodeURIComponent(id) + '&view=' + page)
      navigate(route())
    },
    [page],
  )
  const openFromMachines = useCallback(
    (j: Job) => {
      if (!otherOrigin(j, snap.self)) return openJob(j.spec.id)
      if (mine) setMine(false)
      location.hash = 'running'
      showJob(j)
    },
    [snap.self, mine, setMine, openJob],
  )
  const closeJob = useCallback(() => {
    if (!route().job) return
    history.replaceState(null, '', '#' + page)
    navigate(route())
  }, [page])

  return (
    <>
      <a
        class="skip"
        href="#content"
        onClick={(e) => {
          e.preventDefault()
          document.getElementById('content')?.focus()
        }}
      >
        Skip to content
      </a>
      <Header snap={snap} page={page} />
      <Banner snap={snap} />
      <main id="content" tabIndex={-1} class={snap.conn !== 'live' ? 'is-stale' : undefined} aria-busy={!snap.loaded}>
        {!snap.loaded ? (
          snap.conn === 'connecting' ? (
            <p class="loading">Connecting to the kran daemon…</p>
          ) : null
        ) : page === 'history' ? (
          <>
            <Today snap={snap} />
            <History jobs={snap.finished} nodes={snap.nodes} onOpen={openJob} />
          </>
        ) : page === 'overview' ? (
          <>
            <Overview snap={snap} />
            <Notices snap={snap} />
            <Machines snap={snap} onOpenJob={openFromMachines} />
            <Jobs page={page} snap={snap} scope={scope} onOpen={openJob} />
          </>
        ) : (
          <>
            <Notices snap={snap} />
            <Jobs page={page} snap={snap} scope={scope} onOpen={openJob} />
          </>
        )}
      </main>
      <footer class="foot">
        {snap.version && (
          <span>
            kran {snap.version.version} · API {snap.version.api}
          </span>
        )}
        {snap.self && <span>Viewing from {snap.self}</span>}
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
