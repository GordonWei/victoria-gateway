package observe

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/gordonwei/victoria-gateway/pkg/config"
)

// TracerName is the instrumentation scope of every span the gateway makes.
const TracerName = "github.com/gordonwei/victoria-gateway"

// Tracer returns the no-op tracer when tracing is off, so instrumented
// code costs nothing and needs no nil checks.
func Tracer(tp trace.TracerProvider) trace.Tracer {
	if tp == nil {
		tp = noop.NewTracerProvider()
	}
	return tp.Tracer(TracerName)
}

// StartTracing builds the OTLP/HTTP exporter and a batching tracer
// provider from cfg. It returns (nil, no-op shutdown, nil) when tracing is
// off. The exporter connects lazily: an unreachable collector doesn't
// stop the gateway from starting, it only drops spans (and the OTel SDK
// logs the export error).
func StartTracing(ctx context.Context, cfg *config.TracingConfig, version string) (trace.TracerProvider, func(context.Context) error, error) {
	if cfg == nil || !cfg.Enabled {
		return nil, func(context.Context) error { return nil }, nil
	}
	var opts []otlptracehttp.Option
	if cfg.Endpoint != "" {
		opts = append(opts, otlptracehttp.WithEndpointURL(strings.TrimRight(cfg.Endpoint, "/")+"/v1/traces"))
	}
	exp, err := otlptracehttp.New(ctx, opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("tracing: OTLP exporter: %w", err)
	}
	name := cfg.ServiceName
	if name == "" {
		name = "victoria-gateway"
	}
	res := resource.NewWithAttributes(semconv.SchemaURL,
		semconv.ServiceName(name),
		semconv.ServiceVersion(version),
	)
	ratio := cfg.SampleRatio
	if ratio == 0 {
		ratio = 1
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp, sdktrace.WithBatchTimeout(5*time.Second)),
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
	)
	otel.SetTracerProvider(tp)
	return tp, tp.Shutdown, nil
}

// End finishes span, marking it failed when errText is non-empty. The
// gateway carries most failures as strings (alertResult.Error), so this
// takes one rather than an error.
func End(span trace.Span, errText string, attrs ...attribute.KeyValue) {
	span.SetAttributes(attrs...)
	if errText != "" {
		span.SetStatus(codes.Error, errText)
	}
	span.End()
}

// ErrText is err's message, or "" for nil.
func ErrText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
