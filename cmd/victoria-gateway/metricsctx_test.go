package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/alertsource"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/metrics"
)

func promServer(t *testing.T, code int, body string, hits *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func metricsHandler(endpoint string) *handler {
	h := &handler{metrics: &metrics.Counters{}}
	h.metricsCtx = buildMetricsContext(&config.MetricsSourceConfig{Prometheus: &config.PrometheusSourceConfig{Endpoint: endpoint}})
	return h
}

func TestAttachMetrics(t *testing.T) {
	start := time.Now().Add(-5 * time.Minute)
	promAlert := aiops.Alert{
		Labels:       map[string]string{"alertname": "HighLoad", "host": "web-1"},
		Annotations:  map[string]string{"summary": "load high"},
		GeneratorURL: "http://prometheus:9090/graph?g0.expr=node_load1+%3E+4",
	}

	t.Run("off by default", func(t *testing.T) {
		h := &handler{}
		if got := h.attachMetrics(promAlert, start); got.Annotations[aiops.AnnotationMetrics] != "" {
			t.Fatal("attached with metrics_source unset")
		}
	})

	t.Run("prometheus alert", func(t *testing.T) {
		hits := 0
		srv := promServer(t, 200, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"instance":"web-1"},"values":[[1700000000,"2"],[1700000060,"8"]]}]}}`, &hits)
		h := metricsHandler(srv.URL)
		got := h.attachMetrics(promAlert, start)
		m := got.Annotations[aiops.AnnotationMetrics]
		if hits != 1 || !strings.Contains(m, "PromQL: node_load1 > 4") || !strings.Contains(m, "latest 8") {
			t.Fatalf("hits %d, annotation %q", hits, m)
		}
		if _, leaked := promAlert.Annotations[aiops.AnnotationMetrics]; leaked {
			t.Fatal("caller's annotations map was modified")
		}
	})

	t.Run("prometheus down: alert unchanged", func(t *testing.T) {
		hits := 0
		srv := promServer(t, 503, `{"status":"error","error":"down"}`, &hits)
		h := metricsHandler(srv.URL)
		if got := h.attachMetrics(promAlert, start); got.Annotations[aiops.AnnotationMetrics] != "" {
			t.Fatal("annotation set after a failed query")
		}
	})

	t.Run("grafana alert uses evaluated values, no query", func(t *testing.T) {
		hits := 0
		srv := promServer(t, 200, `{}`, &hits)
		h := metricsHandler(srv.URL)
		g := aiops.Alert{
			Labels:       map[string]string{"alertname": "LogSourceSilent", "host": "h"},
			Annotations:  map[string]string{alertsource.AnnotationGrafanaValues: "B=0, C=1"},
			GeneratorURL: "https://grafana.example/alerting/grafana/abc/view",
		}
		got := h.attachMetrics(g, start)
		if hits != 0 || !strings.Contains(got.Annotations[aiops.AnnotationMetrics], "B=0, C=1") {
			t.Fatalf("hits %d annotation %q", hits, got.Annotations[aiops.AnnotationMetrics])
		}
	})

	t.Run("no expression, no values: skipped", func(t *testing.T) {
		hits := 0
		srv := promServer(t, 200, `{}`, &hits)
		h := metricsHandler(srv.URL)
		a := aiops.Alert{Labels: map[string]string{"alertname": "X", "host": "h"}}
		if got := h.attachMetrics(a, start); hits != 0 || got.Annotations[aiops.AnnotationMetrics] != "" {
			t.Fatal("expected skip")
		}
	})
}

// compare_offset: a second query one offset back, described under the
// series; if that query fails the current numbers still go in.
func TestAttachMetrics_CompareOffset(t *testing.T) {
	start := time.Now().Add(-5 * time.Minute)
	alert := aiops.Alert{
		Labels:       map[string]string{"alertname": "HighLoad", "host": "web-1"},
		GeneratorURL: "http://prometheus:9090/graph?g0.expr=node_load1+%3E+4",
	}
	now := `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"instance":"web-1"},"values":[[1700000000,"2"],[1700000060,"9"]]}]}}`
	past := `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"instance":"web-1"},"values":[[1699395200,"1"],[1699395260,"3"]]}]}}`

	run := func(t *testing.T, pastCode int) (string, []string) {
		var ends []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ends = append(ends, r.URL.Query().Get("end"))
			if len(ends) == 1 {
				_, _ = w.Write([]byte(now))
				return
			}
			w.WriteHeader(pastCode)
			_, _ = w.Write([]byte(past))
		}))
		defer srv.Close()
		h := &handler{metrics: &metrics.Counters{}}
		h.metricsCtx = buildMetricsContext(&config.MetricsSourceConfig{Prometheus: &config.PrometheusSourceConfig{Endpoint: srv.URL, CompareOffset: "1w"}})
		return h.attachMetrics(alert, start).Annotations[aiops.AnnotationMetrics], ends
	}

	m, ends := run(t, 200)
	if len(ends) != 2 {
		t.Fatalf("queries = %d, want 2", len(ends))
	}
	if d := parseUnix(t, ends[0]) - parseUnix(t, ends[1]); d != int64((7 * 24 * time.Hour).Seconds()) {
		t.Errorf("second window ends %ds earlier, want one week", d)
	}
	if !strings.Contains(m, "1w earlier, same window: min 1, max 3, at the same point 3; now 3.0x the highest value then") {
		t.Errorf("annotation %q", m)
	}

	m, ends = run(t, 500)
	if len(ends) != 2 || !strings.Contains(m, "latest 9") || strings.Contains(m, "earlier") {
		t.Errorf("baseline failed: queries %d, annotation %q; want current numbers only", len(ends), m)
	}
}

func parseUnix(t *testing.T, s string) int64 {
	t.Helper()
	var n int64
	for _, c := range s {
		if c < '0' || c > '9' {
			t.Fatalf("not a unix time: %q", s)
		}
		n = n*10 + int64(c-'0')
	}
	return n
}
