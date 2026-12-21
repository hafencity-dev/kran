// Exercise the embedded UI without a daemon or a network connection.
import assert from 'node:assert/strict'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { chromium } from 'playwright-core'

const dist = new URL('../../internal/ui/dist/', import.meta.url)
const now = new Date().toISOString()
const before = new Date(Date.now() - 45000).toISOString()
const room = { cpus: 4, mem: 8 * 2 ** 30 }
function machine(name, extra = {}) {
  return {
    info: { name, os: 'linux', arch: 'arm64', cpus: 8, mem_total: 16 * 2 ** 30, runtimes: [] },
    metrics: { time: now, cpu_busy: 0.32, mem_used: room.mem, disk_free: room.mem },
    status: 'online',
    running: 0,
    accepts: true,
    link: {},
    free: room,
    capacity: room,
    allocated: { cpus: 0, mem: 0 },
    reserve: room,
    last_seen: now,
    ...extra,
  }
}
function job(id, extra = {}) {
  return {
    spec: {
      id,
      argv: ['go', 'test', id],
      workspace: { name: 'kran' },
      req: room,
      owner: { name: 'Dev', kind: 'human', id: 'dev' },
      priority: 'normal',
    },
    state: 'running',
    origin: 'gx10',
    node: 'devmac',
    queued_at: before,
    started_at: before,
    alloc: room,
    estimate: { ...room, duration_s: 30 },
    usage: {},
    seen_at: now,
    ...extra,
  }
}
const state = {
  self: 'macbook-main',
  nodes: [
    machine('macbook-main', { self: true }),
    machine('gx10', { link: { connected: true, rtt_ms: 4648 } }),
    machine('devmac', { via: 'gx10', via_stale: true, status: 'offline', last_seen: before }),
    machine('mini', { via: 'gx10', status: 'offline', reason: 'seen through gx10: offline' }),
    machine('old', { via: 'gx10', status: 'offline', reason: 'not seen: only gx10 links it', last_seen: before }),
  ],
  jobs: [job('local', { origin: 'macbook-main', node: 'gx10' })],
  mesh_jobs: [
    job('remote'),
    job('outdated', { stale: true, seen_at: before }),
    job('waiting', { state: 'queued', node: '', reason: 'needs 12 cores', queue_pos: 1 }),
  ],
  stats: { jobs_today: 1, offloaded_today: 1, saved_seconds_today: 4 },
}

async function dashboard(t) {
  const b = await chromium.launch()
  t.after(() => b.close())
  const p = await b.newPage({ reducedMotion: 'reduce' })
  p.setDefaultTimeout(6000)
  const errors = []
  p.on('pageerror', (e) => errors.push(e.message))
  t.after(() => assert.deepEqual(errors, []))
  await p.addInitScript(() => {
    window.EventSource = class extends EventTarget {
      constructor(url) {
        super()
        if (url.includes('/log?')) {
          queueMicrotask(() => this.onmessage({ data: JSON.stringify({ data: 'test started\nfinished\n' }) }))
          return
        }
        window.send = (type, data) => this.onmessage({ data: JSON.stringify({ type, data }) })
      }
      close() {}
    }
  })
  await p.route('**/*', (route) => {
    const path = new URL(route.request().url()).pathname
    if (path === '/api/v1/state') return route.fulfill({ json: state })
    if (path.startsWith('/api/')) return route.fulfill({ json: [] })
    return route.fulfill({ path: fileURLToPath(new URL(path.slice(1) || 'index.html', dist)) })
  })
  await p.goto('http://kran.test/')
  await p.waitForSelector('.berth')
  await p.evaluate((s) => window.send('state', s), state)
  return p
}

test('relay outage, actual offline peer and independent job updates', async (t) => {
  const p = await dashboard(t)
  const row = (name) => p.locator('.berth').filter({ has: p.getByText(name, { exact: true }).first() })
  const dev = row('devmac')
  assert.match(await dev.innerText(), /Unknown/)
  assert.match(await row('old').innerText(), /Unknown/)
  assert.match(await row('mini').innerText(), /Offline/)
  assert.match(await dev.innerText(), /gx10/)
  assert.doesNotMatch(await dev.innerText(), /32%/)
  await dev.getByRole('button').first().click()
  assert.equal(await dev.getByRole('button', { name: /Drain/ }).count(), 0)
  await p.evaluate((n) => window.send('node', n), machine('devmac', { via: 'gx10', running: 1 }))
  await dev.getByText('Online', { exact: true }).waitFor()
  assert.doesNotMatch(await dev.innerText(), /Not connected/)
  await dev.locator('.onnode .cmd-link').first().click()
  await p.locator('#job-gx10-remote').waitFor()
  assert.equal(await p.locator('#job-gx10-remote .cell-actions button').count(), 0)
  assert.equal(await p.locator('.running tbody tr').count(), 2)
  await p
    .getByRole('link', { name: /Last known/ })
    .first()
    .click()
  await p.getByText('go test outdated').first().waitFor()
})

