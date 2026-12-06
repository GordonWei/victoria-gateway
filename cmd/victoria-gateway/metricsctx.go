package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/alertsource"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/promctx"
)

// metricsContext attaches the numbers behind an alert to its analysis
// (metrics_source). nil on a handler means the feature is off and alerts
// are analyzed exactly as before.
type metricsContext struct {
	client    *promctx.Client
	timeout   time.Duration
	window    time.Duration
	maxSeries int
	// offset, when > 0 (compare_offset), adds a second query over the
	// same window that far back; offsetLabel is how it's written.
	offset      time.Duration
	offsetLabel string
	now         func() time.Time
}

// metricsContextMaxChars bounds what goes into the prompt, so the numbers
// never push the log lines out of a small local model's context.
const metricsContextMaxChars = 1200

func buildMetricsContext(c *config.MetricsSourceConfig) *metricsContext {
	if c == nil || c.Prometheus == nil || c.Prometheus.Endpoint == "" {
		return nil
	}
	p := c.Prometheus
	mc := &metricsContext{
		timeout:   10 * time.Second,
		window:    30 * time.Minute,
		maxSeries: 5,
		now:       time.Now,
	}
	if p.TimeoutSec > 0 {
		mc.timeout = time.Duration(p.TimeoutSec) * time.Second
	}
	if p.WindowMinutes > 0 {
		mc.window = time.Duration(p.WindowMinutes) * time.Minute
	}
	if p.MaxSeries > 0 {
		mc.maxSeries = p.MaxSeries
	}
	// Validate has already rejected a bad value.
	if d, err := p.CompareOffsetDuration(); err == nil && d > 0 {
		mc.offset, mc.offsetLabel = d, strings.TrimSpace(p.CompareOffset)
	}
	mc.client = &promctx.Client{
		Endpoint: p.Endpoint,
		Username: p.Username,
		Password: p.Password,
		HTTP:     &http.Client{Timeout: mc.timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	return mc
}

// attachMetrics returns alert with aiops.AnnotationMetrics filled in when
// there is something to say: the Prometheus expression's recent values
// for a Prometheus alert, or Grafana's own evaluated values for a Grafana
// one. Anything that goes wrong is logged and the alert is returned
// unchanged — the numbers are extra context, never a reason to fail the
// analysis. The annotations map is copied, never edited in place.
func (h *handler) attachMetrics(alert aiops.Alert, start time.Time) aiops.Alert {
	mc := h.metricsCtx
	if mc == nil {
		return alert
	}
	name := alert.Labels["alertname"]
	var text string
	expr, err := promctx.ExprFromGeneratorURL(alert.GeneratorURL)
	switch {
	case err == nil:
		ctx, cancel := context.WithTimeout(context.Background(), mc.timeout)
		defer cancel()
		end := mc.now()
		from := start.Add(-mc.window)
		if !end.After(from) {
			end = from.Add(mc.window)
		}
		series, qerr := mc.client.QueryRange(ctx, expr, from, end)
		if qerr != nil {
			log.Printf("aiops: alert %q metrics context skipped, analyzing without it: %v", name, qerr)
			h.metrics.IncMetricsContextTotal("error")
			return alert
		}
		// The baseline is optional context on optional context: if its
		// query fails, the current numbers still go in.
		var base *promctx.Baseline
		if mc.offset > 0 {
			past, berr := mc.client.QueryRange(ctx, expr, from.Add(-mc.offset), end.Add(-mc.offset))
			if berr != nil {
				log.Printf("aiops: alert %q %s-earlier comparison skipped: %v", name, mc.offsetLabel, berr)
			} else {
				base = &promctx.Baseline{Label: mc.offsetLabel, Series: past}
			}
		}
		text = promctx.SummarizeWithBaseline(expr, from, end, series, base, mc.maxSeries, metricsContextMaxChars)
	case errors.Is(err, promctx.ErrNoExpr) && strings.TrimSpace(alert.Annotations[alertsource.AnnotationGrafanaValues]) != "":
		text = "Grafana evaluated values at firing: " + alert.Annotations[alertsource.AnnotationGrafanaValues]
	default:
		h.metrics.IncMetricsContextTotal("skipped")
		return alert
	}
	ann := make(map[string]string, len(alert.Annotations)+1)
	for k, v := range alert.Annotations {
		ann[k] = v
	}
	ann[aiops.AnnotationMetrics] = text
	alert.Annotations = ann
	h.metrics.IncMetricsContextTotal("ok")
	return alert
}
