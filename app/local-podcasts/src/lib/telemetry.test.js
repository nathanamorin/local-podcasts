import { faro } from '@grafana/faro-web-sdk'
import { instrumentFetch, trackedPath, viewName, pushEvent, SLOW_REQUEST_MS } from './telemetry'

jest.mock('@grafana/faro-web-sdk', () => ({
  initializeFaro: jest.fn(),
  getWebInstrumentations: jest.fn(() => []),
  faro: { api: { pushEvent: jest.fn(), pushMeasurement: jest.fn(), pushError: jest.fn(), setView: jest.fn() } },
}))

beforeEach(() => {
  faro.api.pushEvent.mockClear()
})

describe('viewName', () => {
  it.each([
    ['/', 'library'],
    ['/up-next', 'up-next'],
    ['/user-info', 'account'],
    ['/podcast/add', 'add-podcast'],
    ['/podcast/abc', 'show'],
    ['/podcast/abc/episode/123', 'episode'],
    ['/nope/deep/path', 'not-found'],
  ])('%s -> %s', (path, want) => {
    expect(viewName(path)).toBe(want)
  })
})

describe('trackedPath', () => {
  it('returns same-origin paths without the query string', () => {
    expect(trackedPath('/podcasts?page=2')).toBe('/podcasts')
    expect(trackedPath(`${window.location.origin}/me`)).toBe('/me')
  })
  it('ignores cross-origin and telemetry requests', () => {
    expect(trackedPath('https://example.com/podcasts')).toBeNull()
    expect(trackedPath('/client-telemetry')).toBeNull()
  })
})

describe('pushEvent', () => {
  it('stringifies attribute values and drops empty ones', () => {
    pushEvent('x', { a: 1.23456, b: true, c: null, d: 'ok' })
    expect(faro.api.pushEvent).toHaveBeenCalledWith('x', { a: '1.235', b: 'true', d: 'ok' })
  })
})

describe('instrumentFetch', () => {
  function setup(impl) {
    const target = { fetch: jest.fn(impl) }
    instrumentFetch(target)
    return target
  }

  it('reports 5xx responses as api_request_failed', async () => {
    const target = setup(async () => ({ status: 503 }))
    const res = await target.fetch('/podcasts/abc', { method: 'get' })
    expect(res.status).toBe(503)
    expect(faro.api.pushEvent).toHaveBeenCalledWith('api_request_failed',
      expect.objectContaining({ path: '/podcasts/abc', method: 'GET', status: '503' }))
  })

  it('reports network errors and rethrows them', async () => {
    const target = setup(async () => { throw new TypeError('Failed to fetch') })
    await expect(target.fetch('/me')).rejects.toThrow('Failed to fetch')
    expect(faro.api.pushEvent).toHaveBeenCalledWith('api_request_failed',
      expect.objectContaining({ path: '/me', status: '0', error: 'Failed to fetch' }))
  })

  it('does not report aborted requests', async () => {
    const target = setup(async () => { const e = new Error('aborted'); e.name = 'AbortError'; throw e })
    await expect(target.fetch('/me')).rejects.toThrow()
    expect(faro.api.pushEvent).not.toHaveBeenCalled()
  })

  it('reports slow requests', async () => {
    const spy = jest.spyOn(performance, 'now')
    spy.mockReturnValueOnce(0).mockReturnValueOnce(SLOW_REQUEST_MS + 10)
    const target = setup(async () => ({ status: 200 }))
    await target.fetch('/podcasts')
    expect(faro.api.pushEvent).toHaveBeenCalledWith('api_request_slow',
      expect.objectContaining({ path: '/podcasts', status: '200' }))
    spy.mockRestore()
  })

  it('stays quiet for healthy calls and never tracks itself', async () => {
    const target = setup(async () => ({ status: 200 }))
    await target.fetch('/podcasts')
    await target.fetch('/client-telemetry', { method: 'POST' })
    expect(faro.api.pushEvent).not.toHaveBeenCalled()
  })

  it('wraps only once', () => {
    const target = setup(async () => ({ status: 200 }))
    const first = target.fetch
    instrumentFetch(target)
    expect(target.fetch).toBe(first)
  })
})
