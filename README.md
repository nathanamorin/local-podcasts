# Local Podcasts

A fully self-hosted podcast app. Local Podcasts subscribes to your shows, downloads and keeps every episode on your own server, detects and skips ads, transcribes episodes, and serves it all through a fast, installable web app modeled on the best mobile podcast players.

Episodes live on your server, not on your devices, so playback needs network access to it (at home, or remotely through your own VPN/ingress).

![Library](./docs/img/desktop-library.png)

![Mobile](./docs/img/mobile.png)

| Now Playing | Episode with live transcript |
| --- | --- |
| ![Now Playing](./docs/img/desktop-nowplaying.jpg) | ![Episode](./docs/img/desktop-episode.png) |
| **Show page with Up Next** | **Light mode** |
| ![Show and Up Next](./docs/img/desktop-show-upnext.png) | ![Light mode](./docs/img/desktop-library-light.png) |

# Features

### Library
- **Continue Listening:** pick up partially played episodes, with progress and time remaining.
- **Latest Episodes:** the newest episode from every show, with your **favorites floated to the top** (marked ★).
- **Show grid** with All / Favorites filters, Recent / A–Z sorting, search, and a dot on shows with an unplayed new episode.
- **Favorites** are stored per user on the server, so they follow you across devices (see [Authentication](#authentication--per-user-favorites)), and pinned in the desktop sidebar.
- **Add a show** by RSS feed URL *or* Apple Podcasts show URL (resolved to its feed automatically). New episodes are fetched on a schedule, or on demand with the refresh button.

### Shows and episodes
- Show pages with a header tinted from the show's artwork, a description, a Play button that targets the newest unfinished episode, and a favorite toggle.
- Episode rows show date and length, a description snippet, and a **play button that tracks progress** ("12 min left", with a progress bar, or "Played").
- Per-episode menu: **Play Next**, **Add to Up Next**, **Mark as Played / Unplayed**, Episode Details, Go to Show.
- Episode search (titles and show notes), **Hide played**, and infinite scroll through a show's full history.
- Episode pages render show notes with formatting and links (safely sanitized).

### Player
- Persistent desktop player bar and a mobile mini player, plus a full-screen **Now Playing** view tinted from the artwork, with Up Next / Transcript / Notes tabs.
- **Skip back 15s / forward 30s**, drag-to-seek scrubber with a time preview.
- **Playback speed** 0.5×–3× (presets plus 0.1× steps), **remembered per show**.
- **Sleep timer:** 5–60 minutes or end of episode.
- **Resume anywhere:** playback position is saved to the server and synced across devices. The current episode and queue survive a page reload.
- **Lock-screen / hardware media controls** (Media Session API).
- **Chromecast** support, including seeking and ad skipping while casting.
- Keyboard shortcuts: <kbd>Space</kbd> play/pause, <kbd>←</kbd>/<kbd>→</kbd> skip, <kbd>Esc</kbd> close Now Playing.

### Up Next
- A queue you can drag to reorder (with up/down buttons as a keyboard fallback), with a running total of time.
- Auto-advances when an episode ends. The queue count is shown in the navigation.

### Ad detection and skipping
- Episodes are audio-fingerprinted in the background. Segments that repeat across episodes of the same show (sponsor reads, network promos) are flagged as ads.
- Detected ads are marked in amber on the scrubber and **skipped automatically** (toggle in the player or Account settings).

### Transcripts
- Episodes are transcribed in the background with [Whisper](https://github.com/ggml-org/whisper.cpp) (via Kronk) on CPU worker pods.
- The transcript view **follows along live**, highlighting the line being spoken. **Tap any line to jump there** (or start playback from it), and search within the transcript.

### Mobile and PWA
- Installable as a home-screen app, with a native-feeling layout: a floating translucent tab bar and mini player, bottom action sheets, ~44pt touch targets, and **swipe down to dismiss** Now Playing.
- A dedicated phone-landscape layout (artwork beside the controls).
- Light and dark themes that follow the system, with a manual override.

### Operations
- Full episode history downloaded and stored on your server.
- Horizontally scalable, stateless worker pods for downloading, fingerprinting and transcription (autoscaled by queue length with KEDA in the reference deployment).
- Prometheus metrics, an OpenAPI spec and a Redoc API browser built in (see [API Documentation](#api-documentation)).

# Installation

Local Podcasts needs a PostgreSQL database (see [Database](#database)). Images are published to `ghcr.io/nathanamorin/local-podcasts` with a tag per [release](https://github.com/nathanamorin/local-podcasts/releases) (e.g. `1.0.0`), plus `main` and `sha-<commit>`.

## Docker
```bash
docker run -p 8080:8080 \
  -v <path to podcast storage directory>:/data \
  -e LOCAL_PODCASTS_DB_DSN="postgres://user:password@host:5432/local_podcasts?sslmode=disable" \
  ghcr.io/nathanamorin/local-podcasts:1.0.0
```
Downloads, fingerprinting and transcription are performed by worker processes. Run one or more from the same image with the `/app/local-podcasts-worker` entrypoint (see [Architecture](#architecture-background-jobs--worker-pods)).

## Kubernetes
Modify the included Kubernetes manifests in `deployment/deployment.yaml` to match your environment.
```bash
kubectl apply -f deployment/deployment.yaml
```
If you autoscale workers (e.g. with KEDA), leave `replicas` unset on the worker Deployment so `kubectl apply --server-side` doesn't conflict with the autoscaler over the replica count.

## Local development
```bash
make up          # backend (hot reload) + PostgreSQL + React dev server via docker compose
```
The frontend lives in `app/local-podcasts` (React, no UI framework; design tokens and styles in `src/styles/app.css`).

## Authentication & per-user favorites

The app has no login of its own. It's designed to sit behind an SSO proxy (e.g. oauth2-proxy / Istio ext_authz with Pocket ID) that injects an `X-Auth-Request-User` header. Favorites are stored per user on that identity. Without the header, everyone shares an `anonymous` user.

# Database

local-podcasts uses PostgreSQL. Point the server at a database with
`LOCAL_PODCASTS_DB_DSN` (a standard PostgreSQL connection string, e.g.
`postgres://user:password@host:5432/dbname?sslmode=disable`); the server
auto-migrates the schema on startup. `LOCAL_PODCASTS_DB_MAX_OPEN_CONNS`
(default 20) bounds the connection pool size.

Running the test suite (`go test ./...`) requires a reachable PostgreSQL
instance. By default tests connect to
`postgres://postgres:postgres@localhost:5433/local_podcasts_test?sslmode=disable`;
override with `LOCAL_PODCASTS_TEST_DATABASE_URL`. A local instance can be
started with:
```bash
docker run -d --name local-podcasts-test-pg -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=local_podcasts_test -p 5433:5432 postgres:16
```
Each test runs in its own Postgres schema and cleans up after itself, so the
same instance can be reused across test runs.

For `docker-compose`-based local dev, a `postgres` service is already wired
up in `docker-compose.yml` with `LOCAL_PODCASTS_DB_DSN` pointed at it.

### Migrating from the legacy SQLite database

Deployments predating this change stored data in a SQLite file. `cmd/migrate-sqlite-to-postgres`
is a one-off tool that copies all rows (preserving primary keys) from that
file into a PostgreSQL database:
```bash
go run ./cmd/migrate-sqlite-to-postgres \
  -sqlite /path/to/podcasts.db \
  -postgres "postgres://user:password@host:5432/dbname?sslmode=disable"
```
Run it with the app scaled to 0 replicas (no writer should be active against
the SQLite file during the copy), and only after the destination database
schema has been created (the tool calls `AutoMigrate` itself, so a fresh
database is fine). It's safe to re-run if interrupted: existing rows are
upserted rather than duplicated.

# API Documentation

An OpenAPI 3.0 spec is generated from Go handler annotations (via [swaggo/swag](https://github.com/swaggo/swag)) at build time and served at `/openapi.json`. A [Redoc](https://github.com/Redocly/redoc) UI for browsing it is available at `/doc` (alias: `/docs`), e.g. `http://localhost:8080/doc`. The Redoc UI bundle is vendored and embedded in the binary (`handlers/assets/redoc.standalone.js`), so the docs page has no external/CDN dependencies and works fully offline.

Prometheus metrics (including Go/process runtime metrics and a custom `local_podcasts_episode_downloads_total` counter, labeled by podcast and success/failure) are exposed at `/metrics`. In the deployed cluster this is scraped by a `ServiceMonitor` (see `deployment/deployment.yaml`).

## Browser telemetry (errors, stalls, page performance)

The UI uses the [Grafana Faro](https://grafana.com/oss/faro/) web SDK (`app/local-podcasts/src/lib/telemetry.js`). Payloads go to `POST /client-telemetry` on the app's own origin, so they pass through the same SSO gate as everything else and need no API key or CORS setup. The server (`handlers/telemetry.go`):

- replaces any user in the payload with the gate's `X-Auth-Request-User`;
- records Prometheus metrics from the main signals, labelled only with server-chosen values, so clients can't create unbounded series;
- forwards the payload to a Faro collector, such as Alloy's `faro.receiver`, when `LOCAL_PODCASTS_FARO_COLLECTOR_URL` is set (e.g. `http://alloy.monitoring.svc.cluster.local:12347/collect`), which writes it to Loki. Without that variable the metrics are still recorded.

What is tracked:

| Signal | Source | Metric |
| --- | --- | --- |
| Playback stalls: buffering ≥0.5s while the listener wants audio. `kind`: `midstream` / `seek` / `startup`; `outcome`: `recovered` / `abandoned` / `ongoing`; `player`: `local` / `cast` | `<audio>` `waiting`→`playing`, Cast `BUFFERING` | `local_podcasts_client_playback_stall_seconds` (histogram) |
| Stream startup: pressing play → audio playing | player | `local_podcasts_client_stream_startup_seconds{player}` |
| Stream errors, playback given up, `play()` rejections, Cast errors | player | `local_podcasts_client_events_total{event}` |
| Uncaught JS errors, promise rejections, React render errors | Faro, React root hooks | `local_podcasts_client_exceptions_total` |
| Failed (network/5xx) and slow (≥3s) API calls | `fetch` wrapper | `local_podcasts_client_api_request_issues_total{route,issue}` |
| Page load, Core Web Vitals (LCP, FCP, INP, TTFB, CLS) | Faro | `local_podcasts_client_page_load_seconds`, `local_podcasts_client_web_vital_seconds{vital}`, `local_podcasts_client_cumulative_layout_shift` |

On the server side, `local_podcasts_stream_requests_total{result}` (ok / missing / invalid / error) and `local_podcasts_stream_setup_duration_seconds` show the server's part of stream startup. Compare them with the browser's startup time to tell a slow server from a slow network or client. Stall kinds and outcomes are documented in `handlers/telemetry.go`.

Run `make generate-docs` to regenerate the spec locally before `go build`/`go test`, since the generated `apidocs/` package is not committed to version control.

`POST /podcasts` accepts either a direct RSS feed URL, or an Apple Podcasts show URL (e.g. `https://podcasts.apple.com/us/podcast/the-daily/id1200361736`), which is automatically resolved to its RSS feed via Apple's free iTunes Lookup API.

# Architecture: background jobs & worker pods

Episode downloading, audio fingerprinting (used for ad detection, see below) and transcription run as background jobs rather than inline in request handlers, so this work can be scaled out horizontally onto a separate pool of worker pods instead of the single API server.

- The main server (`cmd/server`) owns the PostgreSQL database and exposes two HTTP listeners:
  - the public API, on `:8080` (`LOCAL_PODCASTS_ADDR`) — the UI, streaming, `/metrics`, `/ads/candidates`, etc.
  - an internal job API, on a **separate port**, `:8081` by default (`LOCAL_PODCASTS_INTERNAL_ADDR`) — `POST /internal/jobs/claim`, `POST /internal/jobs/{id}/complete`, `POST /internal/jobs/{id}/upload`. This is meant to be reachable only from worker pods on the cluster-internal network (not exposed via Ingress), not from the public internet; it has no auth of its own.
- The worker binary (`cmd/worker`, image entrypoint `local-podcasts-worker`) polls the internal API for pending `download`/`fingerprint`/`transcribe` jobs (configurable via `LOCAL_PODCASTS_WORKER_JOB_TYPES`), performs them, and reports results back. Workers have **no database access and no shared filesystem/PVC access** — all audio bytes move over plain HTTP:
  - `download` jobs: the worker fetches the episode's audio from its source RSS URL, then streams it to `/internal/jobs/{id}/upload`, which is what actually persists it to disk (only the main server process can write to its own storage volume).
  - `fingerprint` jobs: the worker re-fetches the already-downloaded episode via the public `/podcasts/{podcast_id}/episodes/{episode_id}/stream` endpoint, computes audio fingerprints locally, and reports back just the (small) resulting hashes.
  - A successful `download` job automatically enqueues the corresponding `fingerprint` job.
  - This design means worker pods are fully stateless and can be scheduled on any node and scaled to any replica count without any storage coupling.
- A successful `fingerprint` job automatically enqueues a `detect_ads` job for that episode. Unlike `download`/`fingerprint`, `detect_ads` jobs are never handed out to worker pods — they require direct, indexed database access to compare fingerprints, so they're claimed and run in-process by the main server itself (see `podcast.RunAdDetectionLoop`).
- `detect_ads` compares the newly-fingerprinted episode's fingerprints against every other episode **of the same podcast** (ads are podcast-specific, e.g. host-read sponsor segments — cross-podcast matches aren't meaningful), using an indexed `hash_bucket` lookup (precomputed top-24-bits-of-hash) rather than loading the whole `episode_fingerprints` table, and persists any detected shared segments to the `ad_segments` table.
- `GET /ads/candidates` reads straight from `ad_segments` (optionally filtered to a single `episode_id`) — a fast, already-computed lookup, not a request-time fingerprint comparison.
- `transcribe` jobs: the worker fetches the episode via the public stream endpoint and transcribes it locally with whisper.cpp (via Kronk). The model is set by `LOCAL_PODCASTS_WORKER_WHISPER_MODEL` (default `base`, multilingual), and the native library and model files are cached in `WHISPER_CACHE_DIR` (a hostPath in Kubernetes, so the one-time download is shared per node). Timestamped segments are reported back and served at `GET /podcasts/{podcast_id}/episodes/{episode_id}/transcript`.
