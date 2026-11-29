// Package metrics exposes Prometheus metrics for local-podcasts. Metrics are
// registered against the default Prometheus registry and served over HTTP at
// /metrics (see handlers.Handler.Metrics), where they're scraped by the
// cluster's Grafana Alloy agent via the ServiceMonitor in deployment/deployment.yaml.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// EpisodeDownloadStatus labels the outcome of an episode audio download
// attempt, used as the "status" label on EpisodeDownloadsTotal.
type EpisodeDownloadStatus string

const (
	EpisodeDownloadSuccess EpisodeDownloadStatus = "success"
	EpisodeDownloadFailure EpisodeDownloadStatus = "failure"
)

// EpisodeDownloadsTotal counts episode audio download attempts, partitioned
// by podcast and outcome (success/failure), so dashboards and alerts can
// track download reliability per-podcast over time.
var EpisodeDownloadsTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Name: "local_podcasts_episode_downloads_total",
		Help: "Total number of podcast episode audio download attempts, by podcast and outcome (success/failure).",
	},
	[]string{"podcast", "status"},
)

// RecordEpisodeDownload increments the download counter for the given
// podcast name and outcome.
func RecordEpisodeDownload(podcastName string, status EpisodeDownloadStatus) {
	EpisodeDownloadsTotal.WithLabelValues(podcastName, string(status)).Inc()
}

// PendingJobsGauge, ProcessingJobsGauge, FailedJobsGauge, and DoneJobsGauge
// track the background job queue (episode downloads + fingerprinting,
// performed by separate worker pods) by job type, so dashboards/alerts and
// the KEDA autoscaler can observe backlog depth and throughput. These are
// refreshed on a periodic background ticker (see podcast.RefreshJobGauges,
// scheduled from cmd/server/main.go) rather than updated incrementally or
// on each scrape, since they reflect current DB state but must not make
// /metrics latency (and therefore scrape reliability) depend on how
// contended the jobs table happens to be at scrape time.
var PendingJobsGauge = promauto.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "local_podcasts_pending_jobs",
		Help: "Number of jobs currently pending, by job type.",
	},
	[]string{"type"},
)

var ProcessingJobsGauge = promauto.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "local_podcasts_processing_jobs",
		Help: "Number of jobs currently claimed/processing by a worker, by job type.",
	},
	[]string{"type"},
)

var FailedJobsGauge = promauto.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "local_podcasts_failed_jobs",
		Help: "Number of jobs that exhausted their retry attempts, by job type.",
	},
	[]string{"type"},
)

var DoneJobsGauge = promauto.NewGaugeVec(
	prometheus.GaugeOpts{
		Name: "local_podcasts_done_jobs",
		Help: "Number of jobs that have completed successfully, by job type.",
	},
	[]string{"type"},
)

// QueryDuration tracks how long each database operation takes, split by
// which connection pool served it ("write" - the single serialized
// SetMaxOpenConns(1) connection used for all mutations and most reads, or
// "read" - the pooled, query_only InitReadOnlyDB connections), by GORM
// operation type (create/query/update/delete/row/raw), and by the
// parameterized SQL query template it ran (e.g. "SELECT * FROM `episodes`
// WHERE `podcast_id` = ? AND `id` = ?" - the placeholder form built by
// GORM, never substituted with actual bound values, to avoid unbounded
// label cardinality from parameter data). This is what would have
// surfaced the writer-connection contention bug (episode-stream lookups
// queueing for minutes behind job-claim traffic) directly as a latency
// metric, instead of requiring manual wget/dd diagnosis.
var QueryDuration = promauto.NewHistogramVec(
	prometheus.HistogramOpts{
		Name: "local_podcasts_db_query_duration_seconds",
		Help: "Duration of database operations, by connection pool (write/read), GORM operation type, and parameterized query template (no bound parameter values).",
		// Wide range: normal queries complete in well under a millisecond,
		// but the bug this is meant to catch stalled for minutes.
		Buckets: prometheus.ExponentialBuckets(0.0001, 4, 14), // ~0.1ms .. ~7 minutes
	},
	[]string{"db", "operation", "query"},
)

// ---- Streaming ------------------------------------------------------------

// StreamRequestsTotal counts /stream requests by outcome: "ok" (file handed
// to http.ServeFile), "missing" / "invalid" (503 + Retry-After while a
// redownload is queued), or "error" (lookup failure, 500). A rising
// missing/invalid rate is what drives the UI's "still downloading" retry loop.
var StreamRequestsTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Name: "local_podcasts_stream_requests_total",
		Help: "Episode stream requests, by outcome (ok/missing/invalid/error).",
	},
	[]string{"result"},
)

