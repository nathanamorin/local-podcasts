import React from 'react'
import { createRoot } from 'react-dom/client'
import App from './App'
import './styles/app.css'
import { applyTheme } from './pages/misc'
import { safeGet } from './lib/storage'
import * as serviceWorkerRegistration from './serviceWorkerRegistration'
import { initTelemetry, reactRootErrorHandlers } from './lib/telemetry'

// Start telemetry before rendering so startup errors and page-load timing
// are captured.
initTelemetry()

// Apply a saved light/dark override before first paint.
applyTheme(safeGet('theme'))

createRoot(document.getElementById('root'), reactRootErrorHandlers).render(
  <React.StrictMode>
    <App />
  </React.StrictMode>
)

// The precaching service worker (CRA/workbox default) stays "waiting" and
// keeps serving an old cached bundle until every tab for this origin is
// closed, which made deployed changes invisible for an indefinite amount of
// time after every release. This app has no offline-support requirement, so
// unregister any previously-installed worker instead of registering a new
// one, letting the browser always fetch fresh assets.
serviceWorkerRegistration.unregister()
