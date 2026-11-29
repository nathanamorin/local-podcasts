// Browser telemetry, end to end: the Faro SDK in the UI -> POST /client-telemetry
// (CRA dev proxy -> real backend) -> Prometheus metrics on /metrics. The e2e
// stack has no Faro collector configured, so the backend drops payloads after
// recording metrics; these tests check both the payloads the browser sends and
// the metrics the server derives from them.
const fs = require('fs')
const path = require('path')
const { test, expect } = require('@playwright/test')

const FEED_URL = process.env.E2E_FEED_URL || 'http://fixtures/feed.xml'
const SHOW_NAME = 'E2E Fixture Show'
const TONE_MP3 = fs.readFileSync(path.join(__dirname, 'fixtures', 'tone.mp3'))

// ---- helpers ---------------------------------------------------------------

// Records every telemetry payload the page sends.
function captureTelemetry(page) {
  const payloads = []
  page.on('request', (req) => {
    if (req.method() !== 'POST' || !req.url().endsWith('/client-telemetry')) return
    try { payloads.push(req.postDataJSON()) } catch { /* ignore */ }
  })
  return {
    payloads,
    events: (name) => payloads.flatMap((p) => p.events || []).filter((e) => e.name === name),
    measurements: (type) => payloads.flatMap((p) => p.measurements || []).filter((m) => m.type === type),
    exceptions: () => payloads.flatMap((p) => p.exceptions || []),
  }
}

// Sums every sample of `name` whose labels include all of `labels`.
async function metric(request, name, labels = {}) {
  const res = await request.get('/metrics')
  expect(res.ok()).toBeTruthy()
  const text = await res.text()
  let total = 0
  for (const line of text.split('\n')) {
    if (!line.startsWith(name)) continue
    const m = line.match(/^([a-zA-Z_:][\w:]*)(\{([^}]*)\})?\s+(\S+)/)
    if (!m || m[1] !== name) continue
    const have = Object.fromEntries([...(m[3] || '').matchAll(/(\w+)="([^"]*)"/g)].map((x) => [x[1], x[2]]))
    if (Object.entries(labels).every(([k, v]) => have[k] === v)) total += Number(m[4])
  }
  return total
}

async function expectMetricIncrease(request, name, labels, before) {
  await expect.poll(() => metric(request, name, labels), { timeout: 15000 }).toBeGreaterThan(before)
}

// Returns the fixture show and its episodes, subscribing to it if needed.
async function fixtureShow(request) {
  const find = async () => {
    const res = await request.get('/podcasts?page_size=100')
    const { podcasts = [] } = await res.json()
    return podcasts.find((p) => p.name === SHOW_NAME)
  }
  let show = await find()
  if (!show) {
    const res = await request.post('/podcasts', { data: { rss_url: FEED_URL } })
    expect(res.ok()).toBeTruthy()
    show = await find()
  }
  const res = await request.get(`/podcasts/${show.id}/episodes?page_size=50`)
  const { episodes } = await res.json()
  const episode = episodes.find((e) => e.name === 'Fixture Episode One')
  return { show, episode }
}

// Playback state is persisted in localStorage; start each test clean.
test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    if (!sessionStorage.getItem('e2e-cleared')) {
      localStorage.clear()
      sessionStorage.setItem('e2e-cleared', '1')
    }
  })
})

// ---- page load, errors, API failures --------------------------------------

test('reports page-load timing to /client-telemetry', async ({ page, request }) => {
  const t = captureTelemetry(page)
  const before = await metric(request, 'local_podcasts_client_page_load_seconds_count')

  await page.goto('/')

  await expect.poll(() => t.events('faro.performance.navigation').length, { timeout: 15000 }).toBeGreaterThan(0)
  const nav = t.events('faro.performance.navigation')[0]
  expect(Number(nav.attributes.pageLoadTime)).toBeGreaterThan(0)
  expect(t.payloads[0].meta.app.name).toBe('local-podcasts')
  await expectMetricIncrease(request, 'local_podcasts_client_page_load_seconds_count', {}, before)
})

test('reports uncaught JavaScript errors', async ({ page, request }) => {
  const t = captureTelemetry(page)
  await page.goto('/')
  const before = await metric(request, 'local_podcasts_client_exceptions_total')

  await page.evaluate(() => setTimeout(() => { throw new Error('e2e telemetry boom') }))

  await expect.poll(() => t.exceptions().some((e) => e.value === 'e2e telemetry boom'), { timeout: 15000 }).toBe(true)
  await expectMetricIncrease(request, 'local_podcasts_client_exceptions_total', {}, before)
})

test('reports failed API calls by route', async ({ page, request }) => {
  const t = captureTelemetry(page)
  const labels = { route: '/me/favorites', issue: 'failed' }
  const before = await metric(request, 'local_podcasts_client_api_request_issues_total', labels)
  await page.route('**/me/favorites', (route) => route.fulfill({ status: 500, body: '{}' }))

  await page.goto('/')

  await expect.poll(() => t.events('api_request_failed').some(
    (e) => e.attributes.path === '/me/favorites' && e.attributes.status === '500'), { timeout: 15000 }).toBe(true)
  await expectMetricIncrease(request, 'local_podcasts_client_api_request_issues_total', labels, before)
})

// ---- playback ---------------------------------------------------------------

