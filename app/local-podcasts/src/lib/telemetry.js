// Browser telemetry via Grafana Faro.
//
// Payloads go to POST /client-telemetry on the app's own origin: the same
// SSO gate as everything else, so no API key and no CORS. The Go server
// stamps the signed-in user, records Prometheus metrics from the main
// signals (errors, stalls, stream startup, page load, web vitals, failed or
// slow API calls) and forwards the payload to Alloy's faro.receiver, which
// writes it to Loki. See handlers/telemetry.go.
//
// Faro's default web instrumentations already cover:
//   - uncaught errors and unhandled promise rejections
//   - console.error / console.warn
//   - Core Web Vitals (LCP, FCP, CLS, INP, TTFB) with attribution
//   - page-load navigation timing and fetch/XHR resource timing
//   - sessions, views and user actions
// This module adds the app-specific pieces: API failures and slow calls
// (instrumentFetch), view names per route, React render errors, and the
// helpers the player uses for stream startup, stalls and media errors.
import { initializeFaro, getWebInstrumentations, faro } from '@grafana/faro-web-sdk'

export const TELEMETRY_URL = '/client-telemetry'
export const SLOW_REQUEST_MS = 3000

let initialized = false

export function initTelemetry() {
  if (initialized || process.env.NODE_ENV === 'test') return
  initialized = true
  try {
    initializeFaro({
      url: TELEMETRY_URL,
      app: {
        name: 'local-podcasts',
        version: process.env.REACT_APP_VERSION || 'dev',
        environment: process.env.NODE_ENV,
      },
      instrumentations: getWebInstrumentations(),
      // Benign browser noise that would otherwise drown real errors.
      ignoreErrors: [/ResizeObserver loop/i],
    })
  } catch {
    // Telemetry must never break the app.
    return
  }
  instrumentFetch()
}

// Faro event attributes must be strings.
function stringify(attrs = {}) {
  const out = {}
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null) continue
    out[k] = typeof v === 'number' ? String(Math.round(v * 1000) / 1000) : String(v)
  }
  return out
}

export function pushEvent(name, attrs) {
  try { faro.api?.pushEvent(name, stringify(attrs)) } catch { /* ignore */ }
}

export function pushMeasurement(type, values, context) {
  try { faro.api?.pushMeasurement({ type, values }, { context: stringify(context) }) } catch { /* ignore */ }
}

export function pushError(error, context) {
  try {
    const err = error instanceof Error ? error : new Error(String(error))
    faro.api?.pushError(err, { context: stringify(context) })
  } catch { /* ignore */ }
}

// Route templates instead of raw paths, so views group cleanly.
export function viewName(pathname) {
  if (pathname === '/') return 'library'
  if (pathname === '/up-next') return 'up-next'
  if (pathname === '/user-info') return 'account'
  if (pathname === '/podcast/add') return 'add-podcast'
  if (/^\/podcast\/[^/]+\/episode\/[^/]+\/?$/.test(pathname)) return 'episode'
  if (/^\/podcast\/[^/]+\/?$/.test(pathname)) return 'show'
  return 'not-found'
}

export function setView(pathname) {
  try { faro.api?.setView({ name: viewName(pathname) }) } catch { /* ignore */ }
}

// Same-origin path for a fetch() input, or null for cross-origin and
// telemetry requests (which must not report themselves).
export function trackedPath(input) {
  try {
    const raw = typeof input === 'string' ? input : input instanceof URL ? input.href : input?.url
    if (!raw) return null
    const url = new URL(raw, window.location.href)
    if (url.origin !== window.location.origin) return null
    if (url.pathname.startsWith(TELEMETRY_URL)) return null
    return url.pathname
  } catch {
    return null
  }
}

// Wraps window.fetch to report API calls that fail (network error or 5xx)
// or are slow. Faro's resource timing records every call's duration in Loki;
// these events are what feed local_podcasts_client_api_request_issues_total.
export function instrumentFetch(target = window) {
  const original = target.fetch
  if (!original || original.__telemetry) return
  const wrapped = async function (input, init) {
    const path = trackedPath(input)
    if (!path) return original.call(this, input, init)
    const method = (init?.method || (typeof input === 'object' && input?.method) || 'GET').toUpperCase()
    const start = performance.now()
    let res
    try {
      res = await original.call(this, input, init)
    } catch (err) {
      if (err?.name !== 'AbortError') {
        pushEvent('api_request_failed', {
          path, method, status: 0, error: err?.message || String(err),
          duration_ms: performance.now() - start, online: navigator.onLine,
        })
      }
      throw err
    }
    const duration = performance.now() - start
    if (res.status >= 500) {
      pushEvent('api_request_failed', { path, method, status: res.status, duration_ms: duration })
    }
    if (duration >= SLOW_REQUEST_MS) {
      pushEvent('api_request_slow', { path, method, status: res.status, duration_ms: duration })
    }
    return res
  }
  wrapped.__telemetry = true
  target.fetch = wrapped
}

// React 19 root error hooks: report render errors with their component stack.
export const reactRootErrorHandlers = {
  onUncaughtError(error, info) {
    pushError(error, { source: 'react', handled: 'false', component_stack: info?.componentStack?.slice(0, 2000) })
    console.error(error)
  },
  onCaughtError(error, info) {
    pushError(error, { source: 'react', handled: 'true', component_stack: info?.componentStack?.slice(0, 2000) })
    console.error(error)
  },
}

// MediaError codes, for readable stream_error events.
export const MEDIA_ERROR_NAMES = {
  1: 'aborted',
  2: 'network',
  3: 'decode',
  4: 'src_not_supported', // also what browsers report for HTTP errors (e.g. the 503 while downloading)
}
