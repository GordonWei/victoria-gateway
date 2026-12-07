package main

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/gordonwei/victoria-gateway/pkg/aiops"
	"github.com/gordonwei/victoria-gateway/pkg/config"
	"github.com/gordonwei/victoria-gateway/pkg/observe"
)

var noopTracer = noop.NewTracerProvider().Tracer(observe.TracerName)

// tr is the handler's tracer: a no-op unless tracing.enabled (and for a
// handler built in a test without one).
func (h *handler) tr() trace.Tracer {
	if h.tracer == nil {
		return noopTracer
	}
	return h.tracer
}

// runEscalationTraced is runEscalation under an "llm.escalation" span
// recording why it escalated and which target answered.
func (h *handler) runEscalationTraced(ctx context.Context, steps []escalationStep, alert aiops.Alert, logs []aiops.LogEntry, ragContext, reason string) (aiops.SummarizeResult, escalationStep, error) {
	_, span := h.tr().Start(ctx, "llm.escalation", trace.WithAttributes(
		attribute.String("vg.escalation.reason", reason),
		attribute.Int("vg.escalation.steps", len(steps)),
	))
	result, step, err := h.runEscalation(steps, alert, logs, ragContext, reason)
	observe.End(span, observe.ErrText(err), attribute.String("vg.escalation.target", step.display))
	return result, step, err
}

// tracingEndpointDesc says where spans go, for the startup line.
func tracingEndpointDesc(t *config.TracingConfig) string {
	if t != nil && t.Endpoint != "" {
		return t.Endpoint
	}
	return "endpoint from OTEL_EXPORTER_OTLP_* or http://localhost:4318"
}
