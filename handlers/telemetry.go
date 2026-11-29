package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/nathanamorin/local-podcasts/metrics"
	"k8s.io/klog/v2"
)

// Browser telemetry: the UI's Grafana Faro SDK posts its batched payloads
// (errors, web vitals, page loads, and the custom playback/API events in
// app/local-podcasts/src/lib/telemetry.js) to POST /client-telemetry on
// the app's own address. Because the endpoint sits behind the same
// SSO gate as the rest of the app, it needs no auth of its own: only
// signed-in browsers can reach it. Doing it here (rather than routing
// the browser straight at Alloy) also lets the server:
//   - stamp the payload's meta.user with the gate's X-Auth-Request-User,
//     overwriting anything the client claimed;
//   - turn the main signals into Prometheus metrics (see metrics.Client*),
//     which works even when no Faro collector is configured.
// When a collector URL is set (LOCAL_PODCASTS_FARO_COLLECTOR_URL, e.g.
// Alloy's faro.receiver at http://<svc>:12347/collect) the payload is
// forwarded there and ends up in Loki; otherwise it is dropped after the
// metrics are recorded.

const (
	telemetryMaxBodyBytes   = 1 << 20 // Faro batches are a few KB; 1 MiB is generous.
	telemetryForwardTimeout = 5 * time.Second
)

// SetTelemetryCollector configures the Faro collector endpoint that
// /client-telemetry forwards payloads to. An empty url disables forwarding
// (payloads still feed the client metrics).
func (h *Handler) SetTelemetryCollector(url string) {
	h.telemetryURL = url
	h.telemetryClient = &http.Client{Timeout: telemetryForwardTimeout}
}

// faroPayload is the subset of the Faro wire format the server reads for
// metrics. Decoding is best-effort: the raw payload is what gets forwarded.
type faroPayload struct {
	Exceptions   []json.RawMessage `json:"exceptions"`
	Events       []faroEvent       `json:"events"`
	Measurements []faroMeasurement `json:"measurements"`
}

type faroEvent struct {
	Name       string         `json:"name"`
	Attributes map[string]any `json:"attributes"`
}

type faroMeasurement struct {
	Type    string             `json:"type"`
	Values  map[string]float64 `json:"values"`
	Context map[string]any     `json:"context"`
}