test('reports stream errors while an episode is not downloaded yet', async ({ page, request }) => {
  // No worker runs in the e2e stack, so episodes are never downloaded and
  // the real /stream endpoint answers 503 + Retry-After.
  const { show, episode } = await fixtureShow(request)
  const t = captureTelemetry(page)
  const missingBefore = await metric(request, 'local_podcasts_stream_requests_total', { result: 'missing' })
  const errorsBefore = await metric(request, 'local_podcasts_client_events_total', { event: 'stream_error' })

  await page.goto(`/podcast/${show.id}/episode/${episode.id}`)
  await page.getByRole('button', { name: `Play ${episode.name}` }).click()

  await expect.poll(() => t.events('stream_error').length, { timeout: 15000 }).toBeGreaterThan(0)
  const err = t.events('stream_error')[0].attributes
  expect(err.episode_id).toBe(episode.id)
  expect(err.retry).toBe('0')
  await expectMetricIncrease(request, 'local_podcasts_stream_requests_total', { result: 'missing' }, missingBefore)
  await expectMetricIncrease(request, 'local_podcasts_client_events_total', { event: 'stream_error' }, errorsBefore)
})

test('measures stream startup and reports playback stalls', async ({ page, request }) => {
  const { show, episode } = await fixtureShow(request)
  const t = captureTelemetry(page)

  // Serve a real (tiny) mp3 for the stream, delayed so startup is measurable.
  const STARTUP_DELAY_MS = 1500
  await page.route('**/stream', async (route) => {
    await new Promise((r) => setTimeout(r, STARTUP_DELAY_MS))
    await route.fulfill({ status: 200, contentType: 'audio/mpeg', body: TONE_MP3 })
  })

  const stall = (kind, outcome) => ({ kind, outcome, player: 'local' })
  const startupBefore = await metric(request, 'local_podcasts_client_stream_startup_seconds_count', { player: 'local' })
  const midBefore = await metric(request, 'local_podcasts_client_playback_stall_seconds_count', stall('midstream', 'recovered'))
  const seekBefore = await metric(request, 'local_podcasts_client_playback_stall_seconds_count', stall('seek', 'recovered'))
  const abandonedBefore = await metric(request, 'local_podcasts_client_playback_stall_seconds_count', stall('midstream', 'abandoned'))

  await page.goto(`/podcast/${show.id}/episode/${episode.id}`)
  await page.getByRole('button', { name: `Play ${episode.name}` }).click()

  // Startup: pressing play -> audio playing, including the delayed response.
  await expect.poll(() => t.measurements('stream_startup').length, { timeout: 15000 }).toBeGreaterThan(0)
  const startup = t.measurements('stream_startup')[0]
  expect(startup.values.duration_ms).toBeGreaterThanOrEqual(STARTUP_DELAY_MS - 100)
  expect(startup.context.player).toBe('local')
  expect(startup.context.episode_id).toBe(episode.id)
  await expectMetricIncrease(request, 'local_podcasts_client_stream_startup_seconds_count', { player: 'local' }, startupBefore)

  // Stalls: the media element's own buffering events, raised directly so
  // the test doesn't depend on network timing.
  const buffer = (ms) => page.evaluate((d) => new Promise((resolve) => {
    const a = document.querySelector('audio')
    a.dispatchEvent(new Event('waiting'))
    setTimeout(() => { a.dispatchEvent(new Event('playing')); resolve() }, d)
  }), ms)

  // Mid-episode stall that recovers.
  await buffer(800)
  await expect.poll(() => t.events('playback_stall').length, { timeout: 15000 }).toBe(1)
  const mid = t.events('playback_stall')[0].attributes
  expect(mid).toMatchObject({ kind: 'midstream', outcome: 'recovered', player: 'local', episode_id: episode.id })
  expect(Number(mid.duration_ms)).toBeGreaterThanOrEqual(700)

  // Stall right after a seek is classed as "seek".
  await page.evaluate(() => { document.querySelector('audio').currentTime = 5 })
  await buffer(800)
  await expect.poll(() => t.events('playback_stall').length, { timeout: 15000 }).toBe(2)
  expect(t.events('playback_stall')[1].attributes).toMatchObject({ kind: 'seek', outcome: 'recovered' })

  // Pausing while stalled reports the stall as abandoned. Wait out the seek
  // window first so this one is "midstream".
  await page.waitForTimeout(2100)
  await page.evaluate(() => document.querySelector('audio').dispatchEvent(new Event('waiting')))
  await page.waitForTimeout(700)
  await page.getByRole('button', { name: `Pause ${episode.name}` }).click()
  await expect.poll(() => t.events('playback_stall').length, { timeout: 15000 }).toBe(3)
  expect(t.events('playback_stall')[2].attributes).toMatchObject({ kind: 'midstream', outcome: 'abandoned' })

  await expectMetricIncrease(request, 'local_podcasts_client_playback_stall_seconds_count', stall('midstream', 'recovered'), midBefore)
  await expectMetricIncrease(request, 'local_podcasts_client_playback_stall_seconds_count', stall('seek', 'recovered'), seekBefore)
  await expectMetricIncrease(request, 'local_podcasts_client_playback_stall_seconds_count', stall('midstream', 'abandoned'), abandonedBefore)
})

// ---- the endpoint itself ----------------------------------------------------

test('/client-telemetry rejects malformed payloads', async ({ request }) => {
  const bad = await request.post('/client-telemetry', {
    data: 'not json', headers: { 'Content-Type': 'application/json' },
  })
  expect(bad.status()).toBe(400)

  const ok = await request.post('/client-telemetry', { data: { events: [] } })
  // 204 when no collector is configured (the e2e stack), 202 when forwarded.
  expect([202, 204]).toContain(ok.status())
})