test('filtering, navigation, output, confirmation and narrow screens', async (t) => {
  const p = await dashboard(t)
  const narrow = async () => assert.equal(await p.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)
  await p.setViewportSize({ width: 360, height: 800 })
  await narrow()
  await p.getByRole('button', { name: 'With jobs' }).click()
  assert.equal(await p.locator('.berth').count(), 2)
  await p.locator('.machine-toggle').filter({ hasText: 'gx10' }).filter({ hasText: 'Online' }).click()
  await p.getByRole('button', { name: 'Drain gx10' }).click()
  await p.locator('.confirm[open]').waitFor()
  await p.keyboard.press('Escape')
  await p.getByRole('button', { name: 'Edit reserve…' }).click()
  await p.locator('.reserve-form').waitFor()
  await narrow()
  await p.locator('.jump a[href="#running"]').click()
  const search = p.getByRole('searchbox')
  await search.fill('remote')
  assert.equal(await p.locator('.running tbody tr').count(), 1)
  await search.fill('')
  await p.getByRole('checkbox').check()
  assert.equal(await p.locator('.running tbody tr').count(), 1)
  await p.locator('.running .cmd-link').first().click()
  await p.locator('.drawer[open]').waitFor()
  await p.getByRole('button', { name: 'Show output' }).click()
  await p.getByRole('searchbox', { name: 'Filter output' }).fill('test')
  assert.equal(await p.locator('.log-body .ll').count(), 1)
  assert.match(await p.locator('.log-body').innerText(), /test started/)
  await p.getByRole('button', { name: 'Close job details' }).click()
  await p.locator('.drawer[open]').waitFor({ state: 'hidden' })
  assert.match(p.url(), /#running$/)
  await p.getByRole('checkbox').uncheck()
  await p.locator('.job-tabs a[href="#waiting"]').click()
  await p.getByText('needs 12 cores').waitFor()
  await narrow()
  await p.locator('.jump a[href="#history"]').click()
  await p.getByRole('heading', { name: 'Finished jobs' }).waitFor()
  await narrow()
})

test('current mesh jobs replace expired reports and history stays local', async (t) => {
  const p = await dashboard(t)
  const late = job('late', { stale: true, seen_at: before })
  await p.evaluate((jobs) => window.send('mesh.jobs', { jobs }), [late])
  await p.locator('.metric.active strong').filter({ hasText: /^1$/ }).waitFor()
  await p.getByText('1 older job report', { exact: false }).waitFor()
  assert.equal(await p.locator('.metric.active strong').innerText(), '1')
  await p.evaluate(() => window.send('mesh.jobs', { jobs: [] }))
  await p.getByText('1 older job report', { exact: false }).waitFor({ state: 'hidden' })
  await p.evaluate((j) => window.send('job', j), job('local', { state: 'failed', origin: state.self, node: 'gx10', ended_at: now, exit_code: 3 }))
  await p.locator('.jump a[href="#history"]').click()
  await p.getByText('Exit 3').waitFor()
  assert.equal(await p.locator('.history tbody tr').count(), 1)
  await p.getByRole('combobox', { name: 'Result' }).selectOption('succeeded')
  await p.getByText('No finished job matches these filters.').waitFor()
  await p.getByRole('button', { name: 'Clear filters' }).click()
  await p.getByText('Exit 3').waitFor()
})

test('shows actual usage, booking and a blocked VM when the host still has room', async (t) => {
  const p = await dashboard(t)
  const n = machine('gx10', {
    info: { ...machine('gx10').info, os: 'darwin', runtimes: [{ kind: 'container', os: 'linux', available: false,
      hold: { reason: 'cache-trim', waiting: 2 }, reason: 'Waiting for two jobs before cache cleanup' }] },
    allocated: room, booked: { cpus: 3, mem: 6 * 2 ** 30 }, in_use: { cpus: 1, mem: 2 ** 30 },
  })
  await p.evaluate((v) => window.send('node', v), n)
  const row = p.locator('.berth').filter({ hasText: 'gx10' }).filter({ hasText: 'Online' }).first()
  await row.getByText('Cache cleanup', { exact: true }).waitFor()
  await row.locator('.machine-toggle').click()
  assert.match(await row.innerText(), /Waiting for two jobs/)
  const ledger = row.locator('.resource-ledger')
  assert.match(await ledger.innerText(), /Booked/i)
  assert.match(await ledger.innerText(), /In use/i)
  assert.match(await ledger.innerText(), /6 GiB/)
  assert.match(await ledger.innerText(), /2 GiB|1 GiB/)
  await p.setViewportSize({ width: 360, height: 800 })
  assert.equal(await p.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true)
})

test('shows why VM capacity cannot be used and clears the warning on recovery', async (t) => {
  const p = await dashboard(t)
  const n = machine('gx10', {
    info: { ...machine('gx10').info, os: 'darwin', runtimes: [{ kind: 'container', os: 'linux', available: true, cpus: 4, mem: room.mem }] },
    free_by_runtime: { container: room },
    metrics: { ...machine('gx10').metrics, runtimes: { container: { inside: { disk_free: 8 * 2 ** 30, disk_total: 80 * 2 ** 30 } } } },
    slots: { repos: [{ busy: 4, max: 4 }] },
  })
  await p.evaluate((v) => window.send('node', v), n)
  const row = p.locator('.berth').filter({ has: p.getByText('gx10', { exact: true }).first() }).filter({ hasText: 'Online' }).first()
  await row.getByText('Low VM disk', { exact: true }).waitFor()
  await row.locator('.machine-toggle').click()
  assert.match(await row.innerText(), /4\/4 in use/)
  assert.match(await row.innerText(), /4 cores and 8 GiB blocked/)
  assert.doesNotMatch(await row.innerText(), /available for a job/)
  n.metrics.runtimes.container.inside.disk_free = 22 * 2 ** 30
  n.slots.repos[0].busy = 3
  await p.evaluate((v) => window.send('node', v), n)
  await row.getByText(/available for a job/).waitFor()
  assert.doesNotMatch(await row.innerText(), /Low VM disk|4\/4 in use|blocked/)
})
