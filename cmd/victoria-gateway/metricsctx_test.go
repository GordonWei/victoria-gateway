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
