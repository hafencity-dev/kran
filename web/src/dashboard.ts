import type { Snapshot } from './store'
import type { NodeState } from './types'

export type Page = 'overview' | 'running' | 'waiting' | 'last-known' | 'history'

export function route() {
  const hash = location.hash.slice(1)
  const params = new URLSearchParams(hash)
  const tab = params.get('view') ?? hash
  const page: Page = tab === 'running' || tab === 'waiting' || tab === 'history' || tab === 'last-known' ? tab : 'overview'
  return { page, job: params.get('job') }
}

export function status(n: NodeState) {
  // Older daemons only distinguish an unanswered relay in the reason.
  if (n.via && n.status === 'offline' && (n.via_stale ?? n.reason?.startsWith('not seen:'))) return 'unknown'
  return n.status
}

export function counts(s: Snapshot) {
  return {
    active: s.placed.length + s.meshPlaced.length,
    waiting: s.queued.length + s.meshQueued.length,
    unknown: s.nodes.filter((n) => status(n) === 'unknown').length,
    offline: s.nodes.filter((n) => status(n) === 'offline').length,
    omitted: Object.values(s.meshMore).reduce((a, b) => a + b, 0),
  }
}