// StreamSetupDuration measures the server-side time before audio bytes start
// flowing: the episode lookup, stat and header validation that precede
// http.ServeFile. This is the server's share of the time to start playing.
// Compare it with local_podcasts_client_stream_startup_seconds: if both rise,
// the server is slow; if only the client rises, the network or client is.
var StreamSetupDuration = promauto.NewHistogram(
	prometheus.HistogramOpts{
		Name:    "local_podcasts_stream_setup_duration_seconds",
		Help:    "Time from receiving an episode stream request to starting to serve the file.",
		Buckets: prometheus.ExponentialBuckets(0.001, 3, 12), // 1ms .. ~3 minutes
	},
)

// ---- Client (browser) telemetry -------------------------------------------
//
// The UI sends Grafana Faro payloads to /client-telemetry, which forwards them
// to Alloy's faro.receiver (into Loki) when one is configured. The handler also
// turns the main signals in each payload into the metrics below, so dashboards
// and alerts can use PromQL without any Loki-derived metrics. Every label value
// is chosen from a fixed set on the server, never copied from the payload, so
// clients can't create unlimited series.

var ClientTelemetryRequestsTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Name: "local_podcasts_client_telemetry_requests_total",
		Help: "Browser telemetry payloads received, by result (forwarded/dropped/forward_error/invalid/too_large).",
	},
	[]string{"result"},
)

var ClientExceptionsTotal = promauto.NewCounter(
	prometheus.CounterOpts{
		Name: "local_podcasts_client_exceptions_total",
		Help: "Uncaught JavaScript errors and React render errors reported by browsers.",
	},
)

var ClientEventsTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Name: "local_podcasts_client_events_total",
		Help: "Notable UI events reported by browsers (stream_error, playback_failed, play_rejected, cast_error, api_request_failed, api_request_slow, ...), by event name.",
	},
	[]string{"event"},
)

var ClientPlaybackStallSeconds = promauto.NewHistogramVec(
	prometheus.HistogramOpts{
		Name:    "local_podcasts_client_playback_stall_seconds",
		Help:    "How long audio playback stalled (buffering while the user wanted it playing), by kind (midstream/seek/startup), outcome (recovered/abandoned/ongoing) and player (local/cast).",
		Buckets: []float64{0.5, 1, 2, 3, 5, 10, 20, 30, 60, 120, 300},
	},
	[]string{"kind", "outcome", "player"},
)

var ClientStreamStartupSeconds = promauto.NewHistogramVec(
	prometheus.HistogramOpts{
		Name:    "local_podcasts_client_stream_startup_seconds",
		Help:    "Time from the user pressing play (or an episode auto-starting) to audio actually playing, measured in the browser, by player (local/cast).",
		Buckets: []float64{0.1, 0.25, 0.5, 1, 2, 3, 5, 10, 20, 30, 60, 120},
	},
	[]string{"player"},
)

var ClientPageLoadSeconds = promauto.NewHistogram(
	prometheus.HistogramOpts{
		Name:    "local_podcasts_client_page_load_seconds",
		Help:    "Full page load time (navigation fetchStart to domComplete) measured in the browser.",
		Buckets: []float64{0.25, 0.5, 1, 1.5, 2, 3, 5, 8, 13, 20, 30},
	},
)

var ClientWebVitalSeconds = promauto.NewHistogramVec(
	prometheus.HistogramOpts{
		Name:    "local_podcasts_client_web_vital_seconds",
		Help:    "Core Web Vitals in seconds, by vital (lcp/fcp/inp/ttfb).",
		Buckets: []float64{0.05, 0.1, 0.2, 0.5, 0.8, 1.2, 1.8, 2.5, 4, 6, 10, 20},
	},
	[]string{"vital"},
)

var ClientCLS = promauto.NewHistogram(
	prometheus.HistogramOpts{
		Name:    "local_podcasts_client_cumulative_layout_shift",
		Help:    "Cumulative Layout Shift (unitless) per page view.",
		Buckets: []float64{0.01, 0.05, 0.1, 0.15, 0.25, 0.4, 0.6, 1},
	},
)

var ClientAPIRequestIssuesTotal = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Name: "local_podcasts_client_api_request_issues_total",
		Help: "Failed (network error or 5xx) or slow (>3s) API requests seen by browsers, by API route and issue (failed/slow).",
	},
	[]string{"route", "issue"},
)
