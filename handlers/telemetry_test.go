package handlers

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/nathanamorin/local-podcasts/metrics"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func newTelemetryEcho(h *Handler) *echo.Echo {
	e := echo.New()
	e.Use(userIDMiddleware)
	e.POST("/client-telemetry", h.ClientTelemetry)
	return e
}

func postTelemetry(e *echo.Echo, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/client-telemetry", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

const samplePayload = `{
  "meta": {"app": {"name": "local-podcasts"}, "user": {"id": "spoofed"}},
  "exceptions": [{"type": "TypeError", "value": "x is undefined"}],
  "events": [
    {"name": "faro.performance.navigation", "attributes": {"pageLoadTime": "1500"}},
    {"name": "playback_stall", "attributes": {"kind": "midstream", "outcome": "recovered", "duration_ms": "4200"}},
    {"name": "playback_stall", "attributes": {"kind": "bogus-kind", "outcome": "recovered", "duration_ms": "1000"}},
    {"name": "api_request_failed", "attributes": {"path": "/podcasts/abc/episodes/123", "status": "500"}},
    {"name": "api_request_slow", "attributes": {"path": "/some/unknown/path?x=1", "duration_ms": "4000"}},
    {"name": "session_start", "attributes": {}}
  ],
  "measurements": [
    {"type": "web-vitals", "values": {"lcp": 2100, "delta": 2100}},
    {"type": "web-vitals", "values": {"cls": 0.12}},
    {"type": "stream_startup", "values": {"duration_ms": 800}, "context": {"player": "local"}}
  ]
}`

func TestClientTelemetry_ForwardsAndStampsUser(t *testing.T) {
	var got map[string]any
	var gotSession string
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSession = r.Header.Get("x-faro-session-id")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer collector.Close()

	h := &Handler{}
	h.SetTelemetryCollector(collector.URL)
	e := newTelemetryEcho(h)

	before := testutil.ToFloat64(metrics.ClientTelemetryRequestsTotal.WithLabelValues("forwarded"))
	rec := postTelemetry(e, samplePayload, map[string]string{userHeader: "alice", "x-faro-session-id": "sess-1"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if after := testutil.ToFloat64(metrics.ClientTelemetryRequestsTotal.WithLabelValues("forwarded")); after != before+1 {
		t.Errorf("forwarded counter = %v, want %v", after, before+1)
	}
	if gotSession != "sess-1" {
		t.Errorf("session header = %q, want sess-1", gotSession)
	}
	user, _ := got["meta"].(map[string]any)["user"].(map[string]any)
	if user["id"] != "alice" || user["username"] != "alice" {
		t.Errorf("meta.user = %v, want server-stamped alice", user)
	}
	if _, ok := got["events"]; !ok {
		t.Errorf("forwarded payload lost events: %v", got)
	}
}

func TestClientTelemetry_AnonymousStripsClientUser(t *testing.T) {
	var got map[string]any
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()

	h := &Handler{}
	h.SetTelemetryCollector(collector.URL)
	rec := postTelemetry(newTelemetryEcho(h), samplePayload, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202", rec.Code)
	}
	if _, ok := got["meta"].(map[string]any)["user"]; ok {
		t.Errorf("anonymous request kept client-supplied user: %v", got["meta"])
	}
}

func TestClientTelemetry_RecordsMetricsWithoutCollector(t *testing.T) {
	h := &Handler{}
	h.SetTelemetryCollector("")
	e := newTelemetryEcho(h)

	exc := testutil.ToFloat64(metrics.ClientExceptionsTotal)
	stalls := testutil.CollectAndCount(metrics.ClientPlaybackStallSeconds)
	failed := testutil.ToFloat64(metrics.ClientAPIRequestIssuesTotal.WithLabelValues("/podcasts/:id/episodes/:id", "failed"))
	slowOther := testutil.ToFloat64(metrics.ClientAPIRequestIssuesTotal.WithLabelValues("other", "slow"))
	stallEvents := testutil.ToFloat64(metrics.ClientEventsTotal.WithLabelValues("playback_stall"))

	rec := postTelemetry(e, samplePayload, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204", rec.Code)
	}

	if v := testutil.ToFloat64(metrics.ClientExceptionsTotal); v != exc+1 {
		t.Errorf("exceptions = %v, want %v", v, exc+1)
	}
	if v := testutil.ToFloat64(metrics.ClientEventsTotal.WithLabelValues("playback_stall")); v != stallEvents+2 {
		t.Errorf("playback_stall events = %v, want %v", v, stallEvents+2)
	}
	if v := testutil.ToFloat64(metrics.ClientAPIRequestIssuesTotal.WithLabelValues("/podcasts/:id/episodes/:id", "failed")); v != failed+1 {
		t.Errorf("api failed = %v, want %v", v, failed+1)
	}
	if v := testutil.ToFloat64(metrics.ClientAPIRequestIssuesTotal.WithLabelValues("other", "slow")); v != slowOther+1 {
		t.Errorf("api slow other = %v, want %v", v, slowOther+1)
	}
	// midstream/recovered and other/recovered series should exist now.
	if n := testutil.CollectAndCount(metrics.ClientPlaybackStallSeconds); n < 2 || n < stalls {
		t.Errorf("stall histogram series = %d, want >= 2", n)
	}
	if n := testutil.CollectAndCount(metrics.ClientEventsTotal); n == 0 {
		t.Error("expected client events series")
	}
	// Faro's built-in session_start must not become a label value.
	if v := testutil.ToFloat64(metrics.ClientEventsTotal.WithLabelValues("session_start")); v != 0 {
		t.Errorf("session_start counted as a client event: %v", v)
	}
}

func TestClientTelemetry_RejectsBadInput(t *testing.T) {
	h := &Handler{}
	h.SetTelemetryCollector("")
	e := newTelemetryEcho(h)

	if rec := postTelemetry(e, `not json`, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("invalid json: status = %d, want 400", rec.Code)
	}
	if rec := postTelemetry(e, `[1,2]`, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("non-object json: status = %d, want 400", rec.Code)
	}
	big := `{"logs":"` + strings.Repeat("a", telemetryMaxBodyBytes) + `"}`
	if rec := postTelemetry(e, big, nil); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized: status = %d, want 413", rec.Code)
	}
	if rec := postTelemetry(e, `{}`, map[string]string{"Content-Encoding": "gzip"}); rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("gzip: status = %d, want 415", rec.Code)
	}
}

func TestClientTelemetry_CollectorFailure(t *testing.T) {
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer collector.Close()
	h := &Handler{}
	h.SetTelemetryCollector(collector.URL)
	if rec := postTelemetry(newTelemetryEcho(h), `{"events":[]}`, nil); rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", rec.Code)
	}
}

func TestNormalizeAPIRoute(t *testing.T) {
	cases := map[string]string{
		"/podcasts":                            "/podcasts",
		"/podcasts?page=2&page_size=20":        "/podcasts",
		"/podcasts/abc":                        "/podcasts/:id",
		"/podcasts/abc/episodes":               "/podcasts/:id/episodes",
		"/podcasts/abc/episodes/e1/transcript": "/podcasts/:id/episodes/:id/transcript",
		"/me/favorites/abc":                    "/me/favorites/:id",
		"/client-status/k1":                    "/client-status/:id",
		"/ads/candidates?episode_id=1":         "/ads/candidates",
		"/totally/unknown":                     "other",
		"/podcasts/a/b/c/d/e/f":                "other",
	}
	for in, want := range cases {
		if got := normalizeAPIRoute(in); got != want {
			t.Errorf("normalizeAPIRoute(%q) = %q, want %q", in, got, want)
		}
	}
}