// ClientTelemetry godoc
// @Summary      Ingest browser telemetry
// @Description  Accepts a Grafana Faro payload from the UI, records client-side Prometheus metrics from it (errors, stalls, stream startup, page load, web vitals, failed/slow API calls), stamps the authenticated user, and forwards it to the configured Faro collector.
// @Tags         telemetry
// @Accept       json
// @Success      202
// @Success      204  "accepted, no collector configured"
// @Failure      400
// @Failure      413
// @Failure      502
// @Router       /client-telemetry [post]
func (h *Handler) ClientTelemetry(c echo.Context) error {
	req := c.Request()
	if enc := req.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		// The UI doesn't enable Faro's requestCompression; reject rather than
		// forwarding something the metrics path couldn't read.
		metrics.ClientTelemetryRequestsTotal.WithLabelValues("invalid").Inc()
		return c.NoContent(http.StatusUnsupportedMediaType)
	}

	body, err := io.ReadAll(http.MaxBytesReader(c.Response().Writer, req.Body, telemetryMaxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			metrics.ClientTelemetryRequestsTotal.WithLabelValues("too_large").Inc()
			return c.NoContent(http.StatusRequestEntityTooLarge)
		}
		metrics.ClientTelemetryRequestsTotal.WithLabelValues("invalid").Inc()
		return c.NoContent(http.StatusBadRequest)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		metrics.ClientTelemetryRequestsTotal.WithLabelValues("invalid").Inc()
		return c.NoContent(http.StatusBadRequest)
	}

	var typed faroPayload
	if err := json.Unmarshal(body, &typed); err == nil {
		observeFaroPayload(typed)
	}

	if h.telemetryURL == "" {
		metrics.ClientTelemetryRequestsTotal.WithLabelValues("dropped").Inc()
		return c.NoContent(http.StatusNoContent)
	}

	stampUser(raw, currentUserID(c))
	out, err := json.Marshal(raw)
	if err != nil {
		metrics.ClientTelemetryRequestsTotal.WithLabelValues("invalid").Inc()
		return c.NoContent(http.StatusBadRequest)
	}

	// Don't tie the forward to the browser's request: Faro sends with
	// keepalive during page unload, and a cancelled client shouldn't lose
	// an already-received batch.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), telemetryForwardTimeout)
	defer cancel()
	fwd, err := http.NewRequestWithContext(ctx, http.MethodPost, h.telemetryURL, bytes.NewReader(out))
	if err != nil {
		klog.Errorf("client telemetry: building forward request: %s", err)
		metrics.ClientTelemetryRequestsTotal.WithLabelValues("forward_error").Inc()
		return c.NoContent(http.StatusBadGateway)
	}
	fwd.Header.Set("Content-Type", "application/json")
	for _, hdr := range []string{"x-faro-session-id", "User-Agent"} {
		if v := req.Header.Get(hdr); v != "" {
			fwd.Header.Set(hdr, v)
		}
	}

	resp, err := h.telemetryClient.Do(fwd)
	if err != nil {
		klog.Warningf("client telemetry: forwarding to collector: %s", err)
		metrics.ClientTelemetryRequestsTotal.WithLabelValues("forward_error").Inc()
		return c.NoContent(http.StatusBadGateway)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		metrics.ClientTelemetryRequestsTotal.WithLabelValues("forwarded").Inc()
		return c.NoContent(http.StatusAccepted)
	case resp.StatusCode == http.StatusTooManyRequests:
		// Pass the collector's rate limit through so the SDK backs off.
		metrics.ClientTelemetryRequestsTotal.WithLabelValues("forward_error").Inc()
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			c.Response().Header().Set("Retry-After", ra)
		}
		return c.NoContent(http.StatusTooManyRequests)
	default:
		klog.Warningf("client telemetry: collector returned HTTP %d", resp.StatusCode)
		metrics.ClientTelemetryRequestsTotal.WithLabelValues("forward_error").Inc()
		return c.NoContent(http.StatusBadGateway)
	}
}

// stampUser replaces meta.user with the server-known identity (or removes it
// for anonymous requests), so a client can't claim to be someone else.
func stampUser(raw map[string]json.RawMessage, userID string) {
	meta := map[string]json.RawMessage{}
	if m, ok := raw["meta"]; ok {
		if err := json.Unmarshal(m, &meta); err != nil || meta == nil {
			meta = map[string]json.RawMessage{}
		}
	}
	if userID == "" || userID == anonymousUser {
		delete(meta, "user")
	} else {
		u, _ := json.Marshal(map[string]string{"id": userID, "username": userID})
		meta["user"] = u
	}
	m, _ := json.Marshal(meta)
	raw["meta"] = m
}

// knownClientEvents are the custom events the UI emits (see
// src/lib/telemetry.js). Only these get a label on ClientEventsTotal;
// Faro's own high-volume events (resource timings, user actions, view
// changes) are left to Loki.
var knownClientEvents = map[string]bool{
	"playback_stall":     true,
	"stream_error":       true,
	"playback_failed":    true,
	"play_rejected":      true,
	"cast_error":         true,
	"api_request_failed": true,
	"api_request_slow":   true,
}

const (
	maxClientDurationSec = 30 * 60 // anything longer is a broken clock or a backgrounded tab
)

func observeFaroPayload(p faroPayload) {
	if n := len(p.Exceptions); n > 0 {
		metrics.ClientExceptionsTotal.Add(float64(n))
	}

	for _, ev := range p.Events {
		if knownClientEvents[ev.Name] {
			metrics.ClientEventsTotal.WithLabelValues(ev.Name).Inc()
		}
		switch ev.Name {
		case "faro.performance.navigation":
			if ms, ok := attrFloat(ev.Attributes, "pageLoadTime"); ok && ms > 0 {
				if s := ms / 1000; validDuration(s) {
					metrics.ClientPageLoadSeconds.Observe(s)
				}
			}
		case "playback_stall":
			ms, ok := attrFloat(ev.Attributes, "duration_ms")
			if !ok || !validDuration(ms/1000) {
				continue
			}
			// kind: midstream (buffering mid-episode), seek (buffering
			// right after a seek/ad skip), startup (play pressed but audio
			// never started: only reported when abandoned or still pending
			// at page hide; successful starts go to stream_startup).
			// outcome: recovered (audio resumed), abandoned (user paused or
			// switched episode while stalled), ongoing (page hidden or
			// closed mid-stall; any remaining time is reported later).
			kind := oneOf(attrString(ev.Attributes, "kind"), "midstream", "seek", "startup")
			outcome := oneOf(attrString(ev.Attributes, "outcome"), "recovered", "abandoned", "ongoing")
			player := oneOf(attrString(ev.Attributes, "player"), "local", "cast")
			metrics.ClientPlaybackStallSeconds.WithLabelValues(kind, outcome, player).Observe(ms / 1000)
		case "api_request_failed", "api_request_slow":
			issue := "failed"
			if ev.Name == "api_request_slow" {
				issue = "slow"
			}
			metrics.ClientAPIRequestIssuesTotal.WithLabelValues(normalizeAPIRoute(attrString(ev.Attributes, "path")), issue).Inc()
		}
	}

	for _, m := range p.Measurements {
		switch m.Type {
		case "web-vitals":
			for _, vital := range []string{"lcp", "fcp", "inp", "ttfb"} {
				if ms, ok := m.Values[vital]; ok && validDuration(ms/1000) {
					metrics.ClientWebVitalSeconds.WithLabelValues(vital).Observe(ms / 1000)
				}
			}
			if cls, ok := m.Values["cls"]; ok && cls >= 0 && cls < 100 && !math.IsNaN(cls) {
				metrics.ClientCLS.Observe(cls)
			}
		case "stream_startup":
			if ms, ok := m.Values["duration_ms"]; ok && validDuration(ms/1000) {
				player := oneOf(attrString(m.Context, "player"), "local", "cast")
				metrics.ClientStreamStartupSeconds.WithLabelValues(player).Observe(ms / 1000)
			}
		}
	}
}

func validDuration(s float64) bool {
	return !math.IsNaN(s) && !math.IsInf(s, 0) && s >= 0 && s <= maxClientDurationSec
}

// oneOf returns v if it's one of the allowed values, else "other", so
// client-supplied strings can't create new label values.
func oneOf(v string, allowed ...string) string {
	for _, a := range allowed {
		if v == a {
			return v
		}
	}
	return "other"
}

func attrString(attrs map[string]any, key string) string {
	switch v := attrs[key].(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return ""
}

func attrFloat(attrs map[string]any, key string) (float64, bool) {
	switch v := attrs[key].(type) {
	case float64:
		return v, true
	case string:
		f, err := strconv.ParseFloat(v, 64)
		return f, err == nil
	}
	return 0, false
}

// apiRouteTemplates is the fixed set of route labels for
// ClientAPIRequestIssuesTotal; any other path is reported as "other".
var apiRouteTemplates = map[string]bool{
	"/podcasts":                             true,
	"/podcasts/:id":                         true,
	"/podcasts/:id/image":                   true,
	"/podcasts/:id/episodes":                true,
	"/podcasts/:id/episodes/:id":            true,
	"/podcasts/:id/episodes/:id/transcript": true,
	"/ads/candidates":                       true,
	"/me":                                   true,
	"/me/favorites":                         true,
	"/me/favorites/:id":                     true,
	"/client-status/:id":                    true,
	"/refresh":                              true,
	"/podcasts/:id/episodes/:id/stream":     true,
}

// idParents are path segments whose following segment is an identifier.
var idParents = map[string]bool{"podcasts": true, "episodes": true, "favorites": true, "client-status": true}

// normalizeAPIRoute maps a request path (e.g. /podcasts/abc/episodes/123)
// onto its route template (/podcasts/:id/episodes/:id).
func normalizeAPIRoute(path string) string {
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	segs := strings.Split(strings.Trim(path, "/"), "/")
	for i := 1; i < len(segs); i++ {
		if idParents[segs[i-1]] {
			segs[i] = ":id"
		}
	}
	route := "/" + strings.Join(segs, "/")
	if apiRouteTemplates[route] {
		return route
	}
	return "other"
}
